package provenance

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/BryanSant/syre/internal/events"
	"github.com/BryanSant/syre/internal/fleet"
	"github.com/BryanSant/syre/internal/gitutil"
	"github.com/BryanSant/syre/internal/ids"
	"github.com/BryanSant/syre/internal/snapshot"
)

// Config tunes the domain.
type Config struct {
	// Settle is how long a merge waits for its work's last turns to reach the shadow repo
	// (recorded with what is there after); RetryEvery how often it looks.
	Settle     time.Duration
	RetryEvery time.Duration
	// FetchFor is how long a merge whose commit the shadow repo lacks waits for its
	// machine; after it the merge is recorded from the snapshots.
	FetchFor time.Duration
	// MaxFiles, MaxPatchBytes and MaxFileBytes bound what one merge records; MaxChain the
	// snapshots chained (the latest are kept); PromptRunes a turn's prompt kept.
	MaxFiles      int
	MaxPatchBytes int
	MaxFileBytes  int64
	MaxChain      int
	PromptRunes   int
	// MaxCandidates bounds the hunks of a file a fingerprint lookup reads.
	MaxCandidates int
	// CommentRunes is how much of a review comment's text a merge keeps.
	CommentRunes int
}

// DefaultConfig is the domain's configuration when none is given.
var DefaultConfig = Config{Settle: 5 * time.Minute, RetryEvery: 15 * time.Second, FetchFor: 24 * time.Hour, MaxFiles: 500,
	MaxPatchBytes: 8 << 20, MaxFileBytes: 4 << 20, MaxChain: 400, PromptRunes: 240, MaxCandidates: 5000, CommentRunes: 400}

// Deps is what a Service is built from.
type Deps struct {
	Store Store
	// Shadows are the shadow repos (nil: the hub keeps none; merges are recorded without
	// hunks and lookups find nothing).
	Shadows   Shadows
	Snapshots Snapshots
	Issues    Issues
	Chats     Chats
	Repos     Repos
	// Reviews are the work's review comments (nil: merges are recorded without them).
	Reviews Reviews
	// Fleet tells the domain when a machine is back (its pending merges are fetched).
	Fleet  fleet.Dispatcher
	Config Config
	// Background runs the merges' computing on the hub's lifetime: the hub's shutdown
	// cancels it and waits for it before it closes the database and the shadow repos.
	Background Background
	Logger     *slog.Logger
	Now        func() time.Time
}

// Background runs work on the hub's lifetime.
type Background interface {
	// Go runs fn on a goroutine the hub waits for, with the hub's lifetime context; it
	// reports false (and does not run fn) once the hub is shutting down.
	Go(fn func(ctx context.Context)) bool
}

// Service is the provenance domain's contract.
type Service struct {
	store     Store
	shadows   Shadows
	snapshots Snapshots
	issues    Issues
	chats     Chats
	repos     Repos
	reviews   Reviews
	cfg       Config
	bg        Background
	logger    *slog.Logger
	now       func() time.Time

	mu sync.Mutex
	// busy are the merges being computed; locks serialize the work on one shadow repo.
	busy  map[string]bool
	locks map[string]*sync.Mutex
}

// New builds the Service; with d.Fleet it computes a machine's pending merges when the
// machine is current on a new link.
func New(d Deps) *Service {
	s := &Service{store: d.Store, shadows: d.Shadows, snapshots: d.Snapshots, issues: d.Issues, chats: d.Chats, repos: d.Repos, reviews: d.Reviews, cfg: d.Config,
		bg: d.Background, logger: cmp.Or(d.Logger, slog.Default()), now: d.Now,
		busy: map[string]bool{}, locks: map[string]*sync.Mutex{}}
	if s.now == nil {
		s.now = time.Now
	}
	def := DefaultConfig
	s.cfg.Settle = cmp.Or(s.cfg.Settle, def.Settle)
	s.cfg.RetryEvery = cmp.Or(s.cfg.RetryEvery, def.RetryEvery)
	s.cfg.FetchFor = cmp.Or(s.cfg.FetchFor, def.FetchFor)
	s.cfg.MaxFiles = cmp.Or(s.cfg.MaxFiles, def.MaxFiles)
	s.cfg.MaxPatchBytes = cmp.Or(s.cfg.MaxPatchBytes, def.MaxPatchBytes)
	s.cfg.MaxFileBytes = cmp.Or(s.cfg.MaxFileBytes, def.MaxFileBytes)
	s.cfg.MaxChain = max(cmp.Or(s.cfg.MaxChain, def.MaxChain), 3)
	s.cfg.PromptRunes = cmp.Or(s.cfg.PromptRunes, def.PromptRunes)
	s.cfg.MaxCandidates = cmp.Or(s.cfg.MaxCandidates, def.MaxCandidates)
	s.cfg.CommentRunes = cmp.Or(s.cfg.CommentRunes, def.CommentRunes)
	if d.Fleet != nil {
		d.Fleet.Watch("", fleet.Watcher{Current: s.current})
	}
	return s
}

