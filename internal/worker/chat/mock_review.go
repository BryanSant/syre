package chat

import (
	"encoding/json/v2"
	"strings"
)

// The mock engine as a reviewer (docs/design/review.md): a cross-reviewer's or a guide
// writer's prompt lists each repo of the change ("Repo api (what changed since the last
// verdict, ...): ...") and its files ("  modified notes.md +1 -1"); the mock answers with
// a Change Guide that walks those files, one section per repo, titled by the range (the
// whole change, or what changed since the last verdict), so tests can tell which part of
// the change a round explained.

var mockFileStatuses = []string{"added", "modified", "deleted", "renamed", "copied", "type_changed"}

// mockGuide is a fenced json Change Guide of the change a review prompt lists.
func mockGuide(prompt string) string {
	type ref struct {
		Repo  string `json:"repo"`
		Path  string `json:"path"`
		Start int    `json:"start"`
		End   int    `json:"end"`
	}
	type section struct {
		Title     string `json:"title"`
		Rationale string `json:"rationale"`
		Refs      []ref  `json:"refs"`
	}
	var sections []section
	for line := range strings.SplitSeq(prompt, "\n") {
		if rest, ok := strings.CutPrefix(line, "Repo "); ok {
			repo, label, _ := strings.Cut(rest, " (")
			title := "The change in " + repo
			if strings.HasPrefix(label, "what changed since the last verdict") {
				title = "What changed in " + repo + " since the last verdict"
			}
			sections = append(sections, section{Title: title, Rationale: "Read these files in this order.", Refs: []ref{}})
			continue
		}
		fields := strings.Fields(line)
		if len(sections) == 0 || !strings.HasPrefix(line, "  ") || len(fields) < 4 {
			continue
		}
		for _, st := range mockFileStatuses {
			if fields[0] == st {
				cur := &sections[len(sections)-1]
				repo := strings.TrimPrefix(strings.TrimPrefix(cur.Title, "The change in "), "What changed in ")
				repo, _, _ = strings.Cut(repo, " since")
				cur.Refs = append(cur.Refs, ref{Repo: repo, Path: fields[1], Start: 1, End: 1})
			}
		}
	}
	b, err := json.Marshal(map[string]any{"summary": "A walk through the change.", "sections": sections})
	if err != nil {
		return ""
	}
	return "```json\n" + string(b) + "\n```"
}
