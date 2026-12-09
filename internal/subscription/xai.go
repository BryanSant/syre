package subscription

// Prepaid xAI balance for Grok accounts (SYR-WKC7A). The balance is only on xAI's
// Management API, which needs a management key apart from the inference key. The hub
// keeps that key (with the team ID) per account, encrypted like the forge tokens, and
// never returns it: the account list only says whether one is set. The hub reads the
// balance over HTTPS; an account with no key shows nothing.

import (
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/BryanSant/syre/internal/audit"
	"github.com/BryanSant/syre/internal/hubapi"
	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/secrets"
	"github.com/BryanSant/syre/internal/store"
)

const (
	xaiManagementBase = "https://management-api.x.ai"
	xaiBalanceTTL     = 10 * time.Minute
	xaiBalanceTimeout = 8 * time.Second
	xaiSettingPrefix  = "xai_mgmt:"
)

var xaiTeamIDPattern = regexp.MustCompile(`^[A-Za-z0-9_-]{1,80}$`)

// xaiCreds is what the hub stores, sealed, per account.
type xaiCreds struct {
	TeamID string `json:"team_id"`
	Key    string `json:"key"`
}

// xaiBalance is an account's last balance reading and attempt.
type xaiBalance struct {
	cents int64
	at    time.Time // last good reading
	tried time.Time // last attempt
	err   string    // why the latest attempt failed ("" when it didn't)
}

// xaiBalances are the Grok accounts' balances, by account id.
type xaiBalances struct {
	mu sync.Mutex
	m  map[string]*xaiBalance
}

// xaiCreds opens accountID's stored management key and team ID.
func (s *Service) xaiCreds(ctx context.Context, accountID string) (xaiCreds, bool) {
	box := s.secretBox()
	if box == nil {
		return xaiCreds{}, false
	}
	key := xaiSettingPrefix + accountID
	raw, _, err := s.st.GetSetting(ctx, key)
	if raw = strings.TrimSpace(raw); err != nil || raw == "" {
		return xaiCreds{}, false
	}
	plain, err := box.Open(secrets.Setting(key), raw)
	if err != nil {
		s.logger.Warn("cannot open the saved xAI management key", "account", accountID, "err", err)
		return xaiCreds{}, false
	}
	var c xaiCreds
	if json.Unmarshal([]byte(plain), &c) != nil || c.Key == "" || c.TeamID == "" {
		return xaiCreds{}, false
	}
	return c, true
}

// putXAICreds seals and stores accountID's management key and team ID.
func (s *Service) putXAICreds(ctx context.Context, accountID string, c xaiCreds) error {
	box := s.secretBox()
	if box == nil {
		return errors.New("no secret box configured")
	}
	plain, err := json.Marshal(c)
	if err != nil {
		return err
	}
	key := xaiSettingPrefix + accountID
	sealed, err := box.Seal(secrets.Setting(key), string(plain))
	if err != nil {
		return fmt.Errorf("encrypt management key: %w", err)
	}
	return s.st.SetSettings(ctx, map[string]string{key: sealed})
}

// forgetXAIBalance drops accountID's balance reading.
func (s *Service) forgetXAIBalance(accountID string) {
	s.xai.mu.Lock()
	delete(s.xai.m, accountID)
	s.xai.mu.Unlock()
}

// deleteXAICreds removes accountID's management key and its balance.
func (s *Service) deleteXAICreds(ctx context.Context, accountID string) error {
	s.forgetXAIBalance(accountID)
	return s.st.SetSettings(ctx, map[string]string{xaiSettingPrefix + accountID: ""})
}

