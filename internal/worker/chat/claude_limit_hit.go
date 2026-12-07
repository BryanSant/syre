package chat

import (
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/BryanSant/syre/internal/protocol"
)

// Claude Code writes no rate_limit_event to its transcripts, but it does record hitting
// a limit: an assistant API error entry ("error": "rate_limit") whose text says which
// limit and when it resets (SYR-3GQ0B), e.g.
//
//	You've hit your weekly limit · resets Nov 26 at 12am (America/Denver)
//	You've hit your session limit · resets 3pm (America/Denver)
//	5-hour limit reached ∙ resets 3:30pm
//	Claude AI usage limit reached|1700000000
var (
	claudeHitResetsRe = regexp.MustCompile(`(?i)resets\s+(?:on\s+|at\s+)?(.+?)\s*(?:\(([^)]+)\))?\s*$`)
	// claudeHitWhenRe splits the reset time: an optional "Mon DD" date (", " or " at "
	// before the time) and a clock time.
	claudeHitWhenRe = regexp.MustCompile(`(?i)^(?:([a-z]{3,9})\.?\s+(\d{1,2})(?:st|nd|rd|th)?(?:,?\s*(?:at\s+)?|\s+))?(\d{1,2})(?::(\d{2}))?\s*(am|pm)?$`)
)

// ClaudeLimitHit reads a Claude limit-hit message written at `at` into an exhausted
// window. Window is "" when the text doesn't say which limit (the caller then only
// knows the account hit one); ResetsAt is nil when it gives no time it can read. ok is
// false for text that isn't a limit hit.
func ClaudeLimitHit(text string, at time.Time) (rl protocol.AgentRateLimit, ok bool) {
	t := strings.TrimSpace(text)
	low := strings.ToLower(t)
	if !strings.Contains(low, "limit") || !(strings.Contains(low, "hit your") || strings.Contains(low, "limit reached") || strings.Contains(low, "reached your")) {
		return rl, false
	}
	rl = protocol.AgentRateLimit{State: protocol.RateLimitExhausted, UsedPercent: 100, Window: claudeHitWindow(low)}
	if r := claudeParseResetEpoch(t); r != nil {
		rl.ResetsAt = r
		return rl, true
	}
	if m := claudeHitResetsRe.FindStringSubmatch(claudeHitTail(t)); m != nil {
		rl.ResetsAt = claudeHitResetTime(strings.TrimSpace(m[1]), strings.TrimSpace(m[2]), at)
	}
	return rl, true
}

// claudeHitTail is the text after the last separator ("·", "∙", "|", "-"), where the
// reset time is.
func claudeHitTail(t string) string {
	for _, sep := range []string{"·", "∙", "•", " - "} {
		if i := strings.LastIndex(t, sep); i >= 0 {
			return strings.TrimSpace(t[i+len(sep):])
		}
	}
	if i := strings.Index(strings.ToLower(t), "resets"); i >= 0 {
		return t[i:]
	}
	return t
}

// claudeHitWindow names the window a limit-hit text speaks of.
func claudeHitWindow(low string) string {
	switch {
	case strings.Contains(low, "opus") && strings.Contains(low, "week"):
		return "seven_day_opus"
	case strings.Contains(low, "sonnet") && strings.Contains(low, "week"):
		return "seven_day_sonnet"
	case strings.Contains(low, "week"):
		return "seven_day"
	case strings.Contains(low, "5-hour"), strings.Contains(low, "5 hour"), strings.Contains(low, "five"),
		strings.Contains(low, "session limit"):
		return "five_hour"
	}
	return ""
}

// claudeHitResetTime reads "Nov 26 at 12am", "3pm" or "3:30pm" in zone (an IANA name,
// else the local zone) as the first such time after at, less a minute's slack.
func claudeHitResetTime(when, zone string, at time.Time) *time.Time {
	m := claudeHitWhenRe.FindStringSubmatch(strings.TrimSpace(when))
	if m == nil {
		return nil
	}
	loc := time.Local
	if zone != "" {
		if l, err := time.LoadLocation(zone); err == nil {
			loc = l
		}
	}
	if at.IsZero() {
		at = time.Now()
	}
	ref := at.In(loc)
	hour, _ := strconv.Atoi(m[3])
	minute := 0
	if m[4] != "" {
		minute, _ = strconv.Atoi(m[4])
	}
	switch strings.ToLower(m[5]) {
	case "am":
		if hour == 12 {
			hour = 0
		}
	case "pm":
		if hour < 12 {
			hour += 12
		}
	}
	if hour > 23 || minute > 59 {
		return nil
	}
	floor := at.Add(-time.Minute)
	var t time.Time
	if m[1] != "" {
		month, ok := claudeHitMonth(m[1])
		day, _ := strconv.Atoi(m[2])
		if !ok || day < 1 || day > 31 {
			return nil
		}
		t = time.Date(ref.Year(), month, day, hour, minute, 0, 0, loc)
		if t.Before(floor) {
			t = t.AddDate(1, 0, 0) // a reset in January read in December
		}
	} else {
		t = time.Date(ref.Year(), ref.Month(), ref.Day(), hour, minute, 0, 0, loc)
		if t.Before(floor) {
			t = t.AddDate(0, 0, 1)
		}
	}
	u := t.UTC()
	return &u
}

func claudeHitMonth(s string) (time.Month, bool) {
	s = strings.ToLower(s)
	if len(s) < 3 {
		return 0, false
	}
	for m := time.January; m <= time.December; m++ {
		if name := strings.ToLower(m.String()); name[:3] == s[:3] && (len(s) == 3 || strings.HasPrefix(name, s) || s == "sept") {
			return m, true
		}
	}
	return 0, false
}
