package provenance

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"strings"
	"unicode/utf8"

	"github.com/BryanSant/syre/internal/gitutil"
	"github.com/BryanSant/syre/internal/snapshot"
)

// Lookups: who wrote a line (BlameLine) and every line of a file (BlameFile).

// LineQuery asks who wrote a line of a file of a repo.
type LineQuery struct {
	// Repo is the repo's id or sid.
	Repo string
	Path string
	// Line is 1-based.
	Line int
	// Commit is the commit (or snapshot) the line is read at: one the hub's shadow repo
	// has. "": Chat's latest stored turn of the repo when Chat is given, else the repo's
	// newest recorded merge.
	Commit string
	Chat   string
	// Text, Before and After are the line and up to three lines around it as the asker
	// sees them: for a commit the hub lacks (a squash or rebase outside Syre). Ignored
	// when the hub has the commit (it reads the file).
	Text   string
	Before []string
	After  []string
}

// MatchView is how much of a fingerprint match's window agreed.
type MatchView struct {
	// Context lines of the Of non-trivial lines around the line matched the hunk's.
	Context int `json:"context"`
	Of      int `json:"of"`
}

// LineBlame is who wrote a line, and how sure the hub is.
type LineBlame struct {
	RepoID string `json:"repo_id"`
	Repo   string `json:"repo"`
	Path   string `json:"path"`
	Line   int    `json:"line"`
	// Commit is the commit the line was read at ("": the hub lacks it; Text was given).
	Commit string `json:"commit,omitempty"`
	Text   string `json:"text,omitempty"`
	// Origin is the commit git blame names for the line, at OriginLine of OriginPath.
	Origin     string     `json:"origin,omitempty"`
	OriginLine int        `json:"origin_line,omitempty"`
	OriginPath string     `json:"origin_path,omitempty"`
	Confidence Confidence `json:"confidence"`
	Match      *MatchView `json:"match,omitempty"`
	// Note says why the answer is not more certain.
	Note  string `json:"note,omitempty"`
	Merge *Merge `json:"merge,omitempty"`
	Hunk  *Hunk  `json:"hunk,omitempty"`
	// Comments are the merge's review comments on the line, its hunk or its file, most
	// closely tied first.
	Comments []ReviewComment `json:"comments,omitempty"`
}

// lookup is a repo resolved for a lookup, with its shadow repo.
type lookup struct {
	repo Repo
	dir  string
}

func (s *Service) open(ctx context.Context, ref string) (lookup, error) {
	r, err := s.repos.Repo(ctx, strings.TrimSpace(ref))
	if err != nil {
		return lookup{}, err
	}
	if s.shadows == nil {
		return lookup{}, fmt.Errorf("%w: this hub keeps no shadow repos", ErrConflict)
	}
	dir, err := s.shadows.Shadow(ctx, r.ID)
	if err != nil {
		return lookup{}, err
	}
	return lookup{repo: r, dir: dir}, nil
}

// defaultCommit is the commit a lookup without one reads: the chat's latest stored turn
// of the repo, else the repo's newest recorded merge ("": none).
func (s *Service) defaultCommit(ctx context.Context, repoID, chat string) (string, error) {
	if chat != "" && s.snapshots != nil {
		v, err := s.snapshots.List(ctx, chat)
		if err != nil && !errors.Is(err, snapshot.ErrNotFound) {
			return "", err
		}
		for i := len(v.Turns) - 1; i >= 0; i-- {
			for _, r := range v.Turns[i].Repos {
				if r.RepoID == repoID && r.State == snapshot.StateStored {
					return cmp.Or(r.After, r.Before), nil
				}
			}
		}
	}
	m, err := s.store.Latest(ctx, repoID)
	if errors.Is(err, ErrNotFound) {
		return "", nil
	}
	return m.Commit, err
}

// BlameLine says who wrote a line: the merge and turn, how sure that is, and the work's
// review comments on it.
func (s *Service) BlameLine(ctx context.Context, q LineQuery) (LineBlame, error) {
	out, err := s.blameLine(ctx, q)
	if err != nil {
		return out, err
	}
	return out, s.attachComments(ctx, &out)
}