func (s *Service) lock(key string) func() {
	s.mu.Lock()
	l := s.locks[key]
	if l == nil {
		l = &sync.Mutex{}
		s.locks[key] = l
	}
	s.mu.Unlock()
	l.Lock()
	return l.Unlock
}

// pinRef keeps a delivered commit (and its history) in a shadow repo.
func pinRef(commit string) string { return "refs/syre/provenance/" + commit }

// --- recording ---------------------------------------------------------------------------

// OnMergeLanded records a landed merge (subscriber provenance.record-merge): the work's
// facts now (issue, chats, summary, pinned decisions, the review comments that reached the
// agent or were resolved), its hunks in the background.
// Idempotent: a merge recorded for the event or the commit already is left as it is.
func (s *Service) OnMergeLanded(ctx context.Context, m events.Meta, ev events.MergeLanded) error {
	if ev.RepoID == "" || (ev.TaskID == "" && ev.IssueID == "") {
		return nil
	}
	w, err := s.issues.Work(ctx, ev.TaskID, ev.IssueID)
	if errors.Is(err, ErrNotFound) {
		s.logger.Info("a landed merge's work is gone; no provenance recorded", "task_id", ev.TaskID, "issue_id", ev.IssueID)
		return nil
	} else if err != nil {
		return err
	}
	merge := Merge{ID: ids.UUID(), EventID: m.ID, RepoID: ev.RepoID, ProjectID: cmp.Or(ev.ProjectID, w.ProjectID), Branch: ev.Branch,
		IssueID: w.IssueID, IssueSID: w.IssueSID, IssueTitle: w.IssueTitle, TaskID: w.TaskID, TaskSID: w.TaskSID, Chats: w.Chats,
		Summary: w.Summary, Decisions: w.Decisions, MachineID: w.MachineID, State: MergePending, MergedAt: cmp.Or(m.At, s.now()).UTC()}
	if gitutil.ValidObjectName(ev.SHA) {
		merge.Commit = ev.SHA
	}
	if merge.Comments, err = s.workComments(ctx, ev.TaskID, ev.IssueID, ev.RepoID); err != nil {
		return err
	}
	if n := len(w.Chats); n > 0 {
		if c, err := s.chats.Chat(ctx, w.Chats[n-1]); err == nil {
			merge.ChatID, merge.ChatSID, merge.Agent, merge.Model = c.ID, c.SID, c.Agent, c.Model
		}
	}
	got, created, err := s.store.Begin(ctx, merge)
	if err != nil {
		return err
	}
	if created {
		s.bg.Go(func(ctx context.Context) { s.processLogged(ctx, got.ID) })
	}
	return nil
}

// Reconcile computes every pending merge (at the hub's start).
func (s *Service) Reconcile(ctx context.Context) error {
	pending, err := s.store.Pending(ctx, "", time.Time{})
	if err != nil {
		return err
	}
	for _, m := range pending {
		s.processLogged(ctx, m.ID)
	}
	return nil
}

// current computes a machine's pending merges once it is current on a link.
func (s *Service) current(_ context.Context, link fleet.Link) {
	s.bg.Go(func(ctx context.Context) {
		pending, err := s.store.Pending(ctx, link.Machine, time.Time{})
		if err != nil {
			s.logger.Warn("list pending merges failed", "machine", link.Machine, "err", err)
			return
		}
		for _, m := range pending {
			s.processLogged(ctx, m.ID)
		}
	})
}

// errWait: a merge waits (for its last turns, or its machine); it stays pending.
var errWait = errors.New("waiting")

func (s *Service) processLogged(ctx context.Context, id string) {
	err := s.process(ctx, id, false)
	switch {
	case err == nil:
	case errors.Is(err, errWait):
		s.logger.Debug("a merge's provenance waits", "merge", id, "why", err)
	default:
		s.logger.Warn("record a merge's provenance failed", "merge", id, "err", err)
		if ferr := s.store.Fail(ctx, id, err.Error()); ferr != nil {
			s.logger.Warn("could not mark a merge's provenance as failed", "merge", id, "err", ferr)
		}
	}
}

