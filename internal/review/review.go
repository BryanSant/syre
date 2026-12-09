// Package review is the review domain (docs/design/review.md): the rounds of review an
// issue's work (or a task's without an issue) goes through, each with its verdict and the
// heads it reviewed; what each person has seen of the change, by file and blob; inline
// comments anchored to lines of a snapshot or commit, batched into one Request changes;
// and Change Guides, an agent reviewer's ordered walk through the change (round 2 and
// later: through what changed since the last verdict).
//
// The change itself is the snapshot domain's (internal/snapshot): every diff, file and
// quote is read from the hub's shadow repo, so a review works while the machine sleeps.
// What a verdict does to the work (delivery, the next turn of the issue's chat, the issue
// run's end) is the legacy core's, behind the interfaces this package declares.
package review

import (
	"context"
	"time"

	"github.com/BryanSant/syre/internal/hubapi"
	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/snapshot"
)

// Errors of the Service; wrapped with what was wrong.
var (
	ErrNotFound = hubapi.NewError(hubapi.NotFound, "not found")
	ErrInvalid  = hubapi.NewError(hubapi.Invalid, "invalid")
	// ErrConflict: the request does not fit the review's state (no snapshots to read, a
	// guide is being written, no run to decide on).
	ErrConflict = hubapi.NewError(hubapi.Conflict, "conflict")
	// ErrUnavailable: no reviewer can run now (the routing policy waits for a reset, no
	// machine has an agent).
	ErrUnavailable = hubapi.NewError(hubapi.Unavailable, "unavailable")
)

// SubjectKind is what a review is about.
type SubjectKind string

const (
	// SubjectIssue: an issue's work, across its runs and their chat.
	SubjectIssue SubjectKind = "issue"
	// SubjectTask: a task without an issue (a chat's or a terminal session's work).
	SubjectTask SubjectKind = "task"
)

// Subject is what a review is about, as the legacy core has it.
type Subject struct {
	Kind SubjectKind `json:"kind"`
	// ID is the issue's or the task's id; SID its short id.
	ID        string `json:"id"`
	SID       string `json:"sid"`
	Title     string `json:"title"`
	ProjectID string `json:"project_id,omitempty"`
	IssueID   string `json:"issue_id,omitempty"`
	// TaskID is the task a verdict decides on (an issue's latest run's; "" while it has
	// none).
	TaskID string `json:"task_id,omitempty"`
	// ChatID is the author's chat, whose turn snapshots are the change ("": none, a
	// terminal session's task).
	ChatID string `json:"chat_id,omitempty"`
	// MachineID is where the work ran.
	MachineID string `json:"machine_id,omitempty"`
	// Acceptance are the acceptance items the work answers.
	Acceptance []string `json:"acceptance,omitempty"`
	// Repos are the repos it works in, with its branch in each.
	Repos []SubjectRepo `json:"repos"`
}

// SubjectRepo is one repo a subject works in.
type SubjectRepo struct {
	RepoID string `json:"repo_id,omitempty"`
	Repo   string `json:"repo"`
	Branch string `json:"branch,omitempty"`
	// Base is the commit its checkout started from.
	Base string `json:"base,omitempty"`
}

// SubjectRef names a subject by one of: a task (id or sid: its issue when it has one), an
// issue id, or a chat id (its issue, else its task).
type SubjectRef struct {
	Task  string
	Issue string
	Chat  string
}

// ReviewerKind is who gave a round's verdict.
type ReviewerKind string

const (
	ReviewerPerson ReviewerKind = "person"
	// ReviewerAgent: a cross-reviewer (autonomy.cross_review).
	ReviewerAgent ReviewerKind = "agent"
)

// Verdict is a round's outcome.
type Verdict string

const (
	// VerdictPending: an agent reviewer is still at work.
	VerdictPending          Verdict = "pending"
	VerdictApproved         Verdict = "approved"
	VerdictChangesRequested Verdict = "changes_requested"
	// VerdictFailed: the reviewer could not give one (it failed, or its chat is gone); the
	// run went on without review.
	VerdictFailed Verdict = "failed"
)

// Head is where one repo of the change was when a round reviewed it.
type Head struct {
	RepoID string `json:"repo_id"`
	Repo   string `json:"repo"`
	// Commit is the latest turn's snapshot (the working tree), Head its HEAD.
	Commit string `json:"commit"`
	Head   string `json:"head,omitempty"`
}

