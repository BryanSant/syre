package controller

import (
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/BryanSant/syre/internal/store"
)

// A clipped comment body that ends inside a multi-byte character stays valid UTF-8.
func TestRenderIssueCommentLineClipsOnACharacter(t *testing.T) {
	body := strings.Repeat("a", 9) + "é" + strings.Repeat("b", 20) // é spans bytes 9 and 10
	got := renderIssueCommentLine(store.IssueComment{Author: "w", Body: body}, 10)
	if !utf8.ValidString(got) {
		t.Fatalf("clipped comment is not valid UTF-8: %q", got)
	}
	if !strings.Contains(got, strings.Repeat("a", 9)+" ...") {
		t.Fatalf("clipped comment = %q, want the 9 a's then the marker", got)
	}
}
