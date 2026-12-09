package question

import (
	"strings"
	"testing"
	"time"

	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/store"
)

func TestValidateAskRejectsUnderSpecifiedQuestions(t *testing.T) {
	t.Parallel()
	good := AskUserInput{
		Question: "Accept the shortened exit criteria on SYR-2Q0CH?", Context: "SYR-2Q0CH 'Questions and steering'", WhyNow: "Closing waits on it",
		Options:   []AskOption{{Label: "Yes", Consequence: "Closes today", Recommended: true}, {Label: "No", Consequence: "Stays open"}},
		Rationale: "e2e covers it",
	}
	if err := validateAsk(normalizeAskInput(good)); err != nil {
		t.Fatalf("good question rejected: %v", err)
	}
	cases := []struct {
		name    string
		mutate  func(*AskUserInput)
		missing []string
		says    string
	}{
		{"the user's example", func(in *AskUserInput) {
			*in = AskUserInput{Question: "Accept the shortened exit criteria on JK-ABC12?", Options: []AskOption{{Label: "Yes (recommended)"}, {Label: "No keep the strict exit criteria"}}}
		}, []string{"context", "why_now", "consequence", "rationale"}, `why you recommend "Yes"`},
		{"no context", func(in *AskUserInput) { in.Context = " " }, []string{"context"}, "issue/PR/files with their titles"},
		{"no why_now", func(in *AskUserInput) { in.WhyNow = "" }, []string{"why_now"}, "what is blocked"},
		{"missing consequence", func(in *AskUserInput) { in.Options[1].Consequence = "" }, []string{"consequence"}, `option 2 ("No")`},
		{"recommendation without rationale", func(in *AskUserInput) { in.Rationale = "" }, []string{"rationale"}, `why you recommend "Yes"`},
		{"two recommended", func(in *AskUserInput) { in.Options[1].Recommended = true }, []string{"recommended"}, "at most one option"},
		{"one option", func(in *AskUserInput) { in.Options = in.Options[:1] }, []string{"options"}, "at least two"},
	}
	for _, c := range cases {
		in := good
		in.Options = append([]AskOption(nil), good.Options...)
		c.mutate(&in)
		err := validateAsk(normalizeAskInput(in))
		if err == nil {
			t.Fatalf("%s: accepted", c.name)
		}
		if strings.Join(err.missing, ",") != strings.Join(c.missing, ",") || !strings.Contains(err.Error(), c.says) || !strings.Contains(err.Error(), "call ask_user again") {
			t.Errorf("%s: missing %v, error:\n%s", c.name, err.missing, err.Error())
		}
	}
	// "(recommended)" decorations become the flag.
	n := normalizeAskInput(AskUserInput{Options: []AskOption{{Label: "A"}, {Label: "B (recommended)"}}})
	if n.Options[0].Recommended || !n.Options[1].Recommended || n.Options[1].Label != "B" {
		t.Fatalf("normalize: %+v", n.Options)
	}
	// Free-form questions need no options.
	if err := validateAsk(normalizeAskInput(AskUserInput{Question: "Which port?", Context: "Dev server", WhyNow: "Can't start it"})); err != nil {
		t.Fatalf("free-form rejected: %v", err)
	}
}

func TestParseDraft(t *testing.T) {
	t.Parallel()
	q := store.Question{AllowText: true, Options: []store.QuestionOption{{ID: "option_1", Label: "Yes"}, {ID: "option_2", Label: "No, keep the strict exit criteria"}}}
	for in, want := range map[string]store.QuestionDraft{
		"It covers the flow.\nDRAFT ANSWER: Yes":                            {OptionID: "option_1", Label: "Yes"},
		"Because.\n**DRAFT ANSWER:** \"No, keep the strict exit criteria\"": {OptionID: "option_2", Label: "No, keep the strict exit criteria"},
		"x\nDRAFT ANSWER: option 2":                                         {OptionID: "option_2", Label: "No, keep the strict exit criteria"},
		"x\nDRAFT ANSWER: Yes (recommended)":                                {OptionID: "option_1", Label: "Yes"},
		"x\nDRAFT ANSWER: Yes — but do the phone run next week":             {OptionID: "option_1", Label: "Yes", Text: "but do the phone run next week"},
		"x\nDRAFT ANSWER: Schedule the phone run for Friday, then close":    {Text: "Schedule the phone run for Friday, then close"},
	} {
		display, d := parseDraft(in, q)
		if d == nil || *d != want || strings.Contains(display, "DRAFT ANSWER") {
			t.Errorf("parseDraft(%q) = %q, %+v; want %+v", in, display, d, want)
		}
	}
	// The longest label the draft starts with wins, whatever the options' order.
	keep := store.Question{Options: []store.QuestionOption{{ID: "option_1", Label: "Keep"}, {ID: "option_2", Label: "Keep strict"}}}
	if _, d := parseDraft("x\nDRAFT ANSWER: Keep strict, it is safer", keep); d == nil || d.OptionID != "option_2" || d.Text != "it is safer" {
		t.Errorf("parseDraft(Keep strict) = %+v", d)
	}
	if _, d := parseDraft("No draft here.", q); d != nil {
		t.Errorf("unexpected draft %+v", d)
	}
}

