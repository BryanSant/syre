package chat

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestParseGrokBillingForms(t *testing.T) {
	// Recorded (SuperGrok, 2026-11-28): the weekly credits are spent, wrapped in "config".
	raw, _ := os.ReadFile("testdata/grok/billing-credits.json")
	u, ok := parseGrokBilling(raw)
	if !ok || len(u.Windows) != 1 {
		t.Fatalf("credits: %+v %v", u, ok)
	}
	w := u.Windows[0]
	if w.Window != "seven_day" || w.UsedPercent != 100 || w.State != "exhausted" || w.ResetsAt == nil || w.ResetsAt.Format(time.RFC3339) != "2026-11-30T11:07:16Z" {
		t.Fatalf("credits window: %+v", w)
	}
	// The monthly form, values as strings or numbers.
	raw, _ = os.ReadFile("testdata/grok/billing-monthly.json")
	u, ok = parseGrokBilling(raw)
	if !ok || len(u.Windows) != 1 || u.Windows[0].Window != "monthly" || u.Windows[0].UsedPercent != 25 || u.Windows[0].State != "ok" {
		t.Fatalf("monthly: %+v %v", u, ok)
	}
	// No limit: nothing to show.
	if _, ok := parseGrokBilling([]byte(`{"config":{"monthlyLimit":{"val":0},"used":{"val":0}}}`)); ok {
		t.Fatal("a zero limit read as usage")
	}
}

func TestGrokLoginExpiredOrMissing(t *testing.T) {
	home := t.TempDir()
	acct := Account{ID: "grok", Env: map[string]string{"GROK_HOME": home}}
	if _, note := grokLogin(acct, time.Now()); !strings.Contains(note, "Not signed in") {
		t.Fatalf("missing: %q", note)
	}
	soon := time.Now().Add(2 * time.Minute).UTC().Format(time.RFC3339Nano)
	if err := os.WriteFile(filepath.Join(home, "auth.json"), []byte(`{"https://auth.x.ai::abc":{"key":"k1","user_id":"u","expires_at":"`+soon+`"}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if a, note := grokLogin(acct, time.Now()); a.Key != "" || !strings.Contains(note, "run grok once") {
		t.Fatalf("expiring: %+v %q", a, note)
	}
	later := time.Now().Add(time.Hour).UTC().Format(time.RFC3339Nano)
	if err := os.WriteFile(filepath.Join(home, "auth.json"), []byte(`{"https://auth.x.ai":{"key":"k2","user_id":"u2","expires_at":"`+later+`"}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if a, _ := grokLogin(acct, time.Now()); a.Key != "k2" || a.UserID != "u2" {
		t.Fatalf("valid: %+v", a)
	}
	if u := grokUsage(t.Context(), Account{ID: "g", Env: map[string]string{"GROK_HOME": t.TempDir()}}); u.Note == "" || len(u.Windows) != 0 {
		t.Fatalf("no login: %+v", u)
	}
}

// grok 2.0 signs in through Cursor ("cursor::session") and stops refreshing its auth.x.ai
// login: usage comes from Cursor's DashboardService with the Cursor session, shaped like
// the real answer of 2026-11-30 (weekly plan, merged).
func TestGrokCursorSessionUsage(t *testing.T) {
	f := &fakeCursorAPI2{usage: []byte(`{"billingCycleStart":"1796036836366","billingCycleEnd":"1796641636366","planUsage":{"autoPercentUsed":2.14,"totalPercentUsed":2.14},"spendLimitUsage":{"limitType":"user"},"displayThreshold":200,"enabled":true}`),
		plan: []byte(`{"planInfo":{"planName":"Premium","includedUsagePeriod":"INCLUDED_USAGE_PERIOD_WEEKLY"},"isMerged":true}`)}
	srv := f.serve(t)
	withFakeCursor(t, srv)
	home := t.TempDir()
	past := time.Now().Add(-time.Hour).UTC().Format(time.RFC3339Nano)
	later := time.Now().Add(24 * time.Hour).UTC().Format(time.RFC3339Nano)
	if err := os.WriteFile(filepath.Join(home, "auth.json"), []byte(`{"cursor::session":{"key":"cur-key","user_id":"u","expires_at":"`+later+`"},"https://auth.x.ai::abc":{"key":"x-old","expires_at":"`+past+`"}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	acct := Account{ID: "grok", Env: map[string]string{"GROK_HOME": home}}
	if a, note := grokLogin(acct, time.Now()); a.Key != "cur-key" || !a.Cursor || note != "" {
		t.Fatalf("login: %+v %q", a, note)
	}
	u := grokUsage(t.Context(), acct)
	if u.Err != nil || u.Plan != "Premium" || len(u.Windows) == 0 || f.auth != "Bearer cur-key" {
		t.Fatalf("usage: %+v auth ok=%v", u, f.auth == "Bearer cur-key")
	}
	// An expired Cursor session with no other login says so.
	if err := os.WriteFile(filepath.Join(home, "auth.json"), []byte(`{"cursor::session":{"key":"cur-key","expires_at":"`+past+`"}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if a, note := grokLogin(acct, time.Now()); a.Key != "" || !strings.Contains(note, "expired") {
		t.Fatalf("expired: %+v %q", a, note)
	}
}

// A 7-day billing cycle (weekly plans) gives weekly windows, a month monthly ones.
func TestCursorConnectUsagePeriod(t *testing.T) {
	week, err := parseCursorConnectUsage([]byte(`{"billingCycleStart":"1796036836366","billingCycleEnd":"1796641636366","planUsage":{"autoPercentUsed":2,"totalPercentUsed":2}}`))
	if err != nil || week.Windows[0].Window != "seven_day" || week.Windows[1].Window != "seven_day_cursor_models" {
		t.Fatalf("weekly: %+v %v", week.Windows, err)
	}
	month, err := parseCursorConnectUsage([]byte(`{"billingCycleStart":"1793964836366","billingCycleEnd":"1796641636366","planUsage":{"totalPercentUsed":2}}`))
	if err != nil || month.Windows[0].Window != "monthly" {
		t.Fatalf("monthly: %+v %v", month.Windows, err)
	}
}
