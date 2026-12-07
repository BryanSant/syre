package provenance

import (
	"cmp"
	"context"
	"fmt"
	"slices"
	"unicode/utf8"

	"github.com/BryanSant/syre/internal/gitutil"
	"github.com/BryanSant/syre/internal/snapshot"
)

// Attribution: which turn wrote each line a merge delivered.
//
// The work's turn snapshots of the repo (every chat that did the work, in the order the
// turns ran) are chained into commits of their trees, in the shadow repo: the work's base,
// then each turn's start (a change between turns is no turn's) and end (the turn's), then
// the delivered commit itself (what the merge changed on its own). git blame of the chain's
// tip tells, for each line the merge added, the chain commit that last changed it, hence
// the turn. The chain's commits are referenced by nothing; the shadow repo's gc drops them.

// turnRow is one stored turn snapshot of the merge's repo, with its chat.
type turnRow struct {
	snapshot.RepoView
	chat ChatInfo
}

// owner is who wrote a line: a turn (seq > 0) or no turn's.
type owner struct {
	chat   ChatInfo
	seq    int
	turnID string
}

// chainLink is one tree of the chain and who changed the lines it changed.
type chainLink struct {
	commit string
	by     owner
	label  string
}

// chain makes the chain of rows ending at to and returns its tip and who each of its
// commits stands for ("" tip: nothing to chain).
func (s *Service) chain(ctx context.Context, dir string, rows []turnRow, to string) (string, map[string]owner, error) {
	var links []chainLink
	if len(rows) > 0 {
		links = append(links, chainLink{commit: cmp.Or(rows[0].Base, rows[0].Before), label: "base"})
	}
	for _, r := range rows {
		turn := owner{chat: r.chat, seq: r.Seq, turnID: r.TurnID}
		links = append(links,
			chainLink{commit: r.Before, label: fmt.Sprintf("%s #%d start", r.chat.SID, r.Seq)},
			chainLink{commit: r.After, by: turn, label: fmt.Sprintf("%s #%d", r.chat.SID, r.Seq)})
	}
	links = append(links, chainLink{commit: to, label: "delivered"})
	if len(links) > s.cfg.MaxChain {
		// Keep the base, the latest turns and the delivered commit.
		links = append(links[:1], links[len(links)-s.cfg.MaxChain+1:]...)
	}
	var want []string
	for _, l := range links {
		if l.commit != "" {
			want = append(want, l.commit)
		}
	}
	have, err := gitutil.HaveObjects(ctx, dir, want)
	if err != nil {
		return "", nil, err
	}
	owners := map[string]owner{}
	tip, prev := "", ""
	for _, l := range links {
		if l.commit == "" || l.commit == prev || !slices.Contains(have, l.commit) {
			continue
		}
		c, err := gitutil.CommitOfTree(ctx, dir, l.commit, tip, "syre provenance: "+l.label)
		if err != nil {
			return "", nil, err
		}
		owners[c], tip, prev = l.by, c, l.commit
	}
	return tip, owners, nil
}

