// Package provenance is the provenance domain, Agent Blame (docs/design/provenance.md):
// from any line of a repo back to the issue, the chat and the turn that wrote it, with
// the issue's summary and its pinned decisions as they were when the work landed.
//
// When delivery lands a merge (events.MergeLanded) the domain computes the delivered
// patch on the hub, against the repo's shadow repo (the snapshot domain's; a commit the
// shadow repo lacks is fetched from the machine through the snapshot pull path), and
// attributes each added line to the last turn whose snapshots wrote it: the work's turn
// snapshots are chained into commits and git blame follows the lines through them. Each
// run of lines one turn wrote is a hunk, stored with per-line fingerprints of its
// normalized text and a hash, in the domain's own tables, which no compaction touches.
//
// A lookup blames the line on the shadow repo (exact: the commit is a merge the domain
// recorded), reads the commit's Syre-Issue and Syre-Chat trailers (trailer), or matches
// the line and the lines around it against the stored fingerprints, newest first
// (fingerprint: what survives a squash or rebase outside Syre). The confidence is always
// said; a fingerprint match is never presented as certain.
package provenance

import (
	"context"
	"time"

	"github.com/BryanSant/syre/internal/hubapi"
	"github.com/BryanSant/syre/internal/snapshot"
)

// Errors of the Service; wrapped with what was wrong.
var (
	ErrNotFound = hubapi.NewError(hubapi.NotFound, "not found")
	ErrInvalid  = hubapi.NewError(hubapi.Invalid, "invalid")
	// ErrConflict: the request does not fit what the hub has (no shadow repos, a commit
	// it lacks).
	ErrConflict = hubapi.NewError(hubapi.Conflict, "conflict")
)

// Trailer keys Syre's direct merges and auto-commits carry (unless the repo opted out).
const (
	TrailerIssue = "Syre-Issue"
	TrailerChat  = "Syre-Chat"
)

// Confidence is how a lookup knows who wrote a line.
type Confidence string

const (
	// ConfidenceExact: git blame names a merge commit the domain recorded.
	ConfidenceExact Confidence = "exact"
	// ConfidenceTrailer: git blame names a commit whose Syre-Issue / Syre-Chat trailers
	// name recorded work (a rebased or amended copy of Syre's commit).
	ConfidenceTrailer Confidence = "trailer"
	// ConfidenceFingerprint: the line and the lines around it match a recorded hunk's
	// fingerprints (a squash or rebase outside Syre). Probable, not certain.
	ConfidenceFingerprint Confidence = "fingerprint"
	// ConfidenceNone: nothing recorded explains the line.
	ConfidenceNone Confidence = "none"
)

// MergeState is where the recording of a landed merge is.
type MergeState string

const (
	// MergePending: landed; its hunks are not computed yet (the commit is being fetched,
	// or the work's last turn is not in the shadow repo yet).
	MergePending MergeState = "pending"
	// MergeRecorded: its hunks are stored.
	MergeRecorded MergeState = "recorded"
	// MergeFailed: it could not be computed (Error says why); the merge's facts stay.
	MergeFailed MergeState = "failed"
)

// Source is what a recorded merge's hunks were computed from.
type Source string

const (
	// SourceCommit: the delivered commit, in the shadow repo (line numbers are its).
	SourceCommit Source = "commit"
	// SourceSnapshots: the commit could not be had; the work's base to its last turn's
	// snapshot (line numbers are the snapshot's).
	SourceSnapshots Source = "snapshots"
	// SourceNone: neither (no commit, no snapshots); the merge's facts only.
	SourceNone Source = "none"
)

// Decision is one of the issue's pinned decisions (decision comments not superseded) when
// the work landed.
type Decision struct {
	ID     string    `json:"id"`
	Author string    `json:"author"`
	Body   string    `json:"body"`
	At     time.Time `json:"at"`
}

// CommentStatus is where one of the work's review comments was when the work landed.
type CommentStatus string

