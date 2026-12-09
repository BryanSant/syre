package tracker

import (
	"regexp"
	"slices"
	"strings"

	"github.com/BryanSant/syre/internal/store"
)

// Fields some trackers have no place for are carried in what they do have: acceptance
// items as a task list under an "Acceptance" heading of the body (GitHub Issues,
// Linear), and the issue's kind, priority and readiness as labels (GitHub Issues). Each
// is read on pull and written back on push the same way, so a round trip changes nothing.

// AcceptanceHeading heads the body section that holds the acceptance items.
const AcceptanceHeading = "## Acceptance"

var (
	headingLine = regexp.MustCompile(`^(#{1,6})\s+(.*?)\s*:?\s*$`)
	taskLine    = regexp.MustCompile(`^\s*[-*+]\s+\[([ xX])\]\s+(.*?)\s*$`)
	acceptance  = regexp.MustCompile(`(?i)^acceptance( criteria)?$`)
)

// SplitAcceptance takes the acceptance section out of body: the rest of the body, the
// section's task list items, and whether body has the section at all (an empty one
// included). The section runs from its heading to the next heading of its level or
// higher.
func SplitAcceptance(body string) (string, []store.AcceptanceItem, bool) {
	lines := strings.Split(strings.ReplaceAll(body, "\r\n", "\n"), "\n")
	start, level := -1, 0
	for i, l := range lines {
		if m := headingLine.FindStringSubmatch(l); m != nil && acceptance.MatchString(m[2]) {
			start, level = i, len(m[1])
			break
		}
	}
	if start < 0 {
		return body, nil, false
	}
	end := len(lines)
	for i := start + 1; i < len(lines); i++ {
		if m := headingLine.FindStringSubmatch(lines[i]); m != nil && len(m[1]) <= level {
			end = i
			break
		}
	}
	items := []store.AcceptanceItem{}
	for _, l := range lines[start+1 : end] {
		if m := taskLine.FindStringSubmatch(l); m != nil && m[2] != "" {
			items = append(items, store.AcceptanceItem{Text: m[2], Done: m[1] != " "})
		}
	}
	rest := append(slices.Clone(lines[:start]), lines[end:]...)
	return strings.TrimRight(strings.Join(rest, "\n"), " \t\n"), items, true
}

// JoinAcceptance appends the acceptance section to body; body is returned as it is when
// there are no items.
func JoinAcceptance(body string, items []store.AcceptanceItem) string {
	if len(items) == 0 {
		return body
	}
	var b strings.Builder
	if body = strings.TrimRight(body, " \t\r\n"); body != "" {
		b.WriteString(body)
		b.WriteString("\n\n")
	}
	b.WriteString(AcceptanceHeading)
	b.WriteString("\n\n")
	for _, a := range items {
		mark := " "
		if a.Done {
			mark = "x"
		}
		b.WriteString("- [" + mark + "] " + strings.TrimSpace(a.Text) + "\n")
	}
	return strings.TrimRight(b.String(), "\n")
}

// LabelFields are an issue's kind, priority and readiness as a tracker with labels only
// carries them, and its other labels.
type LabelFields struct {
	// Kind is the kind a label names (bug, chore, spike, epic, initiative; "feature" or
	// "enhancement" names feature and stays a label too); "" none.
	Kind store.IssueKind
	// Priority is P0..P3 from a label "P1", "priority: P1" or "priority/P1"; "" none.
	Priority string
	// Ready: the issue carries the ready label.
	Ready bool
	// Rest are the other labels, in the tracker's order.
	Rest []string
}

var priorityLabel = regexp.MustCompile(`(?i)^(?:priority\s*[:/]\s*)?(P[0-3])$`)

// kindLabels are the kinds a label stands for and is written back as.
var kindLabels = []store.IssueKind{store.IssueKindBug, store.IssueKindChore, store.IssueKindSpike, store.IssueKindEpic, store.IssueKindInitiative}

// ReadLabels splits a tracker's labels; ready is the ready label's name ("" none).
func ReadLabels(labels []string, ready string) LabelFields {
	f := LabelFields{Rest: []string{}}
	feature := false
	for _, l := range labels {
		name := strings.TrimSpace(l)
		switch {
		case name == "":
		case ready != "" && strings.EqualFold(name, ready):
			f.Ready = true
		case priorityLabel.MatchString(name) && f.Priority == "":
			f.Priority = strings.ToUpper(priorityLabel.FindStringSubmatch(name)[1])
		case slices.ContainsFunc(kindLabels, func(k store.IssueKind) bool { return strings.EqualFold(string(k), name) }) && f.Kind == "":
			f.Kind = store.IssueKind(strings.ToLower(name))
		default:
			feature = feature || strings.EqualFold(name, string(store.IssueKindFeature)) || strings.EqualFold(name, "enhancement")
			f.Rest = append(f.Rest, name)
		}
	}
	if f.Kind == "" && feature {
		f.Kind = store.IssueKindFeature
	}
	return f
}

// Labels writes f back as labels: the other labels, then the kind's (none for a
// feature), the priority's and the ready label.
func (f LabelFields) Labels(ready string) []string {
	out := slices.Clone(f.Rest)
	has := func(name string) bool {
		return slices.ContainsFunc(out, func(l string) bool { return strings.EqualFold(l, name) })
	}
	if f.Kind != "" && f.Kind != store.IssueKindFeature && !has(string(f.Kind)) {
		out = append(out, string(f.Kind))
	}
	if f.Priority != "" && !has(f.Priority) {
		out = append(out, f.Priority)
	}
	if f.Ready && ready != "" && !has(ready) {
		out = append(out, ready)
	}
	if out == nil {
		out = []string{}
	}
	return out
}