// process computes a pending merge's hunks. With settle the merge is recorded with what
// the hub has now (no wait for turns, no fetch from the machine).
func (s *Service) process(ctx context.Context, id string, settle bool) error {
	s.mu.Lock()
	if s.busy[id] {
		s.mu.Unlock()
		return nil
	}
	s.busy[id] = true
	s.mu.Unlock()
	defer func() {
		s.mu.Lock()
		delete(s.busy, id)
		s.mu.Unlock()
	}()
	m, err := s.store.Merge(ctx, id)
	if err != nil || m.State != MergePending {
		return err
	}
	settle = settle || s.now().Sub(m.MergedAt) >= s.cfg.FetchFor
	rows, settled, err := s.turnRows(ctx, m)
	if err != nil {
		return err
	}
	young := s.now().Sub(m.MergedAt) < s.cfg.Settle
	if !settled && !settle && young {
		s.retryLater(id)
		return fmt.Errorf("%w: the work's last turns are not in the shadow repo yet", errWait)
	}
	if s.shadows == nil {
		m.Source = SourceNone
		_, err := s.store.Record(ctx, m, nil)
		return err
	}
	dir, err := s.shadows.Shadow(ctx, m.RepoID)
	if err != nil {
		return err
	}
	from, to, source, err := s.deliveredRange(ctx, m, dir, rows, settle)
	if errors.Is(err, errWait) && young {
		s.retryLater(id) // a machine slow to answer or briefly away; later, it is asked when it links
	}
	if err != nil {
		return err
	}
	m.From, m.To, m.Source = from, to, source
	var hunks []Hunk
	if m.Comments, err = s.store.Comments(ctx, m.ID, ""); err != nil {
		return err
	}
	if to != "" {
		unlock := s.lock("shadow:" + m.RepoID)
		hunks, err = s.attribute(ctx, m, dir, from, to, rows)
		if err == nil {
			m.Comments = anchorComments(ctx, dir, to, m.Comments)
		}
		unlock()
		if err != nil {
			return err
		}
	}
	m.RecordedAt = s.now().UTC()
	_, err = s.store.Record(ctx, m, hunks)
	return err
}

// retryLater computes the merge again after RetryEvery (while the hub runs).
func (s *Service) retryLater(id string) {
	s.bg.Go(func(ctx context.Context) {
		t := time.NewTimer(s.cfg.RetryEvery)
		defer t.Stop()
		select {
		case <-ctx.Done():
		case <-t.C:
			s.processLogged(ctx, id)
		}
	})
}

// turnRows are the stored turn snapshots of the merge's repo by every chat of its work,
// in the order the turns ran; settled says no numbered turn is still on its way.
func (s *Service) turnRows(ctx context.Context, m Merge) ([]turnRow, bool, error) {
	var rows []turnRow
	settled := true
	if s.snapshots == nil {
		return nil, true, nil
	}
	for _, chatID := range m.Chats {
		info, err := s.chats.Chat(ctx, chatID)
		if errors.Is(err, ErrNotFound) {
			continue
		} else if err != nil {
			return nil, false, err
		}
		v, err := s.snapshots.List(ctx, chatID)
		if errors.Is(err, snapshot.ErrNotFound) {
			continue
		} else if err != nil {
			return nil, false, err
		}
		settled = settled && v.Settled()
		for _, t := range v.Turns {
			for _, r := range t.Repos {
				if r.RepoID == m.RepoID && r.State == snapshot.StateStored {
					rows = append(rows, turnRow{RepoView: r, chat: info})
				}
			}
		}
	}
	sort.SliceStable(rows, func(i, j int) bool { return rows[i].CreatedAt.Before(rows[j].CreatedAt) })
	return rows, settled, nil
}

// deliveredRange is the range whose added lines the merge delivered: the merged commit
// from where it left the target branch, when the shadow repo has it or can fetch it;
// else the work's base to its last turn's end (the snapshots).
func (s *Service) deliveredRange(ctx context.Context, m Merge, dir string, rows []turnRow, settle bool) (from, to string, src Source, err error) {
	if m.Commit != "" && s.snapshots != nil {
		f := snapshot.CommitFetch{RepoID: m.RepoID, Chats: m.Chats, Branch: m.Branch, Commits: []string{m.Commit},
			Pins: map[string]string{pinRef(m.Commit): m.Commit}}
		for _, r := range rows {
			f.Have = append(f.Have, r.Base, r.BeforeHead, r.AfterHead, r.Before, r.After)
		}
		if settle {
			f.Chats = nil // no fetch: only what the shadow repo has
		}
		switch err := s.snapshots.FetchCommits(ctx, f); {
		case err == nil:
			from, err := s.deliveredBase(ctx, dir, m.Commit, rows)
			if err != nil {
				return "", "", "", err
			}
			return from, m.Commit, SourceCommit, nil
		case errors.Is(err, snapshot.ErrConflict) && !settle:
			return "", "", "", fmt.Errorf("%w: %w", errWait, err)
		case errors.Is(err, snapshot.ErrConflict), errors.Is(err, snapshot.ErrNotFound):
			s.logger.Info("a merge's commit is not in the shadow repo; recording it from the snapshots", "merge", m.ID, "commit", m.Commit, "err", err)
		default:
			return "", "", "", err
		}
	}
	if len(rows) == 0 {
		return "", "", SourceNone, nil
	}
	last := rows[len(rows)-1]
	return rows[0].Base, cmp.Or(last.After, last.Before), SourceSnapshots, nil
}

