package chat

import (
	"testing"
	"time"
)

func TestClaudeLimitHit(t *testing.T) {
	denver, err := time.LoadLocation("America/Denver")
	if err != nil {
		t.Skip("no tz database:", err)
	}
	// Written 2026-11-23 00:51 Denver time (the entry seen on a real machine).
	at := time.Date(2026, 11, 23, 7, 51, 43, 0, time.UTC)
	cases := []struct {
		text   string
		window string
		resets time.Time // zero: none
	}{
		{"You've hit your weekly limit · resets Nov 26 at 12am (America/Denver)", "seven_day",
			time.Date(2026, 11, 26, 0, 0, 0, 0, denver)},
		{"You've hit your session limit · resets 3pm (America/Denver)", "five_hour",
			time.Date(2026, 11, 23, 15, 0, 0, 0, denver)},
		{"5-hour limit reached ∙ resets 12:30am (America/Denver)", "five_hour",
			time.Date(2026, 11, 24, 0, 30, 0, 0, denver)}, // 00:30 already passed today
		{"You've hit your Opus weekly limit · resets Dec 2, 9am (America/Denver)", "seven_day_opus",
			time.Date(2026, 12, 2, 9, 0, 0, 0, denver)},
		{"Claude AI usage limit reached|1796000000", "", time.Unix(1796000000, 0)},
		{"You've hit your limit · resets soon", "", time.Time{}},
	}
	for _, c := range cases {
		rl, ok := ClaudeLimitHit(c.text, at)
		if !ok {
			t.Fatalf("%q: not read as a limit hit", c.text)
		}
		if rl.State != "exhausted" || rl.UsedPercent != 100 || rl.Window != c.window {
			t.Fatalf("%q: %+v", c.text, rl)
		}
		switch {
		case c.resets.IsZero() && rl.ResetsAt != nil:
			t.Fatalf("%q: resets %v, want none", c.text, rl.ResetsAt)
		case !c.resets.IsZero() && (rl.ResetsAt == nil || !rl.ResetsAt.Equal(c.resets)):
			t.Fatalf("%q: resets %v, want %v", c.text, rl.ResetsAt, c.resets.UTC())
		}
	}
	if _, ok := ClaudeLimitHit("Not logged in · Please run /login", at); ok {
		t.Fatal("an auth error read as a limit hit")
	}
}

// A December message about a January reset lands in the next year.
func TestClaudeLimitHitYearRollover(t *testing.T) {
	at := time.Date(2026, 12, 30, 12, 0, 0, 0, time.UTC)
	rl, ok := ClaudeLimitHit("You've hit your weekly limit · resets Jan 2 at 8am (UTC)", at)
	if !ok || rl.ResetsAt == nil || !rl.ResetsAt.Equal(time.Date(2027, 1, 2, 8, 0, 0, 0, time.UTC)) {
		t.Fatalf("rollover = %+v", rl)
	}
}

func TestCodexRolloutLimits(t *testing.T) {
	raw := []byte(`{"limit_id":"codex","limit_name":null,"primary":{"used_percent":12.5,"window_minutes":300,"resets_at":1796018106},` +
		`"secondary":{"used_percent":40,"window_minutes":10080,"resets_at":1796604906},"credits":{"has_credits":false,"unlimited":false,"balance":"0"},` +
		`"plan_type":"plus","rate_limit_reached_type":null}`)
	got := CodexRolloutLimits(raw)
	if len(got) != 2 || got[0].Window != "five_hour" || got[0].UsedPercent != 12.5 || got[1].Window != "seven_day" || got[1].UsedPercent != 40 {
		t.Fatalf("limits = %+v", got)
	}
	if got[0].ResetsAt == nil || got[0].ResetsAt.Unix() != 1796018106 {
		t.Fatalf("reset = %v", got[0].ResetsAt)
	}

	other := []byte(`{"limit_id":"gpt-5.5-max","limit_name":"GPT-5.5 Max","primary":{"used_percent":100,"window_minutes":300,"resets_at":1796018106},"rate_limit_reached_type":"primary"}`)
	got = CodexRolloutLimits(other)
	if len(got) != 1 || got[0].Window != "five_hour_gpt_5.5_max" || got[0].State != "exhausted" {
		t.Fatalf("model limit = %+v", got)
	}
	if CodexRolloutLimits(nil) != nil || CodexRolloutLimits([]byte("null")) != nil {
		t.Fatal("empty rate_limits produced windows")
	}
}