func (s *Service) blameLine(ctx context.Context, q LineQuery) (LineBlame, error) {
	if !gitutil.ValidSnapshotPath(q.Path) || q.Line < 1 {
		return LineBlame{}, fmt.Errorf("%w: a file's path and a line from 1", ErrInvalid)
	}
	if q.Commit != "" && !gitutil.ValidObjectName(q.Commit) {
		return LineBlame{}, fmt.Errorf("%w: commit %q is not a full object name", ErrInvalid, q.Commit)
	}
	lk, err := s.open(ctx, q.Repo)
	if err != nil {
		return LineBlame{}, err
	}
	out := LineBlame{RepoID: lk.repo.ID, Repo: lk.repo.Name, Path: q.Path, Line: q.Line, Confidence: ConfidenceNone}
	commit := q.Commit
	if commit == "" {
		if commit, err = s.defaultCommit(ctx, lk.repo.ID, q.Chat); err != nil {
			return LineBlame{}, err
		}
	}
	w := Window{Line: q.Text, Before: q.Before, After: q.After}
	if commit != "" {
		have, err := gitutil.HaveObjects(ctx, lk.dir, []string{commit})
		if err != nil {
			return LineBlame{}, err
		}
		if len(have) == 1 {
			out.Commit = commit
			done, err := s.blameAt(ctx, lk, q, &out, &w)
			if err != nil || done {
				return out, err
			}
		} else {
			out.Note = "the hub does not have commit " + commit
		}
	}
	if w.Line == "" {
		out.Note = cmp.Or(out.Note, "no recorded merge of the repo") + "; give the line's text to match it"
		return out, nil
	}
	out.Text = w.Line
	hunks, err := s.store.PathHunks(ctx, lk.repo.ID, cmp.Or(out.OriginPath, q.Path), s.cfg.MaxCandidates)
	if err != nil {
		return LineBlame{}, err
	}
	if mt, ok := MatchWindow(w, hunks); ok {
		return s.matched(ctx, out, ConfidenceFingerprint, mt)
	}
	out.Note = cmp.Or(out.Note, "no recorded hunk holds the line")
	return out, nil
}

// blameAt blames the line at out.Commit: exact when the commit git blame names is a
// recorded merge, trailer when its trailers name recorded work. It fills w with the line
// and its window for a fingerprint match; done when the answer is final.
func (s *Service) blameAt(ctx context.Context, lk lookup, q LineQuery, out *LineBlame, w *Window) (bool, error) {
	file, err := gitutil.ReadFileAtCommit(ctx, lk.dir, out.Commit, q.Path, s.cfg.MaxFileBytes)
	if err != nil {
		return false, err
	}
	if !file.Exists {
		return false, fmt.Errorf("%w: %s has no %s", ErrNotFound, short(out.Commit), q.Path)
	}
	if file.Binary || file.Truncated || !utf8.Valid(file.Data) {
		return false, fmt.Errorf("%w: %s is binary or too large to blame", ErrInvalid, q.Path)
	}
	lines := splitLines(string(file.Data))
	if q.Line > len(lines) {
		return false, fmt.Errorf("%w: %s has %d lines", ErrInvalid, q.Path, len(lines))
	}
	*w = WindowAt(lines, q.Line-1)
	out.Text = w.Line
	blamed, err := gitutil.Blame(ctx, lk.dir, out.Commit, q.Path, [][2]int{{q.Line, q.Line}})
	if err != nil {
		return false, err
	}
	if len(blamed) != 1 {
		return false, nil
	}
	b := blamed[0]
	out.Origin, out.OriginLine, out.OriginPath = b.Commit, b.OrigLine, b.OrigPath
	o, err := s.origin(ctx, lk, b.Commit)
	if err != nil {
		return false, err
	}
	switch o.confidence {
	case ConfidenceExact:
		m := o.merges[0]
		hunks, err := s.store.Hunks(ctx, m.ID, cmp.Or(b.OrigPath, q.Path))
		if err != nil {
			return false, err
		}
		for _, h := range hunks {
			if m.Source == SourceCommit && h.Covers(b.OrigLine) {
				*out = withMerge(*out, ConfidenceExact, m, &h)
				return true, nil
			}
		}
		if mt, ok := MatchWindow(*w, hunks); ok {
			// The merge's hunks are a snapshot's lines (or moved): its text says which.
			*out = withMerge(*out, ConfidenceExact, m, &mt.Hunk)
			return true, nil
		}
		*out = withMerge(*out, ConfidenceExact, m, nil)
		out.Note = noHunkNote(m)
		return true, nil
	case ConfidenceTrailer:
		for _, m := range o.merges {
			hunks, err := s.store.Hunks(ctx, m.ID, q.Path)
			if err != nil {
				return false, err
			}
			if mt, ok := MatchWindow(*w, hunks); ok {
				*out = withMerge(*out, ConfidenceTrailer, m, &mt.Hunk)
				out.Match = &MatchView{Context: mt.Context, Of: mt.Of}
				return true, nil
			}
		}
		*out = withMerge(*out, ConfidenceTrailer, o.merges[0], nil)
		out.Note = "the commit's trailers name this work; no recorded hunk of it holds the line"
		return true, nil
	case ConfidenceFingerprint, ConfidenceNone:
	}
	return false, nil
}

