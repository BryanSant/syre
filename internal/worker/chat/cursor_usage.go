package chat

// Cursor plan usage from api2.cursor.sh's DashboardService (SYR-3SR3E), else cursor.com's
// dashboard API (SYR-621BR), with the login cursor-agent itself uses. The token is read per
// account from the file store (AGENT_CLI_CREDENTIAL_STORE=file, which syred sets on macOS:
// cursor_store.go), else the Linux keyring (secret-tool). Syre never reads the macOS
// Keychain for it: each read could raise a dialog.

import (
	"context"
	"encoding/base64"
	"errors"
	"math"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/BryanSant/syre/internal/protocol"
)

var cursorHTTP = newUsageClient()

// cursorBase is cursor.com (tests point it at a fake).
var cursorBase = "https://cursor.com"

// cursorToken finds the account's access token; note explains when there is none.
var cursorToken = func(ctx context.Context, acct Account) (token, note string) {
	paths := []string{filepath.Join(accountDir(acct, "CURSOR_CONFIG_DIR", ".cursor"), "auth.json")}
	if cursorDefaultLogin(acct) || strings.TrimSpace(acct.Env["HOME"]) != "" {
		// The file store's own place, under HOME: the default login's, or an account's
		// own HOME's. A second account on the default HOME never reads the first's.
		paths = append(paths, cursorAuthFile(acct, runtime.GOOS))
	}
	for _, path := range paths {
		if raw, err := os.ReadFile(path); err == nil {
			var f struct {
				AccessToken string `json:"accessToken"`
			}
			if unmarshal(raw, &f) == nil && f.AccessToken != "" {
				return f.AccessToken, ""
			}
		}
	}
	// The keyrings below hold one login per OS user, not per account: use them only for
	// an account on the default dirs and store, so a second account never shows the
	// first one's usage.
	if !cursorDefaultLogin(acct) {
		return "", "This Cursor account has no auth.json in its own dir: set AGENT_CLI_CREDENTIAL_STORE=file for it to show usage"
	}
	switch runtime.GOOS {
	case "linux":
		out, code, err := RunQuick(ctx, "secret-tool", []string{"lookup", "service", "cursor-credentials", "account", "cursor-user"}, acct.Env, 5*time.Second)
		if err == nil && code == 0 {
			var f struct {
				AccessToken string `json:"accessToken"`
			}
			if unmarshal([]byte(strings.TrimSpace(out)), &f) == nil && f.AccessToken != "" {
				return f.AccessToken, ""
			}
		}
		return "", "Cursor's sign-in isn't readable here (keyring locked?)"
	case "darwin":
		return "", "Not signed in to Cursor for Syre: sign in from Syre (Syre keeps Cursor's login in ~/.cursor/auth.json, not the Keychain)"
	}
	return "", "Cursor's sign-in isn't readable here"
}

// cursorDefaultLogin reports whether the account uses cursor-agent's default login: no
// dir or HOME of its own and not the file store. Only that login lives in the OS keyring.
func cursorDefaultLogin(acct Account) bool {
	if strings.EqualFold(strings.TrimSpace(acct.Env[cursorStoreEnv]), "file") {
		return false
	}
	home, _ := os.UserHomeDir()
	if h := strings.TrimSpace(acct.Env["HOME"]); h != "" && filepath.Clean(h) != filepath.Clean(home) {
		return false
	}
	return filepath.Clean(accountDir(acct, "CURSOR_CONFIG_DIR", ".cursor")) == filepath.Join(home, ".cursor")
}

// cursorUsage fetches the account's plan usage. It asks api2.cursor.sh first, the
// Connect RPC behind cursor-agent's own /usage screen (SYR-3SR3E), with the login as a
// bearer token: that reports the Cursor Models and Other Models pools for team plans
// too, which cursor.com's usage-summary leaves out. When api2 answers nothing usable,
// cursor.com's dashboard API (SYR-621BR) is the fallback. Both are read-only: the token
// is never refreshed, written or logged.
func cursorUsage(ctx context.Context, acct Account) acpUsage {
	token, note := cursorToken(ctx, acct)
	apiKey := false
	if token == "" {
		// An account set up with a Cursor API key: only api2 takes it (as a bearer).
		if k := strings.TrimSpace(acct.Env["CURSOR_API_KEY"]); k != "" {
			token, apiKey = k, true
		}
	}
	if token == "" {
		return acpUsage{Note: note}
	}
	var sub string
	if !apiKey {
		s, exp, ok := jwtSubExp(token)
		if !ok {
			return acpUsage{Err: errors.New("the Cursor sign-in token is unreadable: run cursor-agent login")}
		}
		if !exp.IsZero() && time.Now().After(exp) {
			return acpUsage{Err: errors.New("the Cursor sign-in expired: run cursor-agent login")}
		}
		sub = s
	}
	if u, err := cursorConnectUsage(ctx, acct, token); err == nil || apiKey {
		return u
	}
	return cursorDashboardUsage(ctx, acct, sub, token)
}

