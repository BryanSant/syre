package chat

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
)

// The mock engine's file directives: a prompt line "mock_write <path> <content>" writes
// the file (creating its folders), "mock_delete <path>" deletes it, and "mock_rename
// <from> <to>" renames one, in the chat's first worktree (else its cwd). Tests of turn
// snapshots script a turn's changes with them.

const (
	mockWrite  = "mock_write "
	mockDelete = "mock_delete "
	mockRename = "mock_rename "
)

// ownText drops a fork's replayed history (its earlier prompts' directives are not this
// turn's).
func ownText(text string) string {
	if start := strings.Index(text, "<syre-session-history"); start >= 0 {
		if end := strings.Index(text, "</syre-session-history>"); end > start {
			return text[:start] + text[end+len("</syre-session-history>"):]
		}
	}
	return text
}

// directive is line from its first file directive on ("" when it has none): an issue's
// prompt puts its body after its title on one line.
func directive(line string) string {
	at := -1
	for _, d := range []string{mockWrite, mockDelete, mockRename} {
		if i := strings.Index(line, d); i >= 0 && (at < 0 || i < at) {
			at = i
		}
	}
	if at < 0 {
		return ""
	}
	return strings.TrimSpace(line[at:])
}

func hasFileDirectives(text string) bool {
	for line := range strings.SplitSeq(ownText(text), "\n") {
		if directive(line) != "" {
			return true
		}
	}
	return false
}

// applyFileDirectives carries out text's file directives.
func (s *mockSession) applyFileDirectives(text string) error {
	text = ownText(text)
	dir := s.opts.Cwd
	if len(s.opts.EngineWorktrees) > 0 && s.opts.EngineWorktrees[0].WorktreePath != "" {
		dir = s.opts.EngineWorktrees[0].WorktreePath
	}
	if dir == "" {
		return errors.New("no folder to edit")
	}
	in := func(rel string) (string, error) {
		p := filepath.Join(dir, filepath.FromSlash(rel))
		if r, err := filepath.Rel(dir, p); err != nil || r == ".." || strings.HasPrefix(r, ".."+string(filepath.Separator)) {
			return "", errors.New(rel + " is outside the folder")
		}
		return p, nil
	}
	for line := range strings.SplitSeq(text, "\n") {
		line = directive(line)
		switch {
		case strings.HasPrefix(line, mockWrite):
			rel, content, _ := strings.Cut(strings.TrimPrefix(line, mockWrite), " ")
			p, err := in(rel)
			if err != nil {
				return err
			}
			if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
				return err
			}
			if err := os.WriteFile(p, []byte(content+"\n"), 0o644); err != nil {
				return err
			}
		case strings.HasPrefix(line, mockDelete):
			p, err := in(strings.TrimSpace(strings.TrimPrefix(line, mockDelete)))
			if err != nil {
				return err
			}
			if err := os.Remove(p); err != nil {
				return err
			}
		case strings.HasPrefix(line, mockRename):
			from, to, _ := strings.Cut(strings.TrimPrefix(line, mockRename), " ")
			pf, err := in(from)
			if err != nil {
				return err
			}
			pt, err := in(strings.TrimSpace(to))
			if err != nil {
				return err
			}
			if err := os.Rename(pf, pt); err != nil {
				return err
			}
		}
	}
	return nil
}
