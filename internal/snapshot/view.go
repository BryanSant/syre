package snapshot

import (
	"cmp"
	"context"
	"fmt"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/BryanSant/syre/internal/gitutil"
	"github.com/BryanSant/syre/internal/protocol"
)

// RepoView is one turn's snapshots of one repo as the REST routes show them.
type RepoView struct {
	ID         string                  `json:"id"`
	ChatID     string                  `json:"chat_id"`
	Seq        int                     `json:"seq"`
	TurnID     string                  `json:"turn_id"`
	RepoID     string                  `json:"repo_id"`
	Repo       string                  `json:"repo"`
	MachineID  string                  `json:"machine_id"`
	State      State                   `json:"state"`
	Error      string                  `json:"error,omitempty"`
	Base       string                  `json:"base,omitempty"`
	Before     string                  `json:"before,omitempty"`
	BeforeHead string                  `json:"before_head,omitempty"`
	After      string                  `json:"after,omitempty"`
	AfterHead  string                  `json:"after_head,omitempty"`
	Stats      gitutil.DiffStats       `json:"stats"`
	Files      []gitutil.FileChange    `json:"files"`
	Skipped    []protocol.SnapshotSkip `json:"skipped"`
	CreatedAt  time.Time               `json:"created_at"`
	StoredAt   time.Time               `json:"stored_at,omitzero"`
}

func repoView(r Snapshot) RepoView {
	v := RepoView{ID: r.ID, ChatID: r.ChatID, Seq: r.Seq, TurnID: r.TurnID, RepoID: r.RepoID, Repo: r.Repo, MachineID: r.MachineID, State: r.State,
		Error: r.Error, Base: r.Base, Before: r.Before, BeforeHead: r.BeforeHead, After: r.After, AfterHead: r.AfterHead, Stats: r.Stats,
		Files: r.Files, Skipped: r.Skipped, CreatedAt: r.CreatedAt, StoredAt: r.StoredAt}
	if v.Files == nil {
		v.Files = []gitutil.FileChange{}
	}
	if v.Skipped == nil {
		v.Skipped = []protocol.SnapshotSkip{}
	}
	return v
}

// TurnView is one turn: its repos' snapshots and their totals.
type TurnView struct {
	Seq       int               `json:"seq"`
	TurnID    string            `json:"turn_id"`
	CreatedAt time.Time         `json:"created_at"`
	Stats     gitutil.DiffStats `json:"stats"`
	Repos     []RepoView        `json:"repos"`
}

// ForkView says where a forked chat came from.
type ForkView struct {
	FromChatID string `json:"from_chat_id"`
	FromSeq    int    `json:"from_seq"`
	// Native: it forked the agent's own session; else its first prompt carried the
	// history up to that turn.
	Native bool `json:"native"`
}

// ChatView is a chat's turn snapshots, oldest first.
type ChatView struct {
	ChatID  string    `json:"chat_id"`
	ChatSID string    `json:"chat_sid"`
	Fork    *ForkView `json:"fork,omitempty"`
	// LatestSeq is the last turn numbered for snapshots (0: none). Its rows are missing
	// until the machine reports the turn, and pending until the hub has its objects.
	LatestSeq int        `json:"latest_seq"`
	Turns     []TurnView `json:"turns"`
}

// Settled reports whether every numbered turn's snapshots are recorded and none is still
// pending: what the hub will have of the chat's latest turn is in its shadow repo.
func (v ChatView) Settled() bool {
	if v.LatestSeq == 0 {
		return true
	}
	if len(v.Turns) == 0 || v.Turns[len(v.Turns)-1].Seq < v.LatestSeq {
		return false
	}
	for _, t := range v.Turns {
		for _, r := range t.Repos {
			if r.State == StatePending {
				return false
			}
		}
	}
	return true
}

// List is a chat's turn snapshots (a chat with none has an empty list).
func (s *Service) List(ctx context.Context, chatRef string) (ChatView, error) {
	info, err := s.chats.Chat(ctx, chatRef)
	if err != nil {
		return ChatView{}, err
	}
	out := ChatView{ChatID: info.ID, ChatSID: info.SID, Turns: []TurnView{}}
	if f, err := s.store.Fork(ctx, info.ID); err == nil {
		out.Fork = &ForkView{FromChatID: f.FromChatID, FromSeq: f.FromSeq, Native: f.Native}
	}
	if c, err := s.store.Chat(ctx, info.ID); err == nil {
		out.LatestSeq = c.NextSeq - 1
	}
	rows, err := s.store.List(ctx, info.ID)
	if err != nil {
		return ChatView{}, err
	}
	for _, r := range rows {
		if n := len(out.Turns); n == 0 || out.Turns[n-1].Seq != r.Seq {
			out.Turns = append(out.Turns, TurnView{Seq: r.Seq, TurnID: r.TurnID, CreatedAt: r.CreatedAt})
		}
		t := &out.Turns[len(out.Turns)-1]
		t.Repos = append(t.Repos, repoView(r))
		t.Stats.FilesChanged += r.Stats.FilesChanged
		t.Stats.Insertions += r.Stats.Insertions
		t.Stats.Deletions += r.Stats.Deletions
	}
	return out, nil
}