// fileActivity counts each tool call once, from whichever of its events names the file
// (a call's first event may not carry its paths yet).
func TestFileActivityCountsEachCallOnce(t *testing.T) {
	t.Parallel()
	calls := []*protocol.AgentToolCall{
		{ID: "1", Kind: protocol.ToolEdit},
		{ID: "1", Kind: protocol.ToolEdit, Paths: []string{"/repo/internal/a.go"}},
		{ID: "1", Kind: protocol.ToolEdit, Paths: []string{"/repo/internal/a.go"}},
		{ID: "2", Kind: protocol.ToolRead, Paths: []string{"/repo/internal/a.go"}},
		{ID: "3", Kind: protocol.ToolRead, Paths: []string{"/repo/internal/b.go"}},
	}
	if got := fileActivity(calls, "internal/a.go:12"); got != "Edited 1×, read 1× in this session" {
		t.Fatalf("fileActivity = %q", got)
	}
	if got := fileActivity(calls, "c.go"); got != "" {
		t.Fatalf("fileActivity(untouched) = %q", got)
	}
}

func TestDetectRefs(t *testing.T) {
	t.Parallel()
	refs := detectRefs("Accept the shortened exit criteria on JK-ABC12? See PR #123, internal/controller/questions.go:42 and t7qk3m.", "cw47xk")
	var kinds []string
	for _, r := range refs {
		kinds = append(kinds, r.Kind+":"+r.Ref)
	}
	want := "issue:JK-ABC12 pr:#123 task:t7qk3m chat:cw47xk file:internal/controller/questions.go"
	if strings.Join(kinds, " ") != want {
		t.Fatalf("refs = %v", kinds)
	}
}

func TestAskUserImpactValidation(t *testing.T) {
	t.Parallel()
	base := AskUserInput{
		Question: "Drop the legacy index?",
		Context:  "Issue SYR-6J16V touches questions table.",
		WhyNow:   "Need to choose before writing SQL.",
		Options: []AskOption{
			{Label: "Yes", Consequence: "Removes unused index", Recommended: true},
			{Label: "No", Consequence: "Keeps index"},
		},
		Rationale: "Index is never read.",
	}

	// Empty impact defaults to medium and passes validation.
	if err := validateAsk(normalizeAskInput(base)); err != nil {
		t.Fatalf("empty impact should pass: %v", err)
	}
	// Valid levels (case-insensitive / trimmed) pass.
	for _, raw := range []string{"low", "MEDIUM", " high "} {
		in := base
		in.Impact = raw
		norm := normalizeAskInput(in)
		if err := validateAsk(norm); err != nil {
			t.Fatalf("impact %q should pass: %v", raw, err)
		}
		if norm.Impact != strings.ToLower(strings.TrimSpace(raw)) {
			t.Fatalf("normalized impact = %q, want %q", norm.Impact, strings.ToLower(strings.TrimSpace(raw)))
		}
	}
	// Invalid impact is rejected cleanly.
	bad := base
	bad.Impact = "critical"
	verr := validateAsk(normalizeAskInput(bad))
	if verr == nil || !strings.Contains(verr.Error(), "impact") {
		t.Fatalf("expected impact validation error, got %v", verr)
	}
}

func TestAskUserReversibilityValidation(t *testing.T) {
	t.Parallel()
	// Validate ask_user reversibility validation.
	baseAsk := AskUserInput{
		Question: "Drop legacy column?",
		Context:  "Schema cleanup for SYR-EVMCR",
		WhyNow:   "Blocks migration",
		Options: []AskOption{
			{Label: "Yes", Consequence: "Drops column permanently", Recommended: true},
			{Label: "No", Consequence: "Keeps column"},
		},
		Rationale: "Unused for 30 days",
	}
	okAsk := baseAsk
	okAsk.Reversibility = "HARD_TO_REVERSE"
	if verr := validateAsk(normalizeAskInput(okAsk)); verr != nil {
		t.Fatalf("expected valid hard_to_reverse ask_user, got %v", verr)
	}
	badAsk := baseAsk
	badAsk.Reversibility = "permanent"
	if verr := validateAsk(normalizeAskInput(badAsk)); verr == nil {
		t.Fatal("expected validation error for invalid reversibility")
	}
}

