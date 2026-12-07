package review

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/BryanSant/syre/internal/gitutil"
	"github.com/BryanSant/syre/internal/snapshot"
)

// Scope is what a review's diff compares (the snapshot domain's scopes, plus the one only
// a review has).
type Scope string

const (
	// ScopeMergeBase: the checkout's base .. the latest turn's end (the whole change).
	ScopeMergeBase Scope = "merge_base"
	// ScopeLastCommit: HEAD at the latest turn's end .. that end (the uncommitted work).
	ScopeLastCommit Scope = "last_commit"
	// ScopeLastTurn: the latest turn's start .. its end.
	ScopeLastTurn Scope = "last_turn"
	// ScopeTurnRange: turn FromSeq's start .. turn ToSeq's end (0: the latest), "since
	// turn N".
	ScopeTurnRange Scope = "turn_range"
	// ScopeSinceVerdict: the last verdict's heads .. the latest turn's end (the whole
	// change when there is no verdict yet).
	ScopeSinceVerdict Scope = "since_verdict"
)

// DiffQuery names a review's diff.
type DiffQuery struct {
	Task string
	// Repo narrows it to one repo (name or id; "": every repo of the change).
	Repo    string
	Scope   Scope
	FromSeq int
	ToSeq   int
	// Reviewer is the person whose seen files the diff shows.
	Reviewer string
}

// FileEntry is one changed file with the person's seen state and its comments' counts.
type FileEntry struct {
	gitutil.FileChange
	// Seen: the person saw the file as it is (its blob then is its blob now);
	// SeenCommit is where they last saw it (a seen file whose blob changed since is
	// unseen again, and "diff since I last saw it" starts there).
	Seen       bool          `json:"seen"`
	SeenCommit string        `json:"seen_commit,omitempty"`
	Comments   CommentCounts `json:"comments"`
}

// RepoDiff is one repo's part of a review's diff.
type RepoDiff struct {
	RepoID string            `json:"repo_id"`
	Repo   string            `json:"repo"`
	Scope  Scope             `json:"scope"`
	From   string            `json:"from"`
	To     string            `json:"to"`
	Stats  gitutil.DiffStats `json:"stats"`
	Files  []FileEntry       `json:"files"`
	// SeenFiles counts the files the person has seen as they are.
	SeenFiles int `json:"seen_files"`
}

// DiffView is a review's diff, every repo of the change.
type DiffView struct {
	Subject Subject    `json:"subject"`
	Repos   []RepoDiff `json:"repos"`
}

// span is one repo's resolved range for a query.
type span struct {
	change repoChange
	scope  Scope
	req    snapshot.DiffRequest
}

// spans resolve a query against the subject's change (ErrConflict: no stored snapshots).
func (s *Service) spans(ctx context.Context, sub Subject, q DiffQuery) ([]span, error) {
	cs, _, err := s.changes(ctx, sub)
	if err != nil {
		return nil, err
	}
	if len(cs) == 0 {
		return nil, fmt.Errorf("%w: the hub has no snapshots of %s's change", ErrConflict, sub.SID)
	}
	var rounds []Round
	if q.Scope == ScopeSinceVerdict {
		if rounds, err = s.store.Rounds(ctx, sub.Kind, sub.ID); err != nil {
			return nil, err
		}
	}
	last := lastVerdict(rounds)
	var out []span
	for _, c := range cs {
		if ref := strings.TrimSpace(q.Repo); ref != "" && ref != c.Repo && ref != c.RepoID {
			continue
		}
		sp := span{change: c, scope: cmp.Or(q.Scope, ScopeMergeBase)}
		sp.req = snapshot.DiffRequest{Chat: sub.ChatID, Repo: c.RepoID, FromSeq: q.FromSeq, ToSeq: q.ToSeq}
		switch sp.scope {
		case ScopeMergeBase:
			sp.req.Scope = snapshot.ScopeMergeBase
		case ScopeLastCommit:
			sp.req.Scope = snapshot.ScopeLastCommit
		case ScopeLastTurn:
			sp.req.Scope = snapshot.ScopeLastTurn
		case ScopeTurnRange:
			sp.req.Scope = snapshot.ScopeTurnRange
		case ScopeSinceVerdict:
			from := headOf(last, c.RepoID)
			if from == "" {
				sp.scope, sp.req.Scope = ScopeMergeBase, snapshot.ScopeMergeBase
				break
			}
			sp.req.Scope, sp.req.From, sp.req.To = snapshot.ScopeCommits, from, c.End
		default:
			return nil, fmt.Errorf("%w: scope %q", ErrInvalid, q.Scope)
		}
		out = append(out, sp)
	}
	if len(out) == 0 {
		return nil, fmt.Errorf("%w: %s's change has no repo %q", ErrNotFound, sub.SID, q.Repo)
	}
	return out, nil
}