func noHunkNote(m Merge) string {
	switch m.State {
	case MergePending:
		return "the merge is still being recorded"
	case MergeFailed:
		return "the merge could not be recorded: " + m.Error
	case MergeRecorded:
	}
	return "the line is not one the merge added"
}

// matched completes out with a fingerprint match's merge and hunk.
func (s *Service) matched(ctx context.Context, out LineBlame, c Confidence, mt Match) (LineBlame, error) {
	m, err := s.store.Merge(ctx, mt.Hunk.MergeID)
	if err != nil {
		return LineBlame{}, err
	}
	out = withMerge(out, c, m, &mt.Hunk)
	out.Match = &MatchView{Context: mt.Context, Of: mt.Of}
	return out, nil
}

func withMerge(out LineBlame, c Confidence, m Merge, h *Hunk) LineBlame {
	out.Confidence, out.Merge, out.Hunk = c, &m, nil
	if h != nil {
		hc := *h
		out.Hunk = &hc
	}
	return out
}

// originInfo is what the hub knows of a commit git blame named.
type originInfo struct {
	confidence Confidence
	// merges: the recorded merge of the commit (exact), or the merges its trailers name,
	// newest first (trailer).
	merges []Merge
}

// origin looks a blamed commit up: a recorded merge, else its trailers.
func (s *Service) origin(ctx context.Context, lk lookup, commit string) (originInfo, error) {
	m, err := s.store.ByCommit(ctx, lk.repo.ID, commit)
	switch {
	case err == nil:
		return originInfo{confidence: ConfidenceExact, merges: []Merge{m}}, nil
	case !errors.Is(err, ErrNotFound):
		return originInfo{}, err
	}
	trailers, err := gitutil.CommitTrailers(ctx, lk.dir, commit)
	if err != nil {
		return originInfo{}, err
	}
	var issueSID, chatSID string
	for _, t := range trailers {
		switch {
		case strings.EqualFold(t.Key, TrailerIssue):
			issueSID = t.Value
		case strings.EqualFold(t.Key, TrailerChat):
			chatSID = t.Value
		}
	}
	if issueSID == "" && chatSID == "" {
		return originInfo{confidence: ConfidenceNone}, nil
	}
	merges, err := s.store.ByWork(ctx, lk.repo.ID, issueSID, chatSID, 20)
	if err != nil || len(merges) == 0 {
		return originInfo{confidence: ConfidenceNone}, err
	}
	return originInfo{confidence: ConfidenceTrailer, merges: merges}, nil
}

func short(sha string) string { return sha[:min(len(sha), 12)] }

// --- a whole file ------------------------------------------------------------------------

// Range is a run of lines of a file one turn of one merge wrote, as a gutter shows it.
type Range struct {
	Start      int        `json:"start"`
	End        int        `json:"end"`
	Confidence Confidence `json:"confidence"`
	// Merge is the merge's id (FileBlame.Merges has it).
	Merge   string `json:"merge"`
	ChatID  string `json:"chat_id,omitempty"`
	ChatSID string `json:"chat_sid,omitempty"`
	Seq     int    `json:"seq,omitempty"`
	TurnID  string `json:"turn_id,omitempty"`
	// Origin is the commit git blame names (exact and trailer).
	Origin string `json:"origin,omitempty"`
}