// cursorAPI2Base is cursor-agent's backend (tests point it at a fake).
var cursorAPI2Base = "https://api2.cursor.sh"

// cursorConnectUsage calls aiserver.v1.DashboardService/GetCurrentPeriodUsage, an
// undocumented internal RPC, as a Connect unary JSON call. Without includePooledUsage a
// team account answers only displayThreshold (checked 2026-11-28). The plan name comes
// from GetPlanInfo, best effort.
func cursorConnectUsage(ctx context.Context, acct Account, token string) (acpUsage, error) {
	h := http.Header{}
	h.Set("Authorization", "Bearer "+token)
	h.Set("Connect-Protocol-Version", "1")
	key := "cursor-api2:" + acct.ID // its own backoff: a 401 here must not hold up the fallback
	svc := cursorAPI2Base + "/aiserver.v1.DashboardService/"
	body, err := cursorHTTP.Post(ctx, key, svc+"GetCurrentPeriodUsage", `{"includePooledUsage":true}`, h)
	if err != nil {
		return acpUsage{Err: err}, err
	}
	u, err := parseCursorConnectUsage(body)
	if err != nil {
		return acpUsage{Err: err}, err
	}
	if pb, err := cursorHTTP.Post(ctx, key, svc+"GetPlanInfo", "{}", h); err == nil {
		var p struct {
			PlanInfo struct {
				PlanName string `json:"planName"`
			} `json:"planInfo"`
		}
		if unmarshal(pb, &p) == nil {
			u.Plan = p.PlanInfo.PlanName
		}
	}
	return u, nil
}

// cursorNum is a number that proto3 JSON may quote (int64 fields arrive as strings).
type cursorNum float64

func (n *cursorNum) UnmarshalJSON(b []byte) error {
	s := strings.Trim(string(b), `"`)
	if s == "" || s == "null" {
		return nil
	}
	f, err := strconv.ParseFloat(s, 64)
	if err != nil {
		return err
	}
	*n = cursorNum(f)
	return nil
}

// parseCursorConnectUsage maps GetCurrentPeriodUsage: the plan total (a team's overall
// used/limit, else planUsage's total), Cursor Models (autoPercentUsed), Other Models
// (apiPercentUsed) and the on-demand spend limit when one is set, all resetting at
// billingCycleEnd (Unix ms).
func parseCursorConnectUsage(raw []byte) (acpUsage, error) {
	var s struct {
		BillingCycleStart string      `json:"billingCycleStart"`
		BillingCycleEnd   string      `json:"billingCycleEnd"`
		PlanUsage         *cursorPool `json:"planUsage"`
		SpendLimitUsage   *struct {
			LimitType       string    `json:"limitType"`
			OverallUsed     cursorNum `json:"overallUsed"`
			OverallLimit    cursorNum `json:"overallLimit"`
			PooledUsed      cursorNum `json:"pooledUsed"`
			PooledLimit     cursorNum `json:"pooledLimit"`
			IndividualUsed  cursorNum `json:"individualUsed"`
			IndividualLimit cursorNum `json:"individualLimit"`
		} `json:"spendLimitUsage"`
	}
	if err := unmarshal(raw, &s); err != nil {
		return acpUsage{}, errors.New("cursor current-period usage unreadable")
	}
	if s.PlanUsage == nil {
		return acpUsage{}, errors.New("cursor current-period usage has no plan usage")
	}
	reset := cursorTime(s.BillingCycleEnd)
	// The pools reset with the billing cycle: monthly on most plans, weekly on others
	// (grok 2.0's merged Cursor plans, INCLUDED_USAGE_PERIOD_WEEKLY).
	period := "monthly"
	if start := cursorTime(s.BillingCycleStart); start != nil && reset != nil && reset.Sub(*start) <= 10*24*time.Hour {
		period = "seven_day"
	}
	var u acpUsage
	add := func(window, label string, pct float64) {
		u.Windows = append(u.Windows, cursorWindow(strings.Replace(window, "monthly", period, 1), label, pct, reset))
	}
	sl := s.SpendLimitUsage
	team := sl != nil && sl.LimitType == "team"
	if team && sl.OverallLimit > 0 {
		add("monthly", "Plan total", float64(sl.OverallUsed/sl.OverallLimit*100))
	} else if pct, ok := s.PlanUsage.percent(); ok {
		add("monthly", "Plan total", pct)
	}
	if p := s.PlanUsage.AutoPercentUsed; p != nil {
		add("monthly_cursor_models", "Cursor Models", *p)
	}
	if p := s.PlanUsage.APIPercentUsed; p != nil {
		add("monthly_other_models", "Other Models", *p)
	}
	switch {
	case team && sl.PooledLimit > 0:
		add("monthly_on_demand", "On-demand", float64(sl.PooledUsed/sl.PooledLimit*100))
	case sl != nil && !team && sl.IndividualLimit > 0:
		add("monthly_on_demand", "On-demand", float64(sl.IndividualUsed/sl.IndividualLimit*100))
	}
	if len(u.Windows) == 0 {
		return u, errors.New("cursor current-period usage has no pools")
	}
	return u, nil
}