// maxWalk bounds the commits a rebased delivery is walked back over.
const maxWalk = 200

// deliveredBase is where the merged commit to left the target branch: a merge commit's
// first parent; else to's parent, walking back first over the commits that are the
// work's own commits rebased (their patch ids are the branch's): a squash is one commit,
// a rebase or a fast-forward the branch's commits.
func (s *Service) deliveredBase(ctx context.Context, dir, to string, rows []turnRow) (string, error) {
	parents, err := gitutil.CommitParents(ctx, dir, to)
	if err != nil {
		return "", err
	}
	switch {
	case len(parents) == 0:
		return "", nil
	case len(parents) > 1:
		return parents[0], nil
	}
	branch := map[string]bool{}
	if n := len(rows); n > 0 {
		base, tip := rows[0].Base, cmp.Or(rows[n-1].AfterHead, rows[n-1].BeforeHead)
		if have, err := gitutil.HaveObjects(ctx, dir, []string{base, tip}); err == nil && len(have) == 2 && base != tip {
			ids, err := gitutil.PatchIDs(ctx, dir, false, base+".."+tip)
			if err != nil {
				return "", err
			}
			for _, id := range ids {
				branch[id] = true
			}
		}
	}
	parent := parents[0]
	for n := 1; n < min(len(branch)+1, maxWalk); n++ {
		pp, err := gitutil.CommitParents(ctx, dir, parent)
		if err != nil {
			return "", err
		}
		if len(pp) != 1 {
			break
		}
		ids, err := gitutil.PatchIDs(ctx, dir, true, parent)
		if err != nil {
			return "", err
		}
		if !branch[ids[parent]] {
			break
		}
		parent = pp[0] // parent is a delivered commit too
	}
	return parent, nil
}

// --- trailers ------------------------------------------------------------------------

// CommitMessage is msg with Syre's trailers naming the work (Syre-Issue: its issue's sid,
// Syre-Chat: its chat's), unless the repo opted out (msg as it is then).
func (s *Service) CommitMessage(ctx context.Context, repoID, msg, issueSID, chatSID string) string {
	if repoID != "" {
		set, err := s.store.RepoSettings(ctx, repoID)
		if err != nil {
			s.logger.Warn("read a repo's provenance settings failed; trailers added", "repo_id", repoID, "err", err)
		} else if !set.Trailers {
			return msg
		}
	}
	var trailers []string
	if issueSID = strings.TrimSpace(issueSID); issueSID != "" {
		trailers = append(trailers, TrailerIssue+": "+issueSID)
	}
	if chatSID = strings.TrimSpace(chatSID); chatSID != "" {
		trailers = append(trailers, TrailerChat+": "+chatSID)
	}
	if len(trailers) == 0 {
		return msg
	}
	return strings.TrimRight(msg, "\n") + "\n\n" + strings.Join(trailers, "\n")
}

// RepoSettings are a repo's provenance settings (repo: an id or sid).
func (s *Service) RepoSettings(ctx context.Context, repo string) (RepoSettings, error) {
	r, err := s.repos.Repo(ctx, repo)
	if err != nil {
		return RepoSettings{}, err
	}
	return s.store.RepoSettings(ctx, r.ID)
}

// SetRepoSettings stores a repo's settings (set.RepoID: an id or sid).
func (s *Service) SetRepoSettings(ctx context.Context, set RepoSettings) (RepoSettings, error) {
	r, err := s.repos.Repo(ctx, set.RepoID)
	if err != nil {
		return RepoSettings{}, err
	}
	set.RepoID = r.ID
	if err := s.store.SetRepoSettings(ctx, set); err != nil {
		return RepoSettings{}, err
	}
	return set, nil
}

// Merge is a recorded merge with its hunks of path ("": every file).
func (s *Service) Merge(ctx context.Context, id, path string) (Merge, []Hunk, error) {
	m, err := s.store.Merge(ctx, id)
	if err != nil {
		return Merge{}, nil, err
	}
	hunks, err := s.store.Hunks(ctx, id, path)
	if err != nil {
		return Merge{}, nil, err
	}
	return m, slices.Clip(hunks), nil
}