// attribute computes the hunks of from..to in the shadow repo dir: each run of added
// lines one turn (or no turn) wrote, with its fingerprints.
func (s *Service) attribute(ctx context.Context, m Merge, dir, from, to string, rows []turnRow) ([]Hunk, error) {
	patch, _, err := gitutil.ZeroContextPatch(ctx, dir, from, to, s.cfg.MaxPatchBytes)
	if err != nil {
		return nil, err
	}
	files := ParsePatch(patch)
	tip, owners, err := s.chain(ctx, dir, rows, to)
	if err != nil {
		return nil, err
	}
	prompts := s.prompts(ctx, rows)
	var out []Hunk
	for n, f := range files {
		if n >= s.cfg.MaxFiles {
			s.logger.Info("a merge changed more files than provenance records", "merge", m.ID, "files", len(files))
			break
		}
		var ranges [][2]int
		for _, h := range f.Hunks {
			if h.NewCount > 0 {
				ranges = append(ranges, [2]int{h.NewStart, h.NewStart + h.NewCount - 1})
			}
		}
		if f.Binary || len(ranges) == 0 || !gitutil.ValidSnapshotPath(f.Path) {
			continue
		}
		file, err := gitutil.ReadFileAtCommit(ctx, dir, to, f.Path, s.cfg.MaxFileBytes)
		if err != nil {
			return nil, err
		}
		if !file.Exists || file.Binary || file.Truncated || !utf8.Valid(file.Data) {
			continue
		}
		lines := splitLines(string(file.Data))
		byLine := map[int]owner{}
		if tip != "" {
			blamed, err := gitutil.Blame(ctx, dir, tip, f.Path, clampRanges(ranges, len(lines)))
			if err != nil {
				s.logger.Debug("blame a delivered file through the turns failed", "merge", m.ID, "path", f.Path, "err", err)
			}
			for _, b := range blamed {
				byLine[b.Line] = owners[b.Commit]
			}
		}
		for _, r := range clampRanges(ranges, len(lines)) {
			out = append(out, runs(m, f.Path, lines, r, byLine, prompts)...)
		}
	}
	return out, nil
}

// clampRanges keeps ranges within a file of n lines.
func clampRanges(ranges [][2]int, n int) [][2]int {
	var out [][2]int
	for _, r := range ranges {
		if r[0] > n {
			continue
		}
		out = append(out, [2]int{r[0], min(r[1], n)})
	}
	return out
}

// runs splits lines r[0]..r[1] of a file into hunks, one per run of lines with one owner.
func runs(m Merge, path string, lines []string, r [2]int, byLine map[int]owner, prompts map[string]string) []Hunk {
	var out []Hunk
	start := r[0]
	for ln := r[0]; ln <= r[1]; ln++ {
		if ln < r[1] && byLine[ln+1] == byLine[start] {
			continue
		}
		by := byLine[start]
		body := lines[start-1 : ln]
		h := Hunk{MergeID: m.ID, RepoID: m.RepoID, Path: path, Start: start, Count: ln - start + 1, Hash: HunkHash(body),
			Lines: Fingerprints(body), Before: Fingerprints(lines[max(0, start-1-windowSpan) : start-1]),
			After: Fingerprints(lines[ln:min(len(lines), ln+windowSpan)]), MergedAt: m.MergedAt}
		if by.seq > 0 {
			h.ChatID, h.ChatSID, h.Seq, h.TurnID, h.Agent, h.Model = by.chat.ID, by.chat.SID, by.seq, by.turnID, by.chat.Agent, by.chat.Model
			h.Prompt = prompts[by.chat.ID+"/"+by.turnID]
		}
		out = append(out, h)
		start = ln + 1
	}
	return out
}

// prompts are the turns' prompts (capped), by chat id and turn id.
func (s *Service) prompts(ctx context.Context, rows []turnRow) map[string]string {
	out := map[string]string{}
	seen := map[string]bool{}
	for _, r := range rows {
		if seen[r.chat.ID] {
			continue
		}
		seen[r.chat.ID] = true
		ps, err := s.chats.Prompts(ctx, r.chat.ID)
		if err != nil {
			s.logger.Debug("read a chat's prompts failed", "chat_id", r.chat.ID, "err", err)
			continue
		}
		for turn, p := range ps {
			out[r.chat.ID+"/"+turn] = Snip(p, s.cfg.PromptRunes)
		}
	}
	return out
}

// Snip is text on one line, at most n runes (an ellipsis marks a cut).
func Snip(text string, n int) string {
	var b []rune
	space := false
	for _, r := range text {
		if r == '\n' || r == '\r' || r == '\t' || r == ' ' {
			space = len(b) > 0
			continue
		}
		if space {
			b = append(b, ' ')
			space = false
		}
		b = append(b, r)
		if len(b) > n {
			return string(b[:max(n-1, 0)]) + "…"
		}
	}
	return string(b)
}