// cursorDashboardUsage reads cursor.com's dashboard API with the login as its session
// cookie (SYR-621BR).
func cursorDashboardUsage(ctx context.Context, acct Account, sub, token string) acpUsage {
	user := sub
	if i := strings.LastIndexByte(sub, '|'); i >= 0 {
		user = sub[i+1:]
	}
	h := http.Header{}
	h.Set("Cookie", "WorkosCursorSessionToken="+url.QueryEscape(user)+"%3A%3A"+token)
	h.Set("Origin", "https://cursor.com")
	h.Set("Referer", "https://cursor.com/dashboard")
	key := "cursor:" + acct.ID
	body, err := cursorHTTP.Get(ctx, key, cursorBase+"/api/usage-summary", h)
	if err != nil {
		// Old request-based plans: per-model request counts.
		if legacy, lerr := cursorHTTP.Get(ctx, key, cursorBase+"/api/usage?user="+url.QueryEscape(user), h); lerr == nil {
			if w, perr := parseCursorLegacyUsage(legacy); perr == nil {
				return acpUsage{Windows: w}
			}
		}
		return acpUsage{Err: err}
	}
	u, perr := parseCursorUsageSummary(body)
	// Unified plans (and accounts whose pools all read 0%) report their usage in the
	// current-period endpoint.
	if perr != nil || strings.HasPrefix(u.Plan, "unified_") || allZero(u.Windows) {
		if pb, err := cursorHTTP.Post(ctx, key, cursorBase+"/api/dashboard/get-current-period-usage", "{}", h); err == nil {
			if pu, err := parseCursorPeriodUsage(pb); err == nil && !allZero(pu.Windows) {
				pu.Plan = cmpOrString(pu.Plan, u.Plan)
				return pu
			}
		}
	}
	if perr != nil {
		return acpUsage{Err: perr}
	}
	return u
}

func allZero(ws []protocol.AgentRateLimit) bool {
	for _, w := range ws {
		if w.UsedPercent > 0 {
			return false
		}
	}
	return true
}

func jwtSubExp(token string) (string, time.Time, bool) {
	parts := strings.Split(token, ".")
	if len(parts) != 3 {
		return "", time.Time{}, false
	}
	raw, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return "", time.Time{}, false
	}
	var c struct {
		Sub string  `json:"sub"`
		Exp float64 `json:"exp"`
	}
	if unmarshal(raw, &c) != nil || c.Sub == "" {
		return "", time.Time{}, false
	}
	var exp time.Time
	if c.Exp > 0 {
		exp = time.Unix(int64(c.Exp), 0)
	}
	return c.Sub, exp, true
}

type cursorPool struct {
	Enabled          *bool    `json:"enabled"`
	Used             float64  `json:"used"`
	Limit            *float64 `json:"limit"`
	AutoPercentUsed  *float64 `json:"autoPercentUsed"`
	APIPercentUsed   *float64 `json:"apiPercentUsed"`
	TotalPercentUsed *float64 `json:"totalPercentUsed"`
}

func (p *cursorPool) percent() (float64, bool) {
	if p == nil || p.Enabled != nil && !*p.Enabled {
		return 0, false
	}
	if p.TotalPercentUsed != nil {
		return *p.TotalPercentUsed, true
	}
	if p.Limit != nil && *p.Limit > 0 {
		return p.Used / *p.Limit * 100, true
	}
	return 0, false
}

type cursorSummary struct {
	BillingCycleEnd string `json:"billingCycleEnd"`
	MembershipType  string `json:"membershipType"`
	IsUnlimited     bool   `json:"isUnlimited"`
	IndividualUsage struct {
		Plan     *cursorPool `json:"plan"`
		Overall  *cursorPool `json:"overall"`
		OnDemand *cursorPool `json:"onDemand"`
	} `json:"individualUsage"`
	TeamUsage struct {
		OnDemand *cursorPool `json:"onDemand"`
	} `json:"teamUsage"`
}