// xaiPrepaidCents reads the team's prepaid credit left, in USD cents. xAI's total.val
// is signed the other way (purchases negative, spend positive: $10 of credit left is
// "-1000"), so it is negated: credit left is positive, an overdraft negative. Its errors
// never carry the key.
func xaiPrepaidCents(ctx context.Context, client *http.Client, base string, c xaiCreds) (int64, error) {
	ctx, cancel := context.WithTimeout(ctx, xaiBalanceTimeout)
	defer cancel()
	u := strings.TrimRight(base, "/") + "/v1/billing/teams/" + url.PathEscape(c.TeamID) + "/prepaid/balance"
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return 0, errors.New("bad request")
	}
	req.Header.Set("Authorization", "Bearer "+c.Key)
	req.Header.Set("Accept", "application/json")
	resp, err := client.Do(req)
	if err != nil {
		return 0, errors.New("xAI Management API unreachable")
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	switch {
	case resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden:
		return 0, errors.New("xAI rejected the management key")
	case resp.StatusCode == http.StatusNotFound:
		return 0, errors.New("xAI does not know that team ID")
	case resp.StatusCode != http.StatusOK:
		return 0, fmt.Errorf("xAI Management API returned HTTP %d", resp.StatusCode)
	}
	var out struct {
		Total struct {
			Val any `json:"val"`
		} `json:"total"`
	}
	if json.Unmarshal(body, &out) != nil {
		return 0, errors.New("xAI balance response was not understood")
	}
	switch v := out.Total.Val.(type) {
	case float64:
		return -int64(math.Round(v)), nil
	case string:
		if n, err := strconv.ParseFloat(strings.TrimSpace(v), 64); err == nil {
			return -int64(math.Round(n)), nil
		}
	}
	return 0, errors.New("xAI balance response was not understood")
}

// refreshXAIBalance reads the balance of one account that has a management key, unless
// the last attempt is younger than xaiBalanceTTL (force skips that). It reports whether
// what the account shows changed.
func (s *Service) refreshXAIBalance(ctx context.Context, accountID string, force bool) bool {
	c, ok := s.xaiCreds(ctx, accountID)
	if !ok {
		return false
	}
	key := accountID
	s.xai.mu.Lock()
	if s.xai.m == nil {
		s.xai.m = map[string]*xaiBalance{}
	}
	ent := s.xai.m[key]
	if ent == nil {
		ent = &xaiBalance{}
		s.xai.m[key] = ent
	}
	if !force && time.Since(ent.tried) < xaiBalanceTTL {
		s.xai.mu.Unlock()
		return false
	}
	ent.tried = time.Now()
	s.xai.mu.Unlock()

	var client *http.Client
	if s.xaiHTTP != nil {
		client = s.xaiHTTP()
	}
	if client == nil {
		client = &http.Client{Timeout: xaiBalanceTimeout}
	}
	base := ""
	if s.xaiBase != nil {
		base = s.xaiBase()
	}
	if base == "" {
		base = xaiManagementBase
	}
	cents, err := xaiPrepaidCents(ctx, client, base, c)
	s.xai.mu.Lock()
	defer s.xai.mu.Unlock()
	if err != nil {
		changed := ent.err != err.Error()
		ent.err = err.Error()
		s.logger.Warn("xAI prepaid balance unavailable", "account_id", accountID, "reason", ent.err)
		return changed
	}
	changed := ent.at.IsZero() || ent.cents != cents || ent.err != ""
	ent.cents, ent.at, ent.err = cents, time.Now(), ""
	return changed
}

// RefreshXAIBalances refreshes the Grok accounts among accts and reports a change.
func (s *Service) RefreshXAIBalances(ctx context.Context, accts []protocol.AgentAccount) bool {
	changed := false
	for _, a := range accts {
		if a.Agent == "grok" && s.refreshXAIBalance(ctx, a.ID, false) {
			changed = true
		}
	}
	return changed
}

// xaiCentsText formats cents as dollars ("12.34").
func xaiCentsText(cents int64) string {
	sign := ""
	if cents < 0 {
		sign, cents = "-", -cents
	}
	return fmt.Sprintf("%s%d.%02d", sign, cents/100, cents%100)
}

// XAIView is what a Grok account shows of its prepaid balance.
type XAIView struct {
	// Configured says a management key is stored (never the key itself).
	Configured bool
	// Credits is the last good reading (nil before one).
	Credits *protocol.AgentCredits
	// Note says why the latest reading failed.
	Note string
}