const (
	// CommentSent: a Request changes carried it to the agent (Round).
	CommentSent CommentStatus = "sent"
	// CommentOutdated: sent, then a later turn changed the lines it is on.
	CommentOutdated CommentStatus = "outdated"
	// CommentResolved: a person marked it done.
	CommentResolved CommentStatus = "resolved"
)

// CommentSide is the side of the diff a review comment was written on.
type CommentSide string

const (
	// SideOld: lines of the diff's start.
	SideOld CommentSide = "old"
	// SideNew: lines of the diff's end.
	SideNew CommentSide = "new"
	// SideFile: the file as a whole.
	SideFile CommentSide = "file"
)

// CommentAnchor is how a lookup ties a review comment to the blamed line.
type CommentAnchor string

const (
	// AnchorLine: the comment's lines hold the blamed line.
	AnchorLine CommentAnchor = "line"
	// AnchorHunk: the comment's lines overlap the hunk the blamed line is in.
	AnchorHunk CommentAnchor = "hunk"
	// AnchorFile: a comment on the blamed line's file as a whole.
	AnchorFile CommentAnchor = "file"
)

// ReviewComment is one of the work's review comments, as it was when the work landed: the
// review domain's inline comment, kept with the merge after the review is gone.
type ReviewComment struct {
	ID     string      `json:"id"`
	SID    string      `json:"sid,omitempty"`
	RepoID string      `json:"-"`
	Path   string      `json:"path"`
	Side   CommentSide `json:"side"`
	// LineStart and LineEnd are the lines it was written on, of Commit (none for a file
	// comment).
	LineStart int    `json:"line_start,omitzero"`
	LineEnd   int    `json:"line_end,omitzero"`
	Commit    string `json:"commit,omitempty"`
	// Start and End are those lines in the merge's To, where its hunks' lines are (0: not
	// there, or not computed).
	Start  int    `json:"start,omitzero"`
	End    int    `json:"end,omitzero"`
	Author string `json:"author"`
	// Body is the start of the comment's text.
	Body string `json:"body"`
	// Round is the review round whose Request changes carried it (0: never sent).
	Round  int           `json:"round,omitzero"`
	Status CommentStatus `json:"status"`
	At     time.Time     `json:"at"`
	// Anchor is how a lookup tied it to the blamed line (lookups only).
	Anchor CommentAnchor `json:"anchor,omitempty"`
}

// Merge is a landed merge the domain records: who delivered what, as it was then.
type Merge struct {
	ID        string `json:"id"`
	EventID   int64  `json:"-"`
	RepoID    string `json:"repo_id"`
	ProjectID string `json:"project_id,omitempty"`
	// Commit is the merged commit ("": the forge did not say); Branch where it landed.
	Commit     string `json:"commit,omitempty"`
	Branch     string `json:"branch,omitempty"`
	IssueID    string `json:"issue_id,omitempty"`
	IssueSID   string `json:"issue_sid,omitempty"`
	IssueTitle string `json:"issue_title,omitempty"`
	TaskID     string `json:"task_id,omitempty"`
	TaskSID    string `json:"task_sid,omitempty"`
	// ChatID is the chat that did the work last (its agent and model); Chats every chat
	// that did it, oldest first.
	ChatID  string   `json:"chat_id,omitempty"`
	ChatSID string   `json:"chat_sid,omitempty"`
	Chats   []string `json:"-"`
	Agent   string   `json:"agent,omitempty"`
	Model   string   `json:"model,omitempty"`
	// Summary is the issue's resolution (else the task's summary) when it landed.
	Summary   string     `json:"summary,omitempty"`
	Decisions []Decision `json:"decisions"`
	// Comments are the work's review comments of the repo (sent, outdated or resolved)
	// when it landed: stored beside the merge, returned by lookups of the lines they are on.
	Comments []ReviewComment `json:"-"`
	// MachineID is where the work ran (where a missing commit is fetched from).
	MachineID string     `json:"-"`
	State     MergeState `json:"state"`
	Source    Source     `json:"source,omitempty"`
	// From and To are the delivered range the hunks were computed on.
	From       string    `json:"from,omitempty"`
	To         string    `json:"to,omitempty"`
	Error      string    `json:"error,omitempty"`
	MergedAt   time.Time `json:"merged_at"`
	RecordedAt time.Time `json:"recorded_at,omitzero"`
}