// Round is one verdict on a subject's work: rounds are numbered from 1 per subject, a
// person's and a cross-reviewer's alike.
type Round struct {
	ID          string      `json:"id"`
	SubjectKind SubjectKind `json:"subject_kind"`
	SubjectID   string      `json:"subject_id"`
	ProjectID   string      `json:"project_id,omitempty"`
	IssueID     string      `json:"issue_id,omitempty"`
	TaskID      string      `json:"task_id,omitempty"`
	// ChatID is the author's chat the round reviewed.
	ChatID   string       `json:"chat_id,omitempty"`
	Round    int          `json:"round"`
	Reviewer ReviewerKind `json:"reviewer"`
	// ReviewerChatID and ReviewerAgent are an agent reviewer's chat and agent.
	ReviewerChatID string `json:"reviewer_chat_id,omitempty"`
	ReviewerAgent  string `json:"reviewer_agent,omitempty"`
	// DecidedBy is the person who gave a person's verdict.
	DecidedBy string  `json:"decided_by,omitempty"`
	Verdict   Verdict `json:"verdict"`
	// Note is the verdict's text: a person's summary, a reviewer's requested changes.
	Note string `json:"note,omitempty"`
	// Heads are what the round reviewed: "what changed since the last verdict" starts
	// there.
	Heads []Head `json:"heads"`
	// GuideID is the Change Guide a cross-reviewer wrote with its verdict.
	GuideID string `json:"guide_id,omitempty"`
	// Comments counts the inline comments sent with it.
	Comments  int       `json:"comments"`
	CreatedAt time.Time `json:"created_at"`
	DecidedAt time.Time `json:"decided_at,omitzero"`

	// Digest and Summary are a cross-reviewed run's, kept to end the run after the verdict
	// (across a hub restart).
	Digest  *protocol.RunDigest `json:"-"`
	Summary string              `json:"-"`
}

// Decided reports whether the round has a verdict that reviewed the work.
func (r Round) Decided() bool {
	switch r.Verdict {
	case VerdictApproved, VerdictChangesRequested:
		return true
	case VerdictPending, VerdictFailed:
	}
	return false
}

// GuideState is where a Change Guide is.
type GuideState string

const (
	GuidePending GuideState = "pending"
	GuideReady   GuideState = "ready"
	GuideFailed  GuideState = "failed"
)

// GuideSource is what asked for a guide.
type GuideSource string

const (
	// GuideCrossReview: a cross-reviewer wrote it with its verdict.
	GuideCrossReview GuideSource = "cross_review"
	// GuideOnDemand: a person asked for one ("Generate guide"), cross-review or not.
	GuideOnDemand GuideSource = "on_demand"
)

// Ref is a place in the change a guide's section points at (Start, End: lines of the
// change's end; 0: the whole file).
type Ref struct {
	Repo  string `json:"repo"`
	Path  string `json:"path"`
	Start int    `json:"start"`
	End   int    `json:"end"`
}

// Section is one step of a guide's walk through the change.
type Section struct {
	Title     string `json:"title"`
	Rationale string `json:"rationale"`
	Refs      []Ref  `json:"refs"`
}

// Range is the part of one repo's change a guide explains.
type Range struct {
	RepoID string `json:"repo_id"`
	Repo   string `json:"repo"`
	From   string `json:"from"`
	To     string `json:"to"`
}

// Guide is a Change Guide: sections in the order a reader should walk the change.
type Guide struct {
	ID          string      `json:"id"`
	SubjectKind SubjectKind `json:"subject_kind"`
	SubjectID   string      `json:"subject_id"`
	ProjectID   string      `json:"project_id,omitempty"`
	// Round is the round it was written for (the next verdict's).
	Round          int         `json:"round"`
	Source         GuideSource `json:"source"`
	State          GuideState  `json:"state"`
	ReviewerChatID string      `json:"reviewer_chat_id,omitempty"`
	ReviewerAgent  string      `json:"reviewer_agent,omitempty"`
	Ranges         []Range     `json:"ranges"`
	// SinceVerdict: the ranges start at the last verdict's heads (round 2 and later).
	SinceVerdict bool   `json:"since_verdict"`
	Summary      string `json:"summary,omitempty"`
	// Sections are the walk; Structured is false when the reviewer gave no valid guide
	// block and Summary is its plain answer.
	Sections   []Section `json:"sections"`
	Structured bool      `json:"structured"`
	Error      string    `json:"error,omitempty"`
	CreatedAt  time.Time `json:"created_at"`
	FinishedAt time.Time `json:"finished_at,omitzero"`
}