// XAIBalance is the stored balance (or why there is none) of agent account accountID;
// the zero view for an account that is not Grok's or has no management key.
func (s *Service) XAIBalance(ctx context.Context, agent, accountID string) XAIView {
	if agent != "grok" {
		return XAIView{}
	}
	if _, ok := s.xaiCreds(ctx, accountID); !ok {
		return XAIView{}
	}
	v := XAIView{Configured: true}
	s.xai.mu.Lock()
	var cp xaiBalance
	if ent := s.xai.m[accountID]; ent != nil {
		cp = *ent
	}
	s.xai.mu.Unlock()
	if !cp.at.IsZero() {
		v.Credits = &protocol.AgentCredits{Balance: xaiCentsText(cp.cents), Currency: "USD"}
	}
	v.Note = cp.err
	return v
}

// isGrokAccount reports whether accountID is a Grok subscription.
func (s *Service) isGrokAccount(ctx context.Context, accountID string) bool {
	if accountID == "" {
		return false
	}
	p, err := s.st.GetSubscription(ctx, accountID)
	return err == nil && p.ID == accountID && p.Provider == "grok"
}

// HandlePutXAIManagementKey serves PUT /api/agents/accounts/xai-management-key
// {account_id, team_id, management_key}. The key is write-only.
func (s *Service) HandlePutXAIManagementKey(w http.ResponseWriter, r *http.Request) {
	var body struct {
		AccountID     string `json:"account_id"`
		TeamID        string `json:"team_id"`
		ManagementKey string `json:"management_key"`
	}
	if !hubapi.DecodeJSON(w, r, &body) {
		return
	}
	accountID := strings.TrimSpace(body.AccountID)
	teamID, key := strings.TrimSpace(body.TeamID), strings.TrimSpace(body.ManagementKey)
	if !s.isGrokAccount(r.Context(), accountID) {
		hubapi.WriteJSON(w, http.StatusNotFound, map[string]string{"error": "no such Grok account"})
		return
	}
	if key == "" {
		hubapi.WriteJSON(w, http.StatusBadRequest, map[string]string{"error": "management_key is required"})
		return
	}
	if !xaiTeamIDPattern.MatchString(teamID) {
		hubapi.WriteJSON(w, http.StatusBadRequest, map[string]string{"error": "team_id is required (letters, digits, - and _)"})
		return
	}
	if err := s.putXAICreds(r.Context(), accountID, xaiCreds{TeamID: teamID, Key: key}); err != nil {
		hubapi.WriteJSON(w, http.StatusInternalServerError, map[string]string{"error": "failed to store management key"})
		return
	}
	s.forgetXAIBalance(accountID)
	s.audit.Record(r.Context(), store.AuditEvent{
		Action:   audit.XAIKeySet,
		Message:  "Stored xAI management key for Grok account " + accountID,
		MetaJSON: audit.Meta(map[string]any{"account_id": accountID}),
	})
	s.refreshXAIBalance(r.Context(), accountID, true)
	s.onAccounts(r.Context())
	hubapi.WriteJSON(w, http.StatusOK, map[string]any{"ok": true, "configured": true})
}

// HandleDeleteXAIManagementKey serves DELETE /api/agents/accounts/xai-management-key
// ?account_id=.
func (s *Service) HandleDeleteXAIManagementKey(w http.ResponseWriter, r *http.Request) {
	accountID := strings.TrimSpace(r.URL.Query().Get("account_id"))
	if accountID == "" {
		hubapi.WriteJSON(w, http.StatusBadRequest, map[string]string{"error": "account_id is required"})
		return
	}
	if err := s.deleteXAICreds(r.Context(), accountID); err != nil {
		hubapi.WriteJSON(w, http.StatusInternalServerError, map[string]string{"error": "failed to remove management key"})
		return
	}
	s.audit.Record(r.Context(), store.AuditEvent{
		Action:   audit.XAIKeyDelete,
		Message:  "Removed xAI management key for Grok account " + accountID,
		MetaJSON: audit.Meta(map[string]any{"account_id": accountID}),
	})
	s.onAccounts(r.Context())
	hubapi.WriteJSON(w, http.StatusOK, map[string]any{"ok": true, "configured": false})
}
