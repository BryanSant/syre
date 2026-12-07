package chat

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/BryanSant/syre/internal/executil"
)

// The mock engine's file directives: a prompt line "mock_write <path> <content>" writes
// the file (creating its folders), "mock_delete <path>" deletes it, "mock_rename <from>
// <to>" renames one, and "mock_commit <message>" commits everything so far, in the chat's
// first worktree (else its cwd). Tests of turn snapshots script a turn's changes with
// them.

const (
	mockWrite  = "mock_write "
	mockDelete = "mock_delete "
	mockRename = "mock_rename "
	mockCommit = "mock_commit "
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

// directives are line's file directives, each from its token to the next directive's:
// an issue's prompt puts its title and body on one line.
func directives(line string) []string {
	var at []int
	for _, d := range []string{mockWrite, mockDelete, mockRename, mockCommit} {
		for i := 0; ; {
			j := strings.Index(line[i:], d)
			if j < 0 {
				break
			}
			at = append(at, i+j)
			i += j + len(d)
		}
	}
	slices.Sort(at)
	out := make([]string, 0, len(at))
	for k, i := range at {
		end := len(line)
		if k+1 < len(at) {
			end = at[k+1]
		}
		out = append(out, strings.TrimSpace(line[i:end]))
	}
	return out
}

// resolveConflicts resolves the merge in progress in the chat's first worktree by keeping
// both sides of each conflict (ours, then theirs), and commits it.
func (s *mockSession) resolveConflicts(ctx context.Context) error {
	dir := s.opts.Cwd
	if len(s.opts.EngineWorktrees) > 0 && s.opts.EngineWorktrees[0].WorktreePath != "" {
		dir = s.opts.EngineWorktrees[0].WorktreePath
	}
	git := func(args ...string) (string, error) {
		out, err := executil.CommandContext(ctx, "git", append([]string{"-C", dir, "-c", "user.name=Mock", "-c", "user.email=mock@example.com"}, args...)...).CombinedOutput()
		if err != nil {
			return "", errors.New("git " + args[0] + ": " + strings.TrimSpace(string(out)))
		}
		return string(out), nil
	}
	out, err := git("diff", "--name-only", "--diff-filter=U")
	if err != nil {
		return err
	}
	for _, f := range strings.Fields(out) {
		p := filepath.Join(dir, filepath.FromSlash(f))
		raw, err := os.ReadFile(p)
		if err != nil {
			return err
		}
		var kept []string
		for line := range strings.SplitSeq(string(raw), "\n") {
			if strings.HasPrefix(line, "<<<<<<<") || strings.HasPrefix(line, "=======") || strings.HasPrefix(line, ">>>>>>>") {
				continue
			}
			kept = append(kept, line)
		}
		if err := os.WriteFile(p, []byte(strings.Join(kept, "\n")), 0o644); err != nil {
			return err
		}
	}
	if _, err := git("add", "-A"); err != nil {
		return err
	}
	_, err = git("commit", "-q", "--no-edit")
	return err
}

// allDirectives are text's file directives, in order.
func allDirectives(text string) []string {
	var out []string
	for line := range strings.SplitSeq(text, "\n") {
		out = append(out, directives(line)...)
	}
	return out
}

func hasFileDirectives(text string) bool {
	for line := range strings.SplitSeq(ownText(text), "\n") {
		if len(directives(line)) > 0 {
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
	for _, line := range allDirectives(text) {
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
		case strings.HasPrefix(line, mockCommit):
			msg := strings.TrimSpace(strings.TrimPrefix(line, mockCommit))
			for _, args := range [][]string{{"add", "-A"}, {"-c", "user.name=Mock", "-c", "user.email=mock@example.com", "commit", "-q", "-m", msg}} {
				if out, err := executil.Command("git", append([]string{"-C", dir}, args...)...).CombinedOutput(); err != nil {
					return errors.New("git " + args[0] + ": " + strings.TrimSpace(string(out)))
				}
			}
		}
	}
	return nil
}
