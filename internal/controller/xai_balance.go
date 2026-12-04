package controller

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

type xaiBalance struct {
	cents int64
	at    time.Time // last good reading
	tried time.Time // last attempt
	err   string    // why the latest attempt failed ("" when it didn't)
}

type xaiBalances struct {
	mu sync.Mutex
	m  map[string]*xaiBalance
}

func xaiAccountKey(workerID, accountID string) string { return workerID + "/" + accountID }

// SetSecretBox gives the hub the box that seals per-account secrets and starts the
// centralized Credential Vault OAuth refresher loop.
func (h *Hub) SetSecretBox(b *secrets.Box) {
	h.secretBox = b
	h.startCredentialRefresher()
}

func (h *Hub) xaiCreds(ctx context.Context, workerID, accountID string) (xaiCreds, bool) {
	if h.secretBox == nil {
		return xaiCreds{}, false
	}
	all, err := h.store.GetAllSettings(ctx)
	if err != nil {
		return xaiCreds{}, false
	}
	raw := strings.TrimSpace(all[xaiSettingPrefix+xaiAccountKey(workerID, accountID)])
	if raw == "" {
		return xaiCreds{}, false
	}
	plain, err := h.secretBox.Open(raw)
	if err != nil {
		return xaiCreds{}, false
	}
	var c xaiCreds
	if json.Unmarshal([]byte(plain), &c) != nil || c.Key == "" || c.TeamID == "" {
		return xaiCreds{}, false
	}
	return c, true
}

func (h *Hub) putXAICreds(ctx context.Context, workerID, accountID string, c xaiCreds) error {
	if h.secretBox == nil {
		return errors.New("no secret box configured")
	}
	plain, err := json.Marshal(c)
	if err != nil {
		return err
	}
	sealed, err := h.secretBox.Seal(string(plain))
	if err != nil {
		return fmt.Errorf("encrypt management key: %w", err)
	}
	return h.store.SetSettings(ctx, map[string]string{xaiSettingPrefix + xaiAccountKey(workerID, accountID): sealed})
}

func (h *Hub) forgetXAIBalance(workerID, accountID string) {
	h.xai.mu.Lock()
	delete(h.xai.m, xaiAccountKey(workerID, accountID))
	h.xai.mu.Unlock()
}