// FileBlame is a file's lines by who wrote them: contiguous ranges, and the merges they
// name. Lines nothing recorded explains are in no range.
type FileBlame struct {
	RepoID string           `json:"repo_id"`
	Repo   string           `json:"repo"`
	Path   string           `json:"path"`
	Commit string           `json:"commit"`
	Lines  int              `json:"lines"`
	Ranges []Range          `json:"ranges"`
	Merges map[string]Merge `json:"merges"`
}

// lineOwner is who a line of a blamed file is attributed to.
type lineOwner struct {
	confidence Confidence
	merge      string
	chatID     string
	chatSID    string
	seq        int
	turnID     string
	origin     string
}

// BlameFile attributes every line of a file at commit ("": the repo's newest recorded
// merge), in one pass: git blame of the file, each blamed commit looked up once (a
// recorded merge, its trailers), the rest matched by fingerprint.
func (s *Service) BlameFile(ctx context.Context, repo, path, commit string) (FileBlame, error) {
	if !gitutil.ValidSnapshotPath(path) {
		return FileBlame{}, fmt.Errorf("%w: path %q", ErrInvalid, path)
	}
	if commit != "" && !gitutil.ValidObjectName(commit) {
		return FileBlame{}, fmt.Errorf("%w: commit %q is not a full object name", ErrInvalid, commit)
	}
	lk, err := s.open(ctx, repo)
	if err != nil {
		return FileBlame{}, err
	}
	if commit == "" {
		if commit, err = s.defaultCommit(ctx, lk.repo.ID, ""); err != nil {
			return FileBlame{}, err
		}
		if commit == "" {
			return FileBlame{}, fmt.Errorf("%w: no recorded merge of %s; name a commit", ErrNotFound, lk.repo.Name)
		}
	}
	have, err := gitutil.HaveObjects(ctx, lk.dir, []string{commit})
	if err != nil {
		return FileBlame{}, err
	}
	if len(have) == 0 {
		return FileBlame{}, fmt.Errorf("%w: the hub does not have commit %s", ErrNotFound, commit)
	}
	file, err := gitutil.ReadFileAtCommit(ctx, lk.dir, commit, path, s.cfg.MaxFileBytes)
	if err != nil {
		return FileBlame{}, err
	}
	if !file.Exists {
		return FileBlame{}, fmt.Errorf("%w: %s has no %s", ErrNotFound, short(commit), path)
	}
	if file.Binary || file.Truncated || !utf8.Valid(file.Data) {
		return FileBlame{}, fmt.Errorf("%w: %s is binary or too large to blame", ErrInvalid, path)
	}
	lines := splitLines(string(file.Data))
	out := FileBlame{RepoID: lk.repo.ID, Repo: lk.repo.Name, Path: path, Commit: commit, Lines: len(lines), Ranges: []Range{}, Merges: map[string]Merge{}}
	if len(lines) == 0 {
		return out, nil
	}
	blamed, err := gitutil.Blame(ctx, lk.dir, commit, path, nil)
	if err != nil {
		return FileBlame{}, err
	}
	fb := fileBlamer{s: s, lk: lk, out: &out, origins: map[string]originInfo{}, hunks: map[string][]Hunk{}}
	owners := make([]lineOwner, len(lines))
	for _, b := range blamed {
		if b.Line < 1 || b.Line > len(lines) {
			continue
		}
		if owners[b.Line-1], err = fb.line(ctx, lines, b); err != nil {
			return FileBlame{}, err
		}
	}
	fillTrivial(lines, owners)
	for i := 0; i < len(owners); {
		j := i
		for j+1 < len(owners) && owners[j+1] == owners[i] {
			j++
		}
		if o := owners[i]; o.confidence != "" && o.confidence != ConfidenceNone {
			out.Ranges = append(out.Ranges, Range{Start: i + 1, End: j + 1, Confidence: o.confidence, Merge: o.merge, ChatID: o.chatID,
				ChatSID: o.chatSID, Seq: o.seq, TurnID: o.turnID, Origin: o.origin})
		}
		i = j + 1
	}
	return out, nil
}

// fileBlamer looks a file's blamed lines up, each commit and each merge's hunks once.
type fileBlamer struct {
	s       *Service
	lk      lookup
	out     *FileBlame
	origins map[string]originInfo
	hunks   map[string][]Hunk // by merge id ("" the file's every recorded hunk)
	all     bool
}