// reviewErr makes the snapshot domain's errors the review's.
func reviewErr(err error) error {
	switch {
	case err == nil:
		return nil
	case errors.Is(err, snapshot.ErrNotFound):
		return kindErr{err: err, kind: ErrNotFound}
	case errors.Is(err, snapshot.ErrInvalid):
		return kindErr{err: err, kind: ErrInvalid}
	case errors.Is(err, snapshot.ErrConflict):
		return kindErr{err: err, kind: ErrConflict}
	}
	return err
}

// kindErr keeps err's message and makes it match kind (the review's error) too.
type kindErr struct{ err, kind error }

func (e kindErr) Error() string   { return e.err.Error() }
func (e kindErr) Unwrap() []error { return []error{e.err, e.kind} }

// Diff is a review's diff of every repo (or one) of the change, read from the hub's
// shadow repos, with the person's seen files and the comments' counts per file.
func (s *Service) Diff(ctx context.Context, q DiffQuery) (DiffView, error) {
	sub, err := s.subject(ctx, SubjectRef{Task: q.Task})
	if err != nil {
		return DiffView{}, err
	}
	spans, err := s.spans(ctx, sub, q)
	if err != nil {
		return DiffView{}, err
	}
	seen, err := s.seenIndex(ctx, sub, q.Reviewer)
	if err != nil {
		return DiffView{}, err
	}
	comments, err := s.store.Comments(ctx, sub.Kind, sub.ID)
	if err != nil {
		return DiffView{}, err
	}
	out := DiffView{Subject: sub, Repos: []RepoDiff{}}
	for _, sp := range spans {
		d, err := s.snaps.Diff(ctx, sp.req)
		if err != nil {
			return DiffView{}, reviewErr(err)
		}
		rd := RepoDiff{RepoID: sp.change.RepoID, Repo: sp.change.Repo, Scope: sp.scope, From: d.From, To: d.To, Stats: d.Stats, Files: []FileEntry{}}
		for _, f := range d.Files {
			e := FileEntry{FileChange: f}
			if sn, ok := seen[seenKey{sp.change.RepoID, f.Path}]; ok {
				e.Seen, e.SeenCommit = sn.Blob == f.NewBlob, sn.Commit
			}
			for _, c := range comments {
				if c.RepoID == sp.change.RepoID && (c.Path == f.Path || (f.OldPath != "" && c.Path == f.OldPath)) {
					e.Comments.add(c.Status)
				}
			}
			if e.Seen {
				rd.SeenFiles++
			}
			rd.Files = append(rd.Files, e)
		}
		out.Repos = append(out.Repos, rd)
	}
	return out, nil
}

type seenKey struct{ repoID, path string }

func (s *Service) seenIndex(ctx context.Context, sub Subject, reviewer string) (map[seenKey]Seen, error) {
	out := map[seenKey]Seen{}
	if reviewer == "" {
		return out, nil
	}
	rows, err := s.store.SeenBy(ctx, sub.Kind, sub.ID, reviewer)
	if err != nil {
		return nil, err
	}
	for _, r := range rows {
		out[seenKey{r.RepoID, r.Path}] = r
	}
	return out, nil
}

// FileQuery names one file of a review's diff.
type FileQuery struct {
	DiffQuery
	Path    string
	OldPath string
	// SinceSeen: the file from where the person last saw it to the range's end ("diff
	// since I last saw it"; the range's own start when they never did).
	SinceSeen bool
}

// FileResult is a file on both sides of a review's range, with its comments.
type FileResult struct {
	File     snapshot.FileView `json:"file"`
	Seen     *Seen             `json:"seen,omitempty"`
	Comments []Comment         `json:"comments"`
}