func (h *Hub) deleteXAICreds(ctx context.Context, workerID, accountID string) error {
	h.forgetXAIBalance(workerID, accountID)
	return h.store.SetSettings(ctx, map[string]string{xaiSettingPrefix + xaiAccountKey(workerID, accountID): ""})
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
func (h *Hub) refreshXAIBalance(ctx context.Context, workerID, accountID string, force bool) bool {
	c, ok := h.xaiCreds(ctx, workerID, accountID)
	if !ok {
		return false
	}
	key := xaiAccountKey(workerID, accountID)
	h.xai.mu.Lock()
	if h.xai.m == nil {
		h.xai.m = map[string]*xaiBalance{}
	}
	ent := h.xai.m[key]
	if ent == nil {
		ent = &xaiBalance{}
		h.xai.m[key] = ent
	}
	if !force && time.Since(ent.tried) < xaiBalanceTTL {
		h.xai.mu.Unlock()
		return false
	}
	ent.tried = time.Now()
	h.xai.mu.Unlock()

	client := h.xaiHTTP
	if client == nil {
		client = &http.Client{Timeout: xaiBalanceTimeout}
	}
	base := h.xaiBase
	if base == "" {
		base = xaiManagementBase
	}
	cents, err := xaiPrepaidCents(ctx, client, base, c)
	h.xai.mu.Lock()
	defer h.xai.mu.Unlock()
	if err != nil {
		changed := ent.err != err.Error()
		ent.err = err.Error()
		h.logger.Warn("xAI prepaid balance unavailable", "worker_id", workerID, "account_id", accountID, "reason", ent.err)
		return changed
	}
	changed := ent.at.IsZero() || ent.cents != cents || ent.err != ""
	ent.cents, ent.at, ent.err = cents, time.Now(), ""
	return changed
}

// refreshXAIBalances refreshes the Grok accounts among accts and reports a change.
func (h *Hub) refreshXAIBalances(ctx context.Context, workerID string, accts []protocol.AgentAccount) bool {
	changed := false
	for _, a := range accts {
		if a.Agent == "grok" && h.refreshXAIBalance(ctx, workerID, a.ID, false) {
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

// applyXAIBalance adds the stored balance (or why there is none) to a Grok account's
// view. An account with no management key is left as it is.
func (h *Hub) applyXAIBalance(ctx context.Context, v *AgentAccountView) {
	if v.Agent != "grok" {
		return
	}
	if _, ok := h.xaiCreds(ctx, v.WorkerID, v.ID); !ok {
		return
	}
	v.XAIManagementKey = true
	h.xai.mu.Lock()
	var cp xaiBalance
	if ent := h.xai.m[xaiAccountKey(v.WorkerID, v.ID)]; ent != nil {
		cp = *ent
	}
	h.xai.mu.Unlock()
	if !cp.at.IsZero() {
		v.Credits = &protocol.AgentCredits{Balance: xaiCentsText(cp.cents), Currency: "USD"}
	}
	if cp.err != "" {
		v.BalanceNote = cp.err
	}
}

func (h *Hub) isGrokAccount(ctx context.Context, workerID, accountID string) bool {
	if workerID == "" || accountID == "" {
		return false
	}
	for _, a := range h.workerAccounts(ctx, workerID) {
		if a.ID == accountID {
			return a.Agent == "grok"
		}
	}
	return false
}

func (h *Hub) broadcastAccounts(ctx context.Context, workerID string) {
	views, _ := h.agentAccountViews(ctx, workerID)
	h.broadcastJSON(protocol.MsgFleetUpdate, protocol.FleetUpdatePayload{Kind: "agent_accounts", WorkerID: workerID, Accounts: views})
}

// --- API ----------------------------------------------------------------------------

// handlePutXAIManagementKey serves PUT /api/agents/accounts/xai-management-key
// {worker_id, account_id, team_id, management_key}. The key is write-only.
func (s *Server) handlePutXAIManagementKey(w http.ResponseWriter, r *http.Request) {
	var body struct {
		WorkerID      string `json:"worker_id"`
		AccountID     string `json:"account_id"`
		TeamID        string `json:"team_id"`
		ManagementKey string `json:"management_key"`
	}
	if !decodeJSON(w, r, &body) {
		return
	}
	workerID, accountID := strings.TrimSpace(body.WorkerID), strings.TrimSpace(body.AccountID)
	teamID, key := strings.TrimSpace(body.TeamID), strings.TrimSpace(body.ManagementKey)
	if !s.hub.isGrokAccount(r.Context(), workerID, accountID) {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "no such Grok account"})
		return
	}
	if key == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "management_key is required"})
		return
	}
	if !xaiTeamIDPattern.MatchString(teamID) {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "team_id is required (letters, digits, - and _)"})
		return
	}
	if err := s.hub.putXAICreds(r.Context(), workerID, accountID, xaiCreds{TeamID: teamID, Key: key}); err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "failed to store management key"})
		return
	}
	s.hub.forgetXAIBalance(workerID, accountID)
	s.hub.recordAudit(r.Context(), store.AuditEvent{
		Action:   AuditXAIKeySet,
		Message:  "Stored xAI management key for Grok account " + accountID,
		MetaJSON: auditMeta(map[string]any{"worker_id": workerID, "account_id": accountID}),
	})
	s.hub.refreshXAIBalance(r.Context(), workerID, accountID, true)
	s.hub.broadcastAccounts(r.Context(), workerID)
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "configured": true})
}

// handleDeleteXAIManagementKey serves DELETE /api/agents/accounts/xai-management-key
// ?worker_id=&account_id=.
func (s *Server) handleDeleteXAIManagementKey(w http.ResponseWriter, r *http.Request) {
	workerID := strings.TrimSpace(r.URL.Query().Get("worker_id"))
	accountID := strings.TrimSpace(r.URL.Query().Get("account_id"))
	if workerID == "" || accountID == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "worker_id and account_id are required"})
		return
	}
	if err := s.hub.deleteXAICreds(r.Context(), workerID, accountID); err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "failed to remove management key"})
		return
	}
	s.hub.recordAudit(r.Context(), store.AuditEvent{
		Action:   AuditXAIKeyDelete,
		Message:  "Removed xAI management key for Grok account " + accountID,
		MetaJSON: auditMeta(map[string]any{"worker_id": workerID, "account_id": accountID}),
	})
	s.hub.broadcastAccounts(r.Context(), workerID)
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "configured": false})
}
