package review

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/BryanSant/syre/internal/events"
	"github.com/BryanSant/syre/internal/ids"
	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/snapshot"
)

// Config tunes the domain.
type Config struct {
	// PromptDiffBytes caps the diff a reviewer's prompt carries; FileDiffBytes each file's
	// part of it. The rest the reviewer reads with its tools.
	PromptDiffBytes int
	FileDiffBytes   int
	// ReadBytes caps what one read of the reviewer's tools returns.
	ReadBytes int
	// QuoteLines caps the code a Request changes quotes per comment.
	QuoteLines int
	// SettleTimeout bounds the wait for the author's latest turn to reach the shadow repo
	// before a cross-review reads it; SettlePoll is how often it looks.
	SettleTimeout time.Duration
	SettlePoll    time.Duration
}

// DefaultConfig is the domain's configuration when none is given.
var DefaultConfig = Config{PromptDiffBytes: 24 << 10, FileDiffBytes: 6 << 10, ReadBytes: 48 << 10, QuoteLines: 8,
	SettleTimeout: 45 * time.Second, SettlePoll: 250 * time.Millisecond}

// Deps is what a Service is built from.
type Deps struct {
	Store     Store
	Work      Work
	Snapshots Snapshots
	// Shadows, Reviewers, Runs, Delivery and CI may be nil in tests that do not reach them.
	Shadows   Shadows
	Reviewers Reviewers
	Runs      Runs
	Delivery  Delivery
	CI        CI
	Events    *events.Bus
	Updates   Updates
	Config    Config
	Logger    *slog.Logger
	// Now is the clock (nil: time.Now).
	Now func() time.Time
}

// Service is the review domain's contract.
type Service struct {
	store     Store
	work      Work
	snaps     Snapshots
	shadows   Shadows
	reviewers Reviewers
	runs      Runs
	delivery  Delivery
	ci        CI
	bus       *events.Bus
	updates   Updates
	cfg       Config
	logger    *slog.Logger
	now       func() time.Time
}

// New builds the Service.
func New(d Deps) *Service {
	s := &Service{store: d.Store, work: d.Work, snaps: d.Snapshots, shadows: d.Shadows, reviewers: d.Reviewers, runs: d.Runs,
		delivery: d.Delivery, ci: d.CI, bus: d.Events, updates: d.Updates, cfg: d.Config, logger: cmp.Or(d.Logger, slog.Default()), now: d.Now}
	if s.now == nil {
		s.now = time.Now
	}
	def := DefaultConfig
	s.cfg.PromptDiffBytes = cmp.Or(s.cfg.PromptDiffBytes, def.PromptDiffBytes)
	s.cfg.FileDiffBytes = cmp.Or(s.cfg.FileDiffBytes, def.FileDiffBytes)
	s.cfg.ReadBytes = cmp.Or(s.cfg.ReadBytes, def.ReadBytes)
	s.cfg.QuoteLines = cmp.Or(s.cfg.QuoteLines, def.QuoteLines)
	s.cfg.SettleTimeout = cmp.Or(s.cfg.SettleTimeout, def.SettleTimeout)
	s.cfg.SettlePoll = cmp.Or(s.cfg.SettlePoll, def.SettlePoll)
	return s
}

func (s *Service) kick() {
	if s.bus != nil {
		s.bus.Kick()
	}
}

func (s *Service) broadcast(kind protocol.FleetKind, item any) {
	if s.updates != nil {
		s.updates.Broadcast(kind, item)
	}
}

// subject resolves a subject; a task reference is the usual one (the REST routes').
func (s *Service) subject(ctx context.Context, ref SubjectRef) (Subject, error) {
	sub, err := s.work.Subject(ctx, ref)
	if err != nil {
		return Subject{}, err
	}
	if sub.Repos == nil {
		sub.Repos = []SubjectRepo{}
	}
	return sub, nil
}

// --- the change as the hub has it -------------------------------------------------

// repoChange is one repo of a subject's change, as the author chat's stored snapshots
// have it.
type repoChange struct {
	RepoID, Repo string
	// Base is the checkout's base; End the latest stored turn's end (its snapshot);
	// EndHead its HEAD.
	Base, End, EndHead string
}