// CommentStatus is where an inline comment is.
type CommentStatus string

const (
	// CommentOpen: written, not sent yet; the next Request changes carries it.
	CommentOpen CommentStatus = "open"
	// CommentSent: carried to the agent by round SentRound's Request changes.
	CommentSent CommentStatus = "sent"
	// CommentResolved: a person marked it done.
	CommentResolved CommentStatus = "resolved"
	// CommentOutdated: a later turn changed the lines it is on.
	CommentOutdated CommentStatus = "outdated"
)

// Side is which side of a diff a comment is on.
type Side string

const (
	// SideOld: lines of the diff's start (Commit is the start).
	SideOld Side = "old"
	// SideNew: lines of the diff's end (Commit is the end).
	SideNew Side = "new"
	// SideFile: the file as a whole (no lines).
	SideFile Side = "file"
)

// Comment is an inline comment on the change.
type Comment struct {
	ID          string      `json:"id"`
	SID         string      `json:"sid"`
	SubjectKind SubjectKind `json:"subject_kind"`
	SubjectID   string      `json:"subject_id"`
	ProjectID   string      `json:"project_id,omitempty"`
	RepoID      string      `json:"repo_id"`
	Repo        string      `json:"repo"`
	Path        string      `json:"path"`
	Side        Side        `json:"side"`
	LineStart   int         `json:"line_start"`
	LineEnd     int         `json:"line_end"`
	// Commit is the snapshot or commit of the comment's side; To the diff's end when it
	// was written.
	Commit    string        `json:"commit"`
	To        string        `json:"to"`
	Author    string        `json:"author"`
	Body      string        `json:"body"`
	Status    CommentStatus `json:"status"`
	SentRound int           `json:"sent_round,omitzero"`
	CreatedAt time.Time     `json:"created_at"`
	UpdatedAt time.Time     `json:"updated_at"`
}

// Seen is a file a person has seen: as long as the file's blob is Blob it stays seen.
// Commit is the snapshot (or commit) it was seen at: "diff since I last saw it" starts
// there.
type Seen struct {
	SubjectKind SubjectKind `json:"subject_kind"`
	SubjectID   string      `json:"subject_id"`
	ProjectID   string      `json:"project_id,omitempty"`
	Reviewer    string      `json:"reviewer"`
	RepoID      string      `json:"repo_id"`
	Path        string      `json:"path"`
	Blob        string      `json:"blob"`
	Commit      string      `json:"commit"`
	At          time.Time   `json:"at"`
}

// RoundDecided is published when a round gets its verdict (a person's, or an agent
// reviewer's, failed included).
type RoundDecided struct {
	SubjectKind SubjectKind  `json:"subject_kind"`
	SubjectID   string       `json:"subject_id"`
	ProjectID   string       `json:"project_id,omitempty"`
	IssueID     string       `json:"issue_id,omitempty"`
	TaskID      string       `json:"task_id,omitempty"`
	Round       int          `json:"round"`
	Reviewer    ReviewerKind `json:"reviewer"`
	Verdict     Verdict      `json:"verdict"`
	Heads       []Head       `json:"heads"`
	Comments    int          `json:"comments"`
	At          time.Time    `json:"at"`
}

func (RoundDecided) EventType() string { return "review.round_decided" }

// --- what the domain needs of others ---------------------------------------------------

// Work is what the domain needs of the legacy core's issues, tasks and chats.
type Work interface {
	// Subject resolves a review's subject (ErrNotFound).
	Subject(ctx context.Context, ref SubjectRef) (Subject, error)
}

// Snapshots is the snapshot domain's contract (satisfied by *snapshot.Service): a chat's
// turns, diffs and files, read from the hub's shadow repos.
type Snapshots interface {
	List(ctx context.Context, chatRef string) (snapshot.ChatView, error)
	Diff(ctx context.Context, req snapshot.DiffRequest) (snapshot.DiffView, error)
	File(ctx context.Context, req snapshot.DiffRequest, path, oldPath string) (snapshot.FileView, error)
}

// Shadows are the hub's shadow repos (quotes, patches and hunks are read there).
type Shadows interface {
	Shadow(ctx context.Context, repoID string) (string, error)
}

// ReviewerRequest is a reviewer chat to make for a subject.
type ReviewerRequest struct {
	Subject Subject
	// Title is the chat's title.
	Title string
}

// Reviewer is a reviewer chat the core made.
type Reviewer struct {
	ChatID string
	Agent  string
}