func TestRankDeterministicQueueOrder(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 12, 4, 12, 0, 0, 0, time.UTC)
	ptr := func(d time.Duration) *time.Time {
		tm := now.Add(d)
		return &tm
	}
	mk := func(id string, fn func(*View)) View {
		v := View{
			Question: store.Question{
				ID:           id,
				SID:          "q" + id,
				Status:       store.QuestionOpen,
				BlockedSince: now.Add(-5 * time.Minute),
				CreatedAt:    now.Add(-5 * time.Minute),
				UpdatedAt:    now.Add(-5 * time.Minute),
			},
		}
		if fn != nil {
			fn(&v)
		}
		return v
	}

	views := []View{
		// Closed items (bucket 2): newest UpdatedAt first.
		mk("closed-old", func(v *View) {
			v.Status = store.QuestionAnswered
			v.Impact = store.QuestionImpactHigh
			v.Blocks = []string{"i1", "i2", "i3"}
			v.UpdatedAt = now.Add(-10 * time.Minute)
		}),
		mk("closed-new", func(v *View) {
			v.Status = store.QuestionAnswered
			v.UpdatedAt = now.Add(-1 * time.Minute)
		}),
		// Snoozed item (bucket 1): after all active pending items even if high impact + blocks + countdown.
		mk("snoozed", func(v *View) {
			v.Impact = store.QuestionImpactHigh
			v.Reversibility = store.QuestionReversibilityHardToReverse
			v.Blocks = []string{"i1", "i2", "i3", "i4"}
			v.SnoozedUntil = ptr(30 * time.Minute)
			v.Delegation = &store.QuestionDelegation{State: store.DelegationDecided, DeliverAt: ptr(10 * time.Second)}
		}),
		// Tier 4: Wait age (oldest first) + CreatedAt fallback when BlockedSince is zero.
		mk("low-young", func(v *View) {
			v.Impact = store.QuestionImpactLow
			v.BlockedSince = now.Add(-2 * time.Minute)
		}),
		mk("low-old-created", func(v *View) {
			v.Impact = store.QuestionImpactLow
			v.BlockedSince = time.Time{}
			v.CreatedAt = now.Add(-20 * time.Minute)
		}),
		// Tier 3: Impact & reversibility (high > medium/"" > low; hard_to_reverse > reversible/"").
		mk("med-rev", func(v *View) {
			v.Impact = store.QuestionImpactMedium
			v.Reversibility = store.QuestionReversibilityReversible
		}),
		mk("med-default-older", func(v *View) {
			v.Impact = "" // treated as medium
			v.BlockedSince = now.Add(-10 * time.Minute)
		}),
		mk("med-hard", func(v *View) {
			v.Impact = store.QuestionImpactMedium
			v.Reversibility = store.QuestionReversibilityHardToReverse
		}),
		mk("high-rev", func(v *View) {
			v.Impact = store.QuestionImpactHigh
			v.Reversibility = store.QuestionReversibilityReversible
		}),
		mk("high-hard", func(v *View) {
			v.Impact = store.QuestionImpactHigh
			v.Reversibility = store.QuestionReversibilityHardToReverse
		}),
		// Held countdown does NOT win Tier 1 — falls through to Tier 3 (medium/reversible).
		mk("held-timer", func(v *View) {
			v.BlockedSince = now.Add(-1 * time.Minute)
			v.Delegation = &store.QuestionDelegation{
				State:     store.DelegationDecided,
				DeliverAt: ptr(5 * time.Second),
				HeldAt:    ptr(-10 * time.Second),
			}
		}),
		// Hard-stop permission does NOT win Tier 1 even if Delegation is present.
		mk("hard-stop", func(v *View) {
			v.HardStop = true
			v.BlockedSince = now.Add(-3 * time.Minute)
			v.Delegation = &store.QuestionDelegation{
				State:     store.DelegationDecided,
				DeliverAt: ptr(5 * time.Second),
			}
		}),
		// Tier 2: Downstream blast radius (len(Blocks) descending).
		mk("blocks-1-low", func(v *View) {
			v.Impact = store.QuestionImpactLow
			v.Blocks = []string{"i1"}
		}),
		mk("blocks-3-low", func(v *View) {
			v.Impact = store.QuestionImpactLow
			v.Blocks = []string{"i1", "i2", "i3"}
		}),
		// Tier 1: Active unheld countdowns first, soonest expiry first.
		mk("countdown-90s", func(v *View) {
			v.Impact = store.QuestionImpactLow
			v.Delegation = &store.QuestionDelegation{State: store.DelegationDecided, DeliverAt: ptr(90 * time.Second)}
		}),
		mk("countdown-20s", func(v *View) {
			v.Impact = store.QuestionImpactLow
			v.Delegation = &store.QuestionDelegation{State: store.DelegationDecided, DeliverAt: ptr(20 * time.Second)}
		}),
	}

	sortQueue(views, now)

	var got []string
	for _, v := range views {
		got = append(got, v.ID)
	}
	want := []string{
		// Tier 1: imminent unheld countdowns (soonest first)
		"countdown-20s",
		"countdown-90s",
		// Tier 2: downstream blast radius (more blocks first)
		"blocks-3-low",
		"blocks-1-low",
		// Tier 3: impact & reversibility
		"high-hard",
		"high-rev",
		"med-hard",
		// Tier 4: wait age among medium/reversible (10m, 5m, 3m, 1m)
		"med-default-older",
		"med-rev",
		"hard-stop",
		"held-timer",
		// Low impact sorted by wait age (20m via CreatedAt fallback, then 2m)
		"low-old-created",
		"low-young",
		// Snoozed pending after active pending
		"snoozed",
		// Closed after pending (newest UpdatedAt first)
		"closed-new",
		"closed-old",
	}
	if strings.Join(got, "|") != strings.Join(want, "|") {
		t.Fatalf("sortQueue order mismatch:\n got: %v\nwant: %v", got, want)
	}
}

