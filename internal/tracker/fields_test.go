package tracker

import (
	"slices"
	"testing"

	"github.com/BryanSant/syre/internal/store"
)

func TestAcceptanceSectionRoundTrips(t *testing.T) {
	body := "Users are logged out after a refresh.\r\n\r\n### Acceptance criteria:\r\n- [x] refresh keeps the session\r\n* [ ] covered by a test\r\nnot an item\r\n\r\n### Notes\r\nsee #12"
	rest, items, ok := SplitAcceptance(body)
	if !ok || len(items) != 2 || !items[0].Done || items[1].Done || items[1].Text != "covered by a test" {
		t.Fatalf("split: ok=%v items=%+v", ok, items)
	}
	if rest != "Users are logged out after a refresh.\n\n### Notes\nsee #12" {
		t.Fatalf("rest = %q", rest)
	}
	joined := JoinAcceptance(rest, items)
	rest2, items2, ok := SplitAcceptance(joined)
	if !ok || rest2 != rest || !slices.Equal(items2, items) {
		t.Fatalf("round trip: %q %+v", rest2, items2)
	}
	if _, items, ok := SplitAcceptance("no section here"); ok || items != nil {
		t.Fatal("a body without the section has no acceptance")
	}
	if JoinAcceptance("body", nil) != "body" {
		t.Fatal("no items: body unchanged")
	}
}

func TestLabelFieldsRoundTrip(t *testing.T) {
	f := ReadLabels([]string{"backend", "Bug", "priority: p1", "ready", "enhancement"}, "ready")
	if f.Kind != store.IssueKindBug || f.Priority != "P1" || !f.Ready || !slices.Equal(f.Rest, []string{"backend", "enhancement"}) {
		t.Fatalf("read: %+v", f)
	}
	labels := f.Labels("ready")
	if !slices.Equal(labels, []string{"backend", "enhancement", "bug", "P1", "ready"}) {
		t.Fatalf("labels = %v", labels)
	}
	if g := ReadLabels(labels, "ready"); g.Kind != f.Kind || g.Priority != f.Priority || g.Ready != f.Ready || !slices.Equal(g.Rest, f.Rest) {
		t.Fatalf("re-read: %+v", g)
	}
	if f := ReadLabels([]string{"feature"}, ""); f.Kind != store.IssueKindFeature || !slices.Equal(f.Labels(""), []string{"feature"}) {
		t.Fatalf("feature: %+v %v", f, f.Labels(""))
	}
}