// File is one file of a review's diff (each side capped), its comments and whether the
// person saw it.
func (s *Service) File(ctx context.Context, q FileQuery) (FileResult, error) {
	sub, err := s.subject(ctx, SubjectRef{Task: q.Task})
	if err != nil {
		return FileResult{}, err
	}
	spans, err := s.spans(ctx, sub, q.DiffQuery)
	if err != nil {
		return FileResult{}, err
	}
	if len(spans) > 1 {
		return FileResult{}, fmt.Errorf("%w: %s's change is in several repos; name one", ErrInvalid, sub.SID)
	}
	sp := spans[0]
	seen, err := s.seenIndex(ctx, sub, q.Reviewer)
	if err != nil {
		return FileResult{}, err
	}
	out := FileResult{Comments: []Comment{}}
	if sn, ok := seen[seenKey{sp.change.RepoID, q.Path}]; ok {
		out.Seen = &sn
		if q.SinceSeen && sn.Commit != "" {
			d, err := s.snaps.Diff(ctx, sp.req)
			if err != nil {
				return FileResult{}, reviewErr(err)
			}
			sp.req = snapshot.DiffRequest{Chat: sub.ChatID, Repo: sp.change.RepoID, Scope: snapshot.ScopeCommits, From: sn.Commit, To: d.To}
		}
	}
	if out.File, err = s.snaps.File(ctx, sp.req, q.Path, q.OldPath); err != nil {
		return FileResult{}, reviewErr(err)
	}
	comments, err := s.store.Comments(ctx, sub.Kind, sub.ID)
	if err != nil {
		return FileResult{}, err
	}
	for _, c := range comments {
		if c.RepoID == sp.change.RepoID && (c.Path == q.Path || (q.OldPath != "" && c.Path == q.OldPath)) {
			out.Comments = append(out.Comments, c)
		}
	}
	return out, nil
}

// SeenRequest marks one file seen (or not) by a person.
type SeenRequest struct {
	Task     string
	Reviewer string
	Repo     string
	Path     string
	// Blob is the file's blob as the person saw it ("" a deleted file); Commit the range's
	// end they saw it at.
	Blob   string
	Commit string
	Seen   bool
}

// SetSeen records that the person saw a file as it is (or forgets that they did).
func (s *Service) SetSeen(ctx context.Context, req SeenRequest) (Seen, error) {
	if strings.TrimSpace(req.Reviewer) == "" {
		return Seen{}, fmt.Errorf("%w: who saw it", ErrInvalid)
	}
	if !gitutil.ValidSnapshotPath(req.Path) {
		return Seen{}, fmt.Errorf("%w: path %q", ErrInvalid, req.Path)
	}
	if (req.Blob != "" && !gitutil.ValidObjectName(req.Blob)) || (req.Seen && !gitutil.ValidObjectName(req.Commit)) {
		return Seen{}, fmt.Errorf("%w: blob and commit are full object names", ErrInvalid)
	}
	sub, err := s.subject(ctx, SubjectRef{Task: req.Task})
	if err != nil {
		return Seen{}, err
	}
	cs, _, err := s.changes(ctx, sub)
	if err != nil {
		return Seen{}, err
	}
	i := slices.IndexFunc(cs, func(c repoChange) bool { return c.Repo == req.Repo || c.RepoID == req.Repo })
	if i < 0 {
		return Seen{}, fmt.Errorf("%w: %s's change has no repo %q", ErrNotFound, sub.SID, req.Repo)
	}
	sn := Seen{SubjectKind: sub.Kind, SubjectID: sub.ID, ProjectID: sub.ProjectID, Reviewer: req.Reviewer, RepoID: cs[i].RepoID, Path: req.Path, Blob: req.Blob,
		Commit: req.Commit, At: s.now().UTC()}
	if !req.Seen {
		return sn, s.store.Unsee(ctx, sub.Kind, sub.ID, req.Reviewer, sn.RepoID, req.Path)
	}
	return sn, s.store.PutSeen(ctx, []Seen{sn})
}

// MarkAllSeen records every file of a review's diff as seen by the person, as it is.
// It returns how many files it marked.
func (s *Service) MarkAllSeen(ctx context.Context, q DiffQuery) (int, error) {
	if strings.TrimSpace(q.Reviewer) == "" {
		return 0, fmt.Errorf("%w: who saw it", ErrInvalid)
	}
	d, err := s.Diff(ctx, q)
	if err != nil {
		return 0, err
	}
	at := s.now().UTC()
	var rows []Seen
	for _, r := range d.Repos {
		for _, f := range r.Files {
			rows = append(rows, Seen{SubjectKind: d.Subject.Kind, SubjectID: d.Subject.ID, ProjectID: d.Subject.ProjectID, Reviewer: q.Reviewer, RepoID: r.RepoID, Path: f.Path,
				Blob: f.NewBlob, Commit: r.To, At: at})
		}
	}
	return len(rows), s.store.PutSeen(ctx, rows)
}
