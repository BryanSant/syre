package protocol

import (
	"strings"
	"testing"
	"unicode/utf8"
)

func TestExtractLastParagraph(t *testing.T) {
	tests := []struct {
		name string
		in   string
		max  int
		want string
	}{
		{
			name: "empty",
			in:   "   \n\n  ",
			want: "",
		},
		{
			name: "multi paragraph prose returns last",
			in:   "First I checked the config.\n\nThen I updated the cache.\n\nAll 14 tests now pass and the build is clean.",
			want: "All 14 tests now pass and the build is clean.",
		},
		{
			name: "collapses soft wrapped prose lines",
			in:   "Intro paragraph.\n\nAll tests pass\nand the migration completed\nwithout errors.",
			want: "All tests pass and the migration completed without errors.",
		},
		{
			name: "strips light inline markdown",
			in:   "## Summary\n\nUpdated `live-work.ts` and **verified** [the PR](https://example.com/pr/1) with ~~old~~ new behavior.",
			want: "Updated live-work.ts and verified the PR with old new behavior.",
		},
		{
			name: "skips trailing fenced code block for preceding prose",
			in:   "I ran the full suite and everything is green.\n\n```bash\ngo test ./...\nPASS\n```\n",
			want: "I ran the full suite and everything is green.",
		},
		{
			name: "skips trailing horizontal rule",
			in:   "Finished deploying the service.\n\n---",
			want: "Finished deploying the service.",
		},
		{
			name: "falls back to code block when reply is only code",
			in:   "```text\nok  github.com/BryanSant/syre/internal/protocol\n```",
			want: "ok  github.com/BryanSant/syre/internal/protocol",
		},
		{
			name: "preserves line breaks in concluding bullet list",
			in:   "Done:\n\n- Fixed the timer\n- Added `settlement` tooltip",
			want: "- Fixed the timer\n- Added settlement tooltip",
		},
		{
			name: "truncates long paragraph at word boundary",
			in:   "This is a fairly long final settlement paragraph that should be cleanly truncated at a word boundary.",
			max:  40,
			want: "This is a fairly long final settlement…",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := ExtractLastParagraph(tc.in, tc.max)
			if got != tc.want {
				t.Fatalf("ExtractLastParagraph() = %q, want %q", got, tc.want)
			}
			limit := tc.max
			if limit <= 0 {
				limit = MaxSettlementRunes
			}
			if utf8.RuneCountInString(got) > limit {
				t.Fatalf("length %d exceeds max %d: %q", utf8.RuneCountInString(got), limit, got)
			}
		})
	}
}

func TestExtractLastParagraphDefaultCap(t *testing.T) {
	long := strings.Repeat("word ", 300)
	got := ExtractLastParagraph(long, 0)
	if utf8.RuneCountInString(got) > MaxSettlementRunes {
		t.Fatalf("length %d exceeds MaxSettlementRunes (%d)", utf8.RuneCountInString(got), MaxSettlementRunes)
	}
	if !strings.HasSuffix(got, "…") {
		t.Fatalf("expected ellipsis suffix, got %q", got[len(got)-10:])
	}
}

func TestObservedReplyTail(t *testing.T) {
	if got := ObservedReplyTail("  Should I push the tag?\n"); got != "Should I push the tag?" {
		t.Fatalf("short reply = %q, want it trimmed and whole", got)
	}
	// A reply over the cap keeps its end, from a line start.
	long := strings.Repeat("é", MaxObservedReplyTailRunes) + "\nearlier line\n\nShould I push the tag?"
	got := ObservedReplyTail(long)
	if got != "earlier line\n\nShould I push the tag?" {
		t.Fatalf("long reply tail = %q, want the whole lines at its end", got)
	}
	if again := ObservedReplyTail(got); again != got {
		t.Fatalf("a tail within the cap changed: %q -> %q", got, again)
	}
	// One line longer than the cap is cut to the cap.
	if n := utf8.RuneCountInString(ObservedReplyTail(strings.Repeat("x", 3*MaxObservedReplyTailRunes))); n != MaxObservedReplyTailRunes {
		t.Fatalf("one long line = %d runes, want %d", n, MaxObservedReplyTailRunes)
	}
}