func TestAutoPermOptionSelection(t *testing.T) {
	t.Parallel()

	// Prefers allow_once even when allow_always comes first.
	opts1 := []store.QuestionOption{
		{ID: "opt_always", Label: "Allow always", Kind: "allow_always"},
		{ID: "opt_once", Label: "Allow once", Kind: "allow_once"},
		{ID: "opt_deny", Label: "Deny", Kind: "reject_once"},
	}
	if got := autoPermissionOption(opts1); got == nil || got.ID != "opt_once" {
		t.Fatalf("expected allow_once option, got %+v", got)
	}

	// Falls back to allow_always when allow_once is absent.
	opts2 := []store.QuestionOption{
		{ID: "opt_deny", Label: "Reject", Kind: "reject_once"},
		{ID: "opt_always", Label: "Allow always", Kind: "allow_always"},
	}
	if got := autoPermissionOption(opts2); got == nil || got.ID != "opt_always" {
		t.Fatalf("expected allow_always fallback option, got %+v", got)
	}

	// Labels are never guessed at: options without kinds have no auto choice.
	opts3 := []store.QuestionOption{
		{ID: "allow_once", Label: "Allow always"},
		{ID: "opt_once", Label: "Allow this command"},
		{ID: "opt_deny", Label: "Yes"},
	}
	if got := autoPermissionOption(opts3); got != nil {
		t.Fatalf("expected no option without kinds, got %+v", got)
	}

	// Returns nil if only reject options exist.
	opts4 := []store.QuestionOption{
		{ID: "opt_deny", Label: "Deny", Kind: "reject_once"},
	}
	if got := autoPermissionOption(opts4); got != nil {
		t.Fatalf("expected nil when no allow option exists, got %+v", got)
	}
}

// Muse, agy and claude end an ask_user wait before their MCP clients cut the call.
func TestAskWaitHoldsAgentsToTheirToolLimits(t *testing.T) {
	t.Parallel()
	const hubWait = 30 * time.Minute
	s := New(Deps{AskTimeout: func() time.Duration { return hubWait }})
	if got := s.askWait("muse"); got != 120*time.Second {
		t.Errorf("muse ask wait = %v, want 120s", got)
	}
	if got := s.askWait("agy"); got != 170*time.Second {
		t.Errorf("agy ask wait = %v, want 170s", got)
	}
	if got := s.askWait("claude"); got != 100*time.Second {
		t.Errorf("claude ask wait = %v, want 100s", got)
	}
	if got := s.askWait("codex"); got != hubWait {
		t.Errorf("codex ask wait = %v, want the hub's %v", got, hubWait)
	}
}
