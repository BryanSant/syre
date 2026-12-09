// Package snapshot is the snapshot domain (docs/design/snapshots.md): chat turns'
// snapshots of the checkouts they work in, kept in the hub's shadow repo of each repo so
// that diffs, forks and reverts work while the machine is asleep. syred snapshots each
// checkout as a turn starts and ends (internal/worker/chat, internal/worker/snapshot)
// and spools the turn's record here; the domain pulls the turn's objects over the
// machine's link (a bundle through the blob store) into the shadow repo, records the
// turn's rows (its own schema file, exempt from event compaction) and publishes
// TurnSnapshotted. Its REST routes (snapshothttp) list a chat's turns, diff any two
// snapshots or commits, read a file at either side, fork a chat from a turn onto a
// machine, and revert a chat's checkout to a turn.
package snapshot

import (
	"context"
	"time"

	"github.com/BryanSant/syre/internal/gitutil"
	"github.com/BryanSant/syre/internal/hubapi"
	"github.com/BryanSant/syre/internal/protocol"
)

// Errors of the Service; wrapped with what was wrong.
var (
	ErrNotFound = hubapi.NewError(hubapi.NotFound, "not found")
	ErrInvalid  = hubapi.NewError(hubapi.Invalid, "invalid")
	// ErrConflict: the request does not fit the chat's state now (a turn runs, a turn's
	// snapshots are not stored yet, the machine is offline).
	ErrConflict = hubapi.NewError(hubapi.Conflict, "conflict")
)

// State is where one turn's snapshots of one repo are.
type State string

const (
	// StatePending: recorded on the machine; the hub has not pulled its objects yet.
	StatePending State = "pending"
	// StateStored: in the hub's shadow repo.
	StateStored State = "stored"
	// StateFailed: the objects can no longer be pulled (Error says why).
	StateFailed State = "failed"
	// StateNone: the turn took no snapshot of the repo (it ran out of its time budget, or
	// failed; Error says why).
	StateNone State = "none"
)

// Snapshot is one turn's snapshots of one repo.
type Snapshot struct {
	ID        string
	ChatID    string
	ChatSID   string
	TurnID    string
	Seq       int
	RepoID    string
	Repo      string
	MachineID string
	// Source is the repository on the machine holding the objects; Checkout the
	// checkout the turn worked in.
	Source   string
	Checkout string
	// Base is the commit the checkout started from; Before and After the turn's snapshot
	// commits, BeforeHead and AfterHead HEAD then.
	Base       string
	Before     string
	BeforeHead string
	After      string
	AfterHead  string
	State      State
	Error      string
	// Stats and Files are what the turn changed (Before..After), once stored.
	Stats   gitutil.DiffStats
	Files   []gitutil.FileChange
	Skipped []protocol.SnapshotSkip
	// PullID is the pull last asked of the machine, Bundle the digest it sent.
	PullID    string
	Bundle    string
	CreatedAt time.Time
	StoredAt  time.Time
}

// Refs are the turn's refs, in the checkout's repository and in the shadow repo.
func (s Snapshot) Refs() (before, after string) {
	seg := gitutil.RefSegmentFor(s.Repo)
	before, _ = gitutil.TurnRef(s.ChatSID, s.Seq, seg, gitutil.SnapshotTurnBefore) //nolint:errcheck // checked when recorded
	after, _ = gitutil.TurnRef(s.ChatSID, s.Seq, seg, gitutil.SnapshotTurnAfter)   //nolint:errcheck // checked when recorded
	return before, after
}

// Chat is a chat as the domain records it: the turn counter its snapshots are named by,
// the checkouts Syre restored for it (a fork's, a machine switch's: what its turns
// snapshot when it has no managed checkouts), and when its issue's work landed (the
// retention clock).
type Chat struct {
	ID          string
	SID         string
	ProjectID   string
	IssueID     string
	MachineID   string
	NextSeq     int
	Checkouts   []protocol.SnapshotRepo
	DeliveredAt time.Time
	CreatedAt   time.Time
}

// Fork is a chat forked from another's turn (its restored checkouts are the chat's
// Checkouts; its first prompt's raw-tail history is a preamble, PutPreamble).
type Fork struct {
	ChatID     string
	FromChatID string
	FromSeq    int
	MachineID  string
	// Native: the fork took the agent's own session (no preamble).
	Native    bool
	CreatedAt time.Time
}

