package observe

import (
	"testing"

	"github.com/BryanSant/syre/internal/protocol"
)

func rateLimits(evs []protocol.AgentChatEvent) []protocol.AgentRateLimit {
	var out []protocol.AgentRateLimit
	for _, ev := range evs {
		if ev.Kind == protocol.EventRateLimit && ev.RateLimit != nil {
			out = append(out, *ev.RateLimit)
		}
	}
	return out
}

// A codex rollout's token_count records carry the account's windows (SYR-GXZ68).
func TestCodexEventsRateLimits(t *testing.T) {
	line := `{"timestamp":"2026-11-30T01:02:20.585Z","type":"event_msg","payload":{"type":"token_count","info":null,` +
		`"rate_limits":{"limit_id":"codex","limit_name":null,"primary":{"used_percent":7.0,"window_minutes":300,"resets_at":1796018106},` +
		`"secondary":{"used_percent":31.0,"window_minutes":10080,"resets_at":1796604906},"plan_type":"plus","rate_limit_reached_type":null}}}` + "\n"
	got := rateLimits(CodexEvents("sid", []byte(line)))
	if len(got) != 2 || got[0].Window != "five_hour" || got[0].UsedPercent != 7 || got[1].Window != "seven_day" || got[1].UsedPercent != 31 {
		t.Fatalf("rate limits = %+v", got)
	}
	if got[0].ObservedAt == nil || got[0].ObservedAt.Format("15:04:05") != "01:02:20" {
		t.Fatalf("observed at = %v, want the record's time", got[0].ObservedAt)
	}
}

// Claude transcripts record a usage limit hit as an API error entry (SYR-3GQ0B).
func TestClaudeEventsLimitHit(t *testing.T) {
	line := `{"type":"assistant","uuid":"u1","timestamp":"2026-11-23T07:51:43.126Z","error":"rate_limit","isApiErrorMessage":true,` +
		`"message":{"id":"m1","model":"<synthetic>","content":[{"type":"text","text":"You've hit your weekly limit · resets Nov 26 at 12am (UTC)"}]}}` + "\n"
	got := rateLimits(ClaudeEvents("sid", []byte(line)))
	if len(got) != 1 || got[0].Window != "seven_day" || got[0].State != "exhausted" || got[0].ResetsAt == nil {
		t.Fatalf("rate limits = %+v", got)
	}
	if got[0].ResetsAt.Format("2006-01-02 15:04") != "2026-11-26 00:00" || got[0].ObservedAt == nil {
		t.Fatalf("limit hit = %+v", got[0])
	}

	auth := `{"type":"assistant","uuid":"u2","timestamp":"2026-11-23T07:51:43.126Z","error":"authentication_failed","isApiErrorMessage":true,` +
		`"message":{"id":"m2","content":[{"type":"text","text":"Not logged in · Please run /login"}]}}` + "\n"
	if got := rateLimits(ClaudeEvents("sid", []byte(auth))); len(got) != 0 {
		t.Fatalf("an auth error produced rate limits: %+v", got)
	}
}