// changes are the repos of the subject's change, in the order the chat's turns first
// named them (none for a subject without snapshots).
func (s *Service) changes(ctx context.Context, sub Subject) ([]repoChange, snapshot.ChatView, error) {
	if sub.ChatID == "" || s.snaps == nil {
		return nil, snapshot.ChatView{}, nil
	}
	v, err := s.snaps.List(ctx, sub.ChatID)
	if errors.Is(err, snapshot.ErrNotFound) {
		return nil, snapshot.ChatView{}, nil
	}
	if err != nil {
		return nil, snapshot.ChatView{}, err
	}
	var out []repoChange
	idx := map[string]int{}
	for _, t := range v.Turns {
		for _, r := range t.Repos {
			if r.State != snapshot.StateStored {
				continue
			}
			i, ok := idx[r.RepoID]
			if !ok {
				i = len(out)
				idx[r.RepoID] = i
				out = append(out, repoChange{RepoID: r.RepoID, Repo: r.Repo, Base: r.Base})
			}
			c := &out[i]
			c.End, c.EndHead = cmp.Or(r.After, r.Before), cmp.Or(r.AfterHead, r.BeforeHead)
		}
	}
	return out, v, nil
}

// heads are where the subject's change is now.
func (s *Service) heads(ctx context.Context, sub Subject) []Head {
	cs, _, err := s.changes(ctx, sub)
	if err != nil {
		s.logger.Warn("read a review's heads failed", "subject", sub.ID, "err", err)
	}
	out := []Head{}
	for _, c := range cs {
		out = append(out, Head{RepoID: c.RepoID, Repo: c.Repo, Commit: c.End, Head: c.EndHead})
	}
	return out
}

// lastVerdict is the subject's latest round that reviewed the work (nil: none).
func lastVerdict(rounds []Round) *Round {
	for i := len(rounds) - 1; i >= 0; i-- {
		if rounds[i].Decided() {
			return &rounds[i]
		}
	}
	return nil
}

func headOf(r *Round, repoID string) string {
	if r == nil {
		return ""
	}
	for _, h := range r.Heads {
		if h.RepoID == repoID {
			return h.Commit
		}
	}
	return ""
}

func nextRound(rounds []Round) int {
	if len(rounds) == 0 {
		return 1
	}
	return rounds[len(rounds)-1].Round + 1
}

// --- the review ------------------------------------------------------------------------

// CommentCounts counts comments by status.
type CommentCounts struct {
	Open     int `json:"open"`
	Sent     int `json:"sent"`
	Resolved int `json:"resolved"`
	Outdated int `json:"outdated"`
}

func (c *CommentCounts) add(st CommentStatus) {
	switch st {
	case CommentOpen:
		c.Open++
	case CommentSent:
		c.Sent++
	case CommentResolved:
		c.Resolved++
	case CommentOutdated:
		c.Outdated++
	}
}

// View is a subject's review: its rounds, its latest guide, where the change is, and its
// comments' counts.
type View struct {
	Subject Subject `json:"subject"`
	Rounds  []Round `json:"rounds"`
	// NextRound is the number the next verdict gets.
	NextRound int `json:"next_round"`
	// Pending is a cross-review still at work.
	Pending *Round `json:"pending,omitempty"`
	// LastVerdict is the latest round that reviewed the work: the "since the last
	// verdict" scope starts at its heads.
	LastVerdict *Round `json:"last_verdict,omitempty"`
	// Guide is the latest Change Guide (pending, ready or failed).
	Guide    *Guide        `json:"guide,omitempty"`
	Heads    []Head        `json:"heads"`
	Comments CommentCounts `json:"comments"`
}

// Get is the review of a task (its issue's when it has one).
func (s *Service) Get(ctx context.Context, task string) (View, error) {
	sub, err := s.subject(ctx, SubjectRef{Task: task})
	if err != nil {
		return View{}, err
	}
	rounds, err := s.store.Rounds(ctx, sub.Kind, sub.ID)
	if err != nil {
		return View{}, err
	}
	out := View{Subject: sub, Rounds: rounds, NextRound: nextRound(rounds), LastVerdict: lastVerdict(rounds), Heads: s.heads(ctx, sub)}
	if out.Rounds == nil {
		out.Rounds = []Round{}
	}
	for i := range rounds {
		if rounds[i].Verdict == VerdictPending {
			out.Pending = &rounds[i]
		}
	}
	guides, err := s.store.Guides(ctx, sub.Kind, sub.ID)
	if err != nil {
		return View{}, err
	}
	if len(guides) > 0 {
		out.Guide = &guides[0]
	}
	comments, err := s.store.Comments(ctx, sub.Kind, sub.ID)
	if err != nil {
		return View{}, err
	}
	for _, c := range comments {
		out.Comments.add(c.Status)
	}
	return out, nil
}

// DecideRequest is a person's verdict on a task's work.
type DecideRequest struct {
	Task    string
	Person  string
	Verdict Verdict
	// Note is the person's summary (optional for changes requested when comments are
	// open).
	Note string
}

