package chat

// Plan usage from Cursor's DashboardService (api2.cursor.sh). grok 2.0 (Grok Build, which
// replaced cursor-agent) signs in through Cursor, and its plan is a Cursor one: usage
// comes from GetCurrentPeriodUsage with the account's Cursor session (grok_usage.go). An
// undocumented internal RPC, called as a Connect unary JSON call; read-only, the token
// is never refreshed, written or logged.

import (
	"context"
	"errors"
	"math"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/BryanSant/syre/internal/protocol"
)

var cursorHTTP = newUsageClient()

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

func cursorWindow(window, label string, pct float64, reset *time.Time) protocol.AgentRateLimit {
	pct = math.Round(min(max(pct, 0), 100)*10) / 10
	rl := protocol.AgentRateLimit{Window: window, Label: label, UsedPercent: pct, ResetsAt: reset, State: claudePercentState(pct)}
	if pct >= 100 {
		rl.State = protocol.RateLimitExhausted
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