// ReviewerState is a reviewer chat's progress.
type ReviewerState struct {
	// Working: its turn is still running (or its machine has not reported its end).
	Working bool
	// Failed: its last turn failed.
	Failed bool
	// Reply is its answer to its prompt ("" none yet).
	Reply string
}

// Reviewers runs agent reviewers: chats on the author's machine, on a different agent (or
// model) when one is available, in their lowest-risk (read-only) mode.
type Reviewers interface {
	// Create makes a subject's reviewer chat without prompting it (ErrUnavailable when no
	// reviewer can run now).
	Create(ctx context.Context, req ReviewerRequest) (Reviewer, error)
	// Send prompts the reviewer.
	Send(ctx context.Context, chatID, prompt string) error
	// State is the reviewer's progress (ErrNotFound: the chat is gone).
	State(ctx context.Context, chatID string) (ReviewerState, error)
	// Close ends the reviewer's engine.
	Close(ctx context.Context, chatID string)
}

// Run is a cross-reviewed issue run, as the core handed it over.
type Run struct {
	IssueID      string
	AuthorChatID string
	TaskID       string
	Digest       *protocol.RunDigest
	Summary      string
}

// Runs is what a cross-review's verdict does to the issue's run (the legacy core's issue
// lifecycle).
type Runs interface {
	// Complete ends the run as reviewed (or not reviewable): the issue goes to review.
	Complete(ctx context.Context, run Run)
	// Escalate ends the run with the retries spent: the issue goes to awaiting_decision.
	Escalate(ctx context.Context, run Run)
	// SendTurn sends text to the issue's chat as its next turn.
	SendTurn(ctx context.Context, issueID, text string) error
	// Comment adds a comment by author to the issue.
	Comment(ctx context.Context, issueID, author, body string)
	// RetryLimit is the issue's autonomy retry limit.
	RetryLimit(ctx context.Context, issueID string) int
}

// ChangesVia is how requested changes reached the agent.
type ChangesVia string

const (
	// ViaTurn: the next turn of the work's chat (resumed when it was dormant).
	ViaTurn ChangesVia = "turn"
	// ViaSteer: typed into the terminal session while it still ran.
	ViaSteer ChangesVia = "steered"
	// ViaFollowUp: a new terminal session in the same checkout (a terminal session's task
	// that has ended).
	ViaFollowUp ChangesVia = "follow_up"
)

// Decision is a person's verdict as the core carries it out.
type Decision struct {
	TaskID  string
	Verdict Verdict
	// Text is what the agent gets for changes requested (the compiled Request changes);
	// the approval's comment for approved.
	Text string
	// Note is the person's own summary (the delivery record's note).
	Note string
}

// Outcome is what the core did with a decision.
type Outcome struct {
	// Via is how changes reached the agent ("" for an approval, or when they did not).
	Via             ChangesVia
	FollowUpTaskID  string
	FollowUpTaskSID string
	// Record is the core's delivery record of the task, shown as it is (its delivery mode,
	// status, PR).
	Record any
}

// Delivery carries out a person's verdict: approval delivers the work by the repo's
// delivery mode; changes requested hand the text to the agent.
type Delivery interface {
	Decide(ctx context.Context, d Decision) (Outcome, error)
}

// CIState is a commit's CI, summarized.
type CIState string

const (
	CINone    CIState = "none"
	CIPending CIState = "pending"
	CIPassed  CIState = "passed"
	CIFailed  CIState = "failed"
)

// PipelineCI is Syre's pipeline run at a branch head.
type PipelineCI struct {
	RunID  string  `json:"run_id"`
	RunSID string  `json:"run_sid"`
	State  CIState `json:"state"`
	// Detail is the run's own state (queued, running, passed, failed, error, ...) and its
	// error.
	Detail string `json:"detail,omitempty"`
}

// ExternalCI is a commit's external CI (the forge's checks).
type ExternalCI struct {
	State   CIState `json:"state"`
	Summary string  `json:"summary,omitempty"`
	URL     string  `json:"url,omitempty"`
}

// CI reads a commit's CI.
type CI interface {
	// PipelineRun is the latest pipeline run of repoID at sha (on branch); nil when none.
	PipelineRun(ctx context.Context, repoID, branch, sha string) (*PipelineCI, error)
	// External is the commit's external CI; nil when the repo has no external remote.
	External(ctx context.Context, repoID, sha string) (*ExternalCI, error)
}

// Updates tells browsers about the domain's records (fleet.update).
type Updates interface {
	Broadcast(kind protocol.FleetKind, item any)
}
