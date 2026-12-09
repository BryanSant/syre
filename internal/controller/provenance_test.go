package controller

import (
	"strings"
	"testing"
	"time"

	"github.com/BryanSant/syre/internal/provenance"
	"github.com/BryanSant/syre/internal/tokenbudget/tokenbudgettest"
)

// A line's blame for an agent (code_blame, inspect kind=blame) stays under 200 tokens with
// everything a merge can carry, dropping whole lines from the least telling up; the review
// comment on the line and where the work landed stay.
func TestRenderBlameStaysUnderItsTokenBudget(t *testing.T) {
	t.Parallel()
	long := strings.Repeat("a long sentence about the work ", 20)
	m := &provenance.Merge{IssueSID: "I7QK3M", IssueTitle: long, ChatSID: "C9X2PA", Agent: "claude", Model: "opus", Summary: long,
		Commit: strings.Repeat("1a2b3c4d", 5), Branch: "main", MergedAt: time.Date(2026, 12, 6, 0, 0, 0, 0, time.UTC),
		Decisions: []provenance.Decision{{Body: long}, {Body: long}, {Body: long}}}
	b := provenance.LineBlame{Repo: "api", Path: "internal/auth/rotate.go", Line: 42, Confidence: provenance.ConfidenceFingerprint,
		Match: &provenance.MatchView{Context: 3, Of: 4}, Merge: m, Hunk: &provenance.Hunk{ChatSID: "C9X2PA", Seq: 2, Prompt: long},
		Note: "the hub does not have commit ffffffffffff",
		Comments: []provenance.ReviewComment{
			{Author: "alice@example.com", Body: "Return the count, not a constant. " + long, Round: 2, Status: provenance.CommentOutdated, Anchor: provenance.AnchorLine},
			{Author: "bob", Body: long, Round: 1, Status: provenance.CommentSent, Anchor: provenance.AnchorHunk, Start: 40, End: 44},
			{Author: "carol", Body: long, Status: provenance.CommentResolved, Anchor: provenance.AnchorFile},
		}}
	text := renderBlame(b)
	tokenbudgettest.Assert(t, "code_blame", text, 200)
	for _, want := range []string{"api internal/auth/rotate.go:42 fingerprint", "chat C9X2PA turn 2", "review r2 outdated by alice@example.com on this line: Return the count",
		"landed 1a2b3c4d1a2b in main on 2026-12-06"} {
		if !strings.Contains(text, want) {
			t.Errorf("the blame lacks %q:\n%s", want, text)
		}
	}
	if strings.HasSuffix(text, "…") {
		t.Errorf("the blame was cut mid-line:\n%s", text)
	}

	// A short blame keeps everything.
	b.Merge = &provenance.Merge{IssueSID: "I7QK3M", IssueTitle: "Rotate refresh tokens", Summary: "Tokens rotate.", Commit: m.Commit, Branch: "main",
		MergedAt: m.MergedAt, Decisions: []provenance.Decision{{Body: "Keep the window."}}}
	b.Hunk.Prompt, b.Note = "Rotate tokens", ""
	b.Comments = b.Comments[1:2]
	b.Comments[0].Body = "Check reuse."
	text = renderBlame(b)
	for _, want := range []string{"prompt: Rotate tokens", "summary: Tokens rotate.", "decision: Keep the window.", "review r1 sent by bob on lines 40-44: Check reuse."} {
		if !strings.Contains(text, want) {
			t.Errorf("the short blame lacks %q:\n%s", want, text)
		}
	}
}