func (fb *fileBlamer) mergeHunks(ctx context.Context, mergeID, path string) ([]Hunk, error) {
	key := mergeID + "\x00" + path
	if h, ok := fb.hunks[key]; ok {
		return h, nil
	}
	h, err := fb.s.store.Hunks(ctx, mergeID, path)
	fb.hunks[key] = h
	return h, err
}

func (fb *fileBlamer) pathHunks(ctx context.Context) ([]Hunk, error) {
	if fb.all {
		return fb.hunks[""], nil
	}
	h, err := fb.s.store.PathHunks(ctx, fb.lk.repo.ID, fb.out.Path, fb.s.cfg.MaxCandidates)
	fb.hunks[""], fb.all = h, err == nil
	return h, err
}

func (fb *fileBlamer) keep(m Merge) {
	if _, ok := fb.out.Merges[m.ID]; !ok {
		fb.out.Merges[m.ID] = m
	}
}

func ownerOf(c Confidence, h Hunk, origin string) lineOwner {
	return lineOwner{confidence: c, merge: h.MergeID, chatID: h.ChatID, chatSID: h.ChatSID, seq: h.Seq, turnID: h.TurnID, origin: origin}
}

// line attributes one blamed line.
func (fb *fileBlamer) line(ctx context.Context, lines []string, b gitutil.BlamedLine) (lineOwner, error) {
	o, ok := fb.origins[b.Commit]
	if !ok {
		var err error
		if o, err = fb.s.origin(ctx, fb.lk, b.Commit); err != nil {
			return lineOwner{}, err
		}
		fb.origins[b.Commit] = o
	}
	w := WindowAt(lines, b.Line-1)
	switch o.confidence {
	case ConfidenceExact:
		m := o.merges[0]
		hunks, err := fb.mergeHunks(ctx, m.ID, cmp.Or(b.OrigPath, fb.out.Path))
		if err != nil {
			return lineOwner{}, err
		}
		fb.keep(m)
		for _, h := range hunks {
			if m.Source == SourceCommit && h.Covers(b.OrigLine) {
				return ownerOf(ConfidenceExact, h, b.Commit), nil
			}
		}
		if mt, ok := MatchWindow(w, hunks); ok {
			return ownerOf(ConfidenceExact, mt.Hunk, b.Commit), nil
		}
		return lineOwner{confidence: ConfidenceExact, merge: m.ID, chatID: m.ChatID, chatSID: m.ChatSID, origin: b.Commit}, nil
	case ConfidenceTrailer:
		for _, m := range o.merges {
			hunks, err := fb.mergeHunks(ctx, m.ID, fb.out.Path)
			if err != nil {
				return lineOwner{}, err
			}
			if mt, ok := MatchWindow(w, hunks); ok {
				fb.keep(m)
				return ownerOf(ConfidenceTrailer, mt.Hunk, b.Commit), nil
			}
		}
		m := o.merges[0]
		fb.keep(m)
		return lineOwner{confidence: ConfidenceTrailer, merge: m.ID, chatID: m.ChatID, chatSID: m.ChatSID, origin: b.Commit}, nil
	case ConfidenceFingerprint, ConfidenceNone:
	}
	hunks, err := fb.pathHunks(ctx)
	if err != nil {
		return lineOwner{}, err
	}
	mt, ok := MatchWindow(w, hunks)
	if !ok {
		return lineOwner{confidence: ConfidenceNone}, nil
	}
	m, err := fb.s.store.Merge(ctx, mt.Hunk.MergeID)
	if err != nil {
		return lineOwner{}, err
	}
	fb.keep(m)
	return ownerOf(ConfidenceFingerprint, mt.Hunk, ""), nil
}

// fillTrivial gives a trivial line with no owner (a brace, a blank line) the owner of the
// lines on both sides of it when they share one.
func fillTrivial(lines []string, owners []lineOwner) {
	for i := 1; i+1 < len(owners); i++ {
		if (owners[i].confidence == "" || owners[i].confidence == ConfidenceNone) && Fingerprint(lines[i]) == "" &&
			owners[i-1].confidence == ConfidenceFingerprint && owners[i-1] == owners[i+1] {
			owners[i] = owners[i-1]
		}
	}
}