// DiffScope is what a diff compares.
type DiffScope string

const (
	// ScopeMergeBase: the checkout's base .. the latest turn's end.
	ScopeMergeBase DiffScope = "merge_base"
	// ScopeLastCommit: HEAD at the latest turn's end .. that end (the uncommitted work).
	ScopeLastCommit DiffScope = "last_commit"
	// ScopeLastTurn: the latest turn's start .. its end.
	ScopeLastTurn DiffScope = "last_turn"
	// ScopeTurnRange: turn FromSeq's start .. turn ToSeq's end (0: the latest): "diff from
	// here" is FromSeq alone, one turn's diff FromSeq = ToSeq.
	ScopeTurnRange DiffScope = "turn_range"
	// ScopeCommits: any two commits or snapshots of the shadow repo (From .. To).
	ScopeCommits DiffScope = "commits"
)

// DiffRequest names a diff of one of a chat's repos.
type DiffRequest struct {
	Chat string
	// Repo is the repo's name or id ("": the chat's only repo).
	Repo    string
	Scope   DiffScope
	FromSeq int
	ToSeq   int
	From    string
	To      string
}

// DiffView is a diff's files and totals.
type DiffView struct {
	ChatID string               `json:"chat_id"`
	RepoID string               `json:"repo_id"`
	Repo   string               `json:"repo"`
	Scope  DiffScope            `json:"scope"`
	From   string               `json:"from"`
	To     string               `json:"to"`
	Files  []gitutil.FileChange `json:"files"`
	Stats  gitutil.DiffStats    `json:"stats"`
}

// resolved is a diff request against the chat's stored snapshots.
type resolved struct {
	chat     ChatInfo
	repoID   string
	repo     string
	dir      string
	from, to string
}

// resolve finds a request's repo, shadow repo and range. It reads the hub's copy only:
// the machine need not be online.
func (s *Service) resolve(ctx context.Context, req DiffRequest) (resolved, error) {
	if !s.stores() {
		return resolved{}, fmt.Errorf("%w: this hub keeps no snapshots", ErrConflict)
	}
	info, err := s.chats.Chat(ctx, req.Chat)
	if err != nil {
		return resolved{}, err
	}
	rows, err := s.store.List(ctx, info.ID)
	if err != nil {
		return resolved{}, err
	}
	var stored []Snapshot
	repos := map[string]bool{}
	for _, r := range rows {
		if repoName(r, req.Repo) && r.State == StateStored {
			stored = append(stored, r)
			repos[r.RepoID] = true
		}
	}
	switch {
	case len(stored) == 0:
		return resolved{}, fmt.Errorf("%w: chat %s has no stored snapshots of %q", ErrNotFound, info.SID, cmp.Or(req.Repo, "its repos"))
	case len(repos) > 1:
		return resolved{}, fmt.Errorf("%w: chat %s works in several repos; name one", ErrInvalid, info.SID)
	}
	last := stored[len(stored)-1]
	out := resolved{chat: info, repoID: last.RepoID, repo: last.Repo}
	end := func(r Snapshot) string { return cmp.Or(r.After, r.Before) }
	start := func(r Snapshot) string { return cmp.Or(r.Before, r.Base) }
	bySeq := func(seq int) (Snapshot, error) {
		for _, r := range stored {
			if r.Seq == seq {
				return r, nil
			}
		}
		return Snapshot{}, fmt.Errorf("%w: turn %d of chat %s has no stored snapshot of %s", ErrNotFound, seq, info.SID, last.Repo)
	}
	switch req.Scope {
	case ScopeMergeBase:
		out.from, out.to = stored[0].Base, end(last)
	case ScopeLastCommit:
		out.from, out.to = cmp.Or(last.AfterHead, last.BeforeHead), end(last)
	case ScopeLastTurn, "":
		out.from, out.to = start(last), end(last)
	case ScopeTurnRange:
		first, err := bySeq(req.FromSeq)
		if err != nil {
			return resolved{}, err
		}
		to := last
		if req.ToSeq > 0 {
			if to, err = bySeq(req.ToSeq); err != nil {
				return resolved{}, err
			}
		}
		if to.Seq < first.Seq {
			return resolved{}, fmt.Errorf("%w: turn %d is before turn %d", ErrInvalid, to.Seq, first.Seq)
		}
		out.from, out.to = start(first), end(to)
	case ScopeCommits:
		out.from, out.to = strings.TrimSpace(req.From), strings.TrimSpace(req.To)
		if !gitutil.ValidObjectName(out.to) || (out.from != "" && !gitutil.ValidObjectName(out.from)) {
			return resolved{}, fmt.Errorf("%w: commits are full object names", ErrInvalid)
		}
	default:
		return resolved{}, fmt.Errorf("%w: scope %q", ErrInvalid, req.Scope)
	}
	if out.dir, err = s.shadows.Shadow(ctx, out.repoID); err != nil {
		return resolved{}, err
	}
	have, err := gitutil.HaveObjects(ctx, out.dir, nonEmpty(out.from, out.to))
	if err != nil {
		return resolved{}, err
	}
	if len(have) != len(nonEmpty(out.from, out.to)) {
		return resolved{}, fmt.Errorf("%w: the shadow repo of %s lacks %s..%s", ErrNotFound, out.repo, out.from, out.to)
	}
	return out, nil
}