// parseCursorUsageSummary maps usage-summary: the plan total (monthly), Cursor Models
// and Other Models (individual plans), On-demand when enabled; all reset at the end of
// the billing cycle. An unlimited plan has no windows.
func parseCursorUsageSummary(raw []byte) (acpUsage, error) {
	var s cursorSummary
	if err := unmarshal(raw, &s); err != nil {
		return acpUsage{}, errors.New("cursor usage answer unreadable")
	}
	u := acpUsage{Plan: s.MembershipType}
	if s.IsUnlimited {
		u.Note = "Unlimited plan"
		return u, nil
	}
	reset := cursorTime(s.BillingCycleEnd)
	add := func(window, label string, pct float64) {
		u.Windows = append(u.Windows, cursorWindow(window, label, pct, reset))
	}
	total := s.IndividualUsage.Plan
	if total == nil || total.TotalPercentUsed == nil && total.Limit == nil {
		total = s.IndividualUsage.Overall
	}
	if pct, ok := total.percent(); ok {
		add("monthly", "Plan total", pct)
	}
	if p := s.IndividualUsage.Plan; p != nil {
		if p.AutoPercentUsed != nil {
			add("monthly_cursor_models", "Cursor Models", *p.AutoPercentUsed)
		}
		if p.APIPercentUsed != nil {
			add("monthly_other_models", "Other Models", *p.APIPercentUsed)
		}
	}
	od := s.IndividualUsage.OnDemand
	if od == nil || od.Enabled != nil && !*od.Enabled {
		od = s.TeamUsage.OnDemand
	}
	if pct, ok := od.percent(); ok {
		add("monthly_on_demand", "On-demand", pct)
	}
	if len(u.Windows) == 0 {
		return u, errors.New("cursor reported no usage pools")
	}
	return u, nil
}

// parseCursorPeriodUsage maps get-current-period-usage (unified plans).
func parseCursorPeriodUsage(raw []byte) (acpUsage, error) {
	var s struct {
		BillingCycleEnd string      `json:"billingCycleEnd"`
		PlanUsage       *cursorPool `json:"planUsage"`
	}
	if err := unmarshal(raw, &s); err != nil || s.PlanUsage == nil {
		return acpUsage{}, errors.New("cursor period usage has no plan usage")
	}
	reset := cursorTime(s.BillingCycleEnd)
	var u acpUsage
	if pct, ok := s.PlanUsage.percent(); ok {
		u.Windows = append(u.Windows, cursorWindow("monthly", "Plan total", pct, reset))
	}
	if p := s.PlanUsage.AutoPercentUsed; p != nil {
		u.Windows = append(u.Windows, cursorWindow("monthly_cursor_models", "Cursor Models", *p, reset))
	}
	if p := s.PlanUsage.APIPercentUsed; p != nil {
		u.Windows = append(u.Windows, cursorWindow("monthly_other_models", "Other Models", *p, reset))
	}
	if len(u.Windows) == 0 {
		return u, errors.New("cursor period usage has no pools")
	}
	return u, nil
}

// parseCursorLegacyUsage maps the old /api/usage form: per-model request counts against
// a monthly maximum, from startOfMonth.
func parseCursorLegacyUsage(raw []byte) ([]protocol.AgentRateLimit, error) {
	var m map[string]any
	if err := unmarshal(raw, &m); err != nil {
		return nil, errors.New("cursor legacy usage unreadable")
	}
	var reset *time.Time
	if s, ok := m["startOfMonth"].(string); ok {
		if t := cursorTime(s); t != nil {
			r := t.AddDate(0, 1, 0)
			reset = &r
		}
	}
	names := make([]string, 0, len(m))
	for k := range m {
		names = append(names, k)
	}
	sort.Strings(names)
	var out []protocol.AgentRateLimit
	for _, name := range names {
		mm, ok := m[name].(map[string]any)
		if !ok {
			continue
		}
		n, _ := mm["numRequests"].(float64)
		max, ok := mm["maxRequestUsage"].(float64)
		if !ok || max <= 0 {
			continue
		}
		out = append(out, cursorWindow("monthly_"+codexLimitSlug(name), name, n/max*100, reset))
	}
	if len(out) == 0 {
		return nil, errors.New("cursor legacy usage has no limited models")
	}
	return out, nil
}

func cursorWindow(window, label string, pct float64, reset *time.Time) protocol.AgentRateLimit {
	pct = math.Round(min(max(pct, 0), 100)*10) / 10
	rl := protocol.AgentRateLimit{Window: window, Label: label, UsedPercent: pct, ResetsAt: reset, State: claudePercentState(pct)}
	if pct >= 100 {
		rl.State = "exhausted"
	}
	return rl
}

// cursorTime reads an RFC 3339 time or Unix milliseconds.
func cursorTime(s string) *time.Time {
	if t, err := time.Parse(time.RFC3339, s); err == nil {
		t = t.UTC()
		return &t
	}
	if ms, err := strconv.ParseInt(s, 10, 64); err == nil && ms > 0 {
		t := time.UnixMilli(ms).UTC()
		return &t
	}
	return nil
}