// RepoSettings are a repo's snapshot settings (a person's).
type RepoSettings struct {
	RepoID string `json:"repo_id"`
	// Direct: snapshot chats in people's own checkouts of the repo (direct chats; observed
	// sessions) too, not only Syre's managed checkouts. Off by default.
	Direct bool `json:"direct"`
}

// TurnSnapshotted is published once a turn's snapshots of a repo are in the shadow repo.
type TurnSnapshotted struct {
	ChatID     string            `json:"chat_id"`
	ChatSID    string            `json:"chat_sid"`
	IssueID    string            `json:"issue_id,omitempty"`
	TurnID     string            `json:"turn_id"`
	Seq        int               `json:"seq"`
	RepoID     string            `json:"repo_id"`
	Repo       string            `json:"repo"`
	MachineID  string            `json:"machine_id"`
	Base       string            `json:"base,omitempty"`
	Before     string            `json:"before,omitempty"`
	BeforeHead string            `json:"before_head,omitempty"`
	After      string            `json:"after,omitempty"`
	AfterHead  string            `json:"after_head,omitempty"`
	Stats      gitutil.DiffStats `json:"stats"`
	At         time.Time         `json:"at"`
}

func (TurnSnapshotted) EventType() string { return "snapshot.turn_snapshotted" }

// --- what the domain needs of others ---------------------------------------------------

// Shadows are the hub's shadow repos (the git host's bare-repo machinery).
type Shadows interface {
	// Shadow is repoID's shadow repo, made on first use.
	Shadow(ctx context.Context, repoID string) (string, error)
	DeleteShadow(ctx context.Context, repoID string) error
	// GCShadow drops the objects no ref reaches any more.
	GCShadow(ctx context.Context, repoID string) error
}

// ChatInfo is a chat as the legacy core has it.
type ChatInfo struct {
	ID        string
	SID       string
	Title     string
	ProjectID string
	IssueID   string
	MachineID string
	// Busy: a turn runs (or a decision waits); NativeFork: its agent account can fork its
	// session (claude --fork-session, codex thread/fork, ACP session/fork) and it has one.
	Busy       bool
	NativeFork bool
}

// TranscriptEntry is one entry of a chat's conversation (the legacy core's chat events).
type TranscriptEntry struct {
	TurnID string
	Kind   TranscriptKind
	Text   string
	At     time.Time
}

// TranscriptKind is what a transcript entry is.
type TranscriptKind string

const (
	TranscriptUser      TranscriptKind = "user"
	TranscriptAssistant TranscriptKind = "assistant"
	// TranscriptTool: a tool call (Text is its title and the files it touched).
	TranscriptTool TranscriptKind = "tool"
	TranscriptNote TranscriptKind = "note"
)

// NewChat is a fork's chat as the domain asks the core to create it.
type NewChat struct {
	From      ChatInfo
	MachineID string
	Cwd       string
	Title     string
	// Native: the new chat forks the agent session of From (it must run on From's
	// machine and account).
	Native bool
}

// Chats is what the domain needs of the legacy core's chats.
type Chats interface {
	// Chat finds a chat by id or sid (ErrNotFound).
	Chat(ctx context.Context, ref string) (ChatInfo, error)
	// Transcript is the chat's conversation, oldest first.
	Transcript(ctx context.Context, chatID string) ([]TranscriptEntry, error)
	// Create makes a fork's chat, idle, in Cwd on the machine.
	Create(ctx context.Context, c NewChat) (ChatInfo, error)
}

// Repos is what the domain needs of the legacy core's repos.
type Repos interface {
	// Source is where a machine gets repoID's history for a new checkout: its checkout
	// of the repo, else its remote (a hosted repo's URL on the hub as that machine
	// reaches it).
	Source(ctx context.Context, repoID, machineID string) (protocol.TaskRepoBinding, error)
	// Machine finds a machine by id, sid or name (ErrNotFound).
	Machine(ctx context.Context, ref string) (string, error)
	// RepoID finds a repo by id or sid (ErrNotFound).
	RepoID(ctx context.Context, ref string) (string, error)
}

// Updates tells browsers about the domain's records (fleet.update).
type Updates interface {
	Broadcast(kind protocol.FleetKind, item any)
}