// Hunk is a run of lines one merge added to a file that one turn wrote (Seq 0: no turn's:
// a change between turns, or the merge's own).
type Hunk struct {
	ID      int64  `json:"id"`
	MergeID string `json:"merge_id"`
	RepoID  string `json:"-"`
	Path    string `json:"path"`
	// Start and Count are the lines in the merge's To.
	Start   int    `json:"start"`
	Count   int    `json:"count"`
	ChatID  string `json:"chat_id,omitempty"`
	ChatSID string `json:"chat_sid,omitempty"`
	Seq     int    `json:"seq,omitempty"`
	TurnID  string `json:"turn_id,omitempty"`
	Agent   string `json:"agent,omitempty"`
	Model   string `json:"model,omitempty"`
	// Prompt is the start of the turn's user prompt.
	Prompt string `json:"prompt,omitempty"`
	// Hash is the hunk's hash (its normalized lines); Lines the per-line fingerprints,
	// Before and After those of up to three lines around it ("" for a trivial line).
	Hash     string    `json:"hash"`
	Lines    []string  `json:"-"`
	Before   []string  `json:"-"`
	After    []string  `json:"-"`
	MergedAt time.Time `json:"-"`
}

// Covers reports whether the hunk holds line.
func (h Hunk) Covers(line int) bool { return line >= h.Start && line < h.Start+h.Count }

// RepoSettings are a repo's provenance settings (a person's).
type RepoSettings struct {
	RepoID string `json:"repo_id"`
	// Trailers: Syre's direct merges and auto-commits carry Syre-Issue and Syre-Chat
	// trailers. On by default.
	Trailers bool `json:"trailers"`
}

// --- what the domain needs of others ---------------------------------------------------

// Shadows are the hub's shadow repos (the git host's bare-repo machinery).
type Shadows interface {
	Shadow(ctx context.Context, repoID string) (string, error)
}

// Snapshots is the snapshot domain's contract (satisfied by *snapshot.Service): a chat's
// turns, and commits brought into a shadow repo through the machine's pull path.
type Snapshots interface {
	List(ctx context.Context, chatRef string) (snapshot.ChatView, error)
	FetchCommits(ctx context.Context, f snapshot.CommitFetch) error
}

// Work is what a landed merge delivered, as the legacy core has it.
type Work struct {
	ProjectID  string
	IssueID    string
	IssueSID   string
	IssueTitle string
	TaskID     string
	TaskSID    string
	// MachineID is where the task ran.
	MachineID string
	// Chats are the chats that did the work, oldest first (an issue's author chats, a
	// task's own chat).
	Chats     []string
	Summary   string
	Decisions []Decision
}

// Issues is what the domain needs of the legacy core's issues and tasks.
type Issues interface {
	// Work is what the task (else the issue) delivered (ErrNotFound: neither is known).
	Work(ctx context.Context, taskID, issueID string) (Work, error)
}

// ChatInfo is a chat as the legacy core has it.
type ChatInfo struct {
	ID    string
	SID   string
	Agent string
	Model string
}

// Chats is what the domain needs of the legacy core's chats.
type Chats interface {
	// Chat finds a chat by id or sid (ErrNotFound).
	Chat(ctx context.Context, ref string) (ChatInfo, error)
	// Prompts are each turn's first user prompt, by turn id.
	Prompts(ctx context.Context, chatID string) (map[string]string, error)
}

// Reviews is what the domain needs of the review domain.
type Reviews interface {
	// Comments are the review comments of the work a task (else an issue) delivered that
	// reached the agent or a person settled (sent, outdated, resolved), oldest first.
	Comments(ctx context.Context, taskID, issueID string) ([]ReviewComment, error)
}

// Repo is a repo as the legacy core has it.
type Repo struct {
	ID   string
	Name string
}

// Repos is what the domain needs of the legacy core's repos.
type Repos interface {
	// Repo finds a repo by id or sid (ErrNotFound).
	Repo(ctx context.Context, ref string) (Repo, error)
}