// DecisionView is a verdict's result.
type DecisionView struct {
	Round Round `json:"round"`
	// CommentsSent counts the inline comments the Request changes carried.
	CommentsSent    int        `json:"comments_sent"`
	Delivered       ChangesVia `json:"delivered,omitempty"`
	FollowUpTaskID  string     `json:"follow_up_task_id,omitempty"`
	FollowUpTaskSID string     `json:"follow_up_task_sid,omitempty"`
	// Review is the core's delivery record of the task.
	Review any `json:"review,omitempty"`
	// Prompt is what the agent was sent (changes requested).
	Prompt string `json:"prompt,omitempty"`
}

// Decide records a person's verdict and carries it out. Changes requested compile the
// open inline comments and the note into one Request changes (Compile), which the core
// hands to the agent as the next turn of the work's chat; the comments are then sent with
// the round. Approve delivers the work.
func (s *Service) Decide(ctx context.Context, req DecideRequest) (DecisionView, error) {
	switch req.Verdict {
	case VerdictApproved, VerdictChangesRequested:
	case VerdictPending, VerdictFailed:
		return DecisionView{}, fmt.Errorf("%w: decision must be %q or %q", ErrInvalid, VerdictApproved, VerdictChangesRequested)
	default:
		return DecisionView{}, fmt.Errorf("%w: decision must be %q or %q", ErrInvalid, VerdictApproved, VerdictChangesRequested)
	}
	if s.delivery == nil {
		return DecisionView{}, fmt.Errorf("%w: this hub delivers no reviews", ErrConflict)
	}
	sub, err := s.subject(ctx, SubjectRef{Task: req.Task})
	if err != nil {
		return DecisionView{}, err
	}
	if sub.TaskID == "" {
		return DecisionView{}, fmt.Errorf("%w: %s has no run to decide on", ErrConflict, sub.SID)
	}
	rounds, err := s.store.Rounds(ctx, sub.Kind, sub.ID)
	if err != nil {
		return DecisionView{}, err
	}
	round := nextRound(rounds)
	note := strings.TrimSpace(req.Note)
	var open []Comment
	text := note
	if req.Verdict == VerdictChangesRequested {
		all, err := s.store.Comments(ctx, sub.Kind, sub.ID)
		if err != nil {
			return DecisionView{}, err
		}
		for _, c := range all {
			if c.Status == CommentOpen {
				open = append(open, c)
			}
		}
		if note == "" && len(open) == 0 {
			return DecisionView{}, fmt.Errorf("%w: say what should change", ErrInvalid)
		}
		if len(open) > 0 {
			// Without inline comments the note is the message, as the person wrote it.
			text = Compile(round, note, open, s.quotes(ctx, open))
		}
	}
	// What this verdict reviewed: taken before the agent can move on.
	heads := s.heads(ctx, sub)
	out, err := s.delivery.Decide(ctx, Decision{TaskID: sub.TaskID, Verdict: req.Verdict, Text: text, Note: note})
	if err != nil {
		return DecisionView{}, err
	}
	now := s.now().UTC()
	var sent []string
	if req.Verdict == VerdictChangesRequested && out.Via != "" {
		for _, c := range open {
			sent = append(sent, c.ID)
		}
	}
	r := Round{ID: ids.UUID(), SubjectKind: sub.Kind, SubjectID: sub.ID, ProjectID: sub.ProjectID, IssueID: sub.IssueID, TaskID: sub.TaskID,
		ChatID: sub.ChatID, Round: round, Reviewer: ReviewerPerson, DecidedBy: req.Person, Verdict: req.Verdict, Note: note,
		Heads: heads, Comments: len(sent), CreatedAt: now, DecidedAt: now}
	r, err = s.store.AddRound(ctx, r, decidedEvent(r))
	if err != nil {
		return DecisionView{}, err
	}
	s.kick()
	if len(sent) > 0 {
		if err := s.store.MarkSent(ctx, sent, r.Round, now); err != nil {
			return DecisionView{}, err
		}
	}
	s.broadcast(protocol.FleetKindReviewRound, r)
	view := DecisionView{Round: r, CommentsSent: len(sent), Delivered: out.Via, FollowUpTaskID: out.FollowUpTaskID,
		FollowUpTaskSID: out.FollowUpTaskSID, Review: out.Record}
	if req.Verdict == VerdictChangesRequested {
		view.Prompt = text
	}
	return view, nil
}

func decidedEvent(r Round) RoundDecided {
	at := r.DecidedAt
	if at.IsZero() {
		at = r.CreatedAt
	}
	return RoundDecided{SubjectKind: r.SubjectKind, SubjectID: r.SubjectID, ProjectID: r.ProjectID, IssueID: r.IssueID, TaskID: r.TaskID,
		Round: r.Round, Reviewer: r.Reviewer, Verdict: r.Verdict, Heads: r.Heads, Comments: r.Comments, At: at}
}