// Diff is the files and totals of a request's range, read from the hub's shadow repo.
func (s *Service) Diff(ctx context.Context, req DiffRequest) (DiffView, error) {
	rs, err := s.resolve(ctx, req)
	if err != nil {
		return DiffView{}, err
	}
	d, err := gitutil.DiffSnapshots(ctx, rs.dir, rs.from, rs.to)
	if err != nil {
		return DiffView{}, err
	}
	if d.Files == nil {
		d.Files = []gitutil.FileChange{}
	}
	return DiffView{ChatID: rs.chat.ID, RepoID: rs.repoID, Repo: rs.repo, Scope: cmp.Or(req.Scope, ScopeLastTurn), From: rs.from, To: rs.to,
		Files: d.Files, Stats: d.Stats}, nil
}

// FileSide is one side of a file: its text when it is text (capped), else only its size.
type FileSide struct {
	Exists    bool   `json:"exists"`
	Blob      string `json:"blob,omitempty"`
	Size      int64  `json:"size"`
	Binary    bool   `json:"binary"`
	Truncated bool   `json:"truncated"`
	Text      string `json:"text,omitempty"`
}

// FileView is a file before and after a diff's range.
type FileView struct {
	Repo    string   `json:"repo"`
	Path    string   `json:"path"`
	OldPath string   `json:"old_path,omitempty"`
	From    string   `json:"from"`
	To      string   `json:"to"`
	Before  FileSide `json:"before"`
	After   FileSide `json:"after"`
}

// File is a file on both sides of a request's range (OldPath: its path before, for a
// rename), each side capped at the configured size.
func (s *Service) File(ctx context.Context, req DiffRequest, path, oldPath string) (FileView, error) {
	if !gitutil.ValidSnapshotPath(path) || (oldPath != "" && !gitutil.ValidSnapshotPath(oldPath)) {
		return FileView{}, fmt.Errorf("%w: path %q", ErrInvalid, path)
	}
	rs, err := s.resolve(ctx, req)
	if err != nil {
		return FileView{}, err
	}
	out := FileView{Repo: rs.repo, Path: path, OldPath: oldPath, From: rs.from, To: rs.to}
	side := func(commit, p string) (FileSide, error) {
		if commit == "" {
			return FileSide{}, nil
		}
		f, err := gitutil.ReadFileAtCommit(ctx, rs.dir, commit, p, s.cfg.FileBytes)
		if err != nil {
			return FileSide{}, err
		}
		fs := FileSide{Exists: f.Exists, Blob: f.Blob, Size: f.Size, Binary: f.Binary || !utf8.Valid(trimRune(f.Data, f.Truncated)), Truncated: f.Truncated}
		if f.Exists && !fs.Binary {
			fs.Text = string(f.Data)
		}
		return fs, nil
	}
	if out.Before, err = side(rs.from, cmp.Or(oldPath, path)); err != nil {
		return FileView{}, err
	}
	if out.After, err = side(rs.to, path); err != nil {
		return FileView{}, err
	}
	return out, nil
}

// trimRune drops a rune a truncation cut in two from the end of b.
func trimRune(b []byte, truncated bool) []byte {
	if !truncated {
		return b
	}
	for i := 0; i < utf8.UTFMax && len(b) > 0; i++ {
		if utf8.Valid(b) {
			return b
		}
		b = b[:len(b)-1]
	}
	return b
}

// turnsAt are the chat's stored snapshots of turn seq (one per repo).
func turnsAt(rows []Snapshot, seq int) []Snapshot {
	var out []Snapshot
	for _, r := range rows {
		if r.Seq == seq {
			out = append(out, r)
		}
	}
	return out
}

// latestSeq is the chat's last turn with snapshots.
func latestSeq(rows []Snapshot) int {
	return slices.MaxFunc(rows, func(a, b Snapshot) int { return a.Seq - b.Seq }).Seq
}
