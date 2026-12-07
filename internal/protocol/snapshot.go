package protocol

import "time"

// Turn snapshots and the hub's shadow store (docs/design/snapshots.md).
//
// syred snapshots each checkout a chat works in as a turn starts and ends (refs
// refs/syre/turns/<chat sid>/<seq>/<repo>/before|after in the checkout's repository) and
// tells the hub with snapshot.turn (spooled). The hub then pulls the objects into its
// shadow repo of the repo:
//
//  1. snapshot.pull (hub → syred): bundle these refs, without what the shadow repo has.
//  2. syred writes the bundle, puts it into the hub's blob store over its link
//     (blob.put, scoped to the pull id) and answers snapshot.pushed with its digest, or
//     none when the hub has everything.
//  3. The hub fetches the bundle into the shadow repo, records the turn and answers
//     snapshot.stored: syred drops its refs of that turn.
//
// The hub asks again for every turn still waiting whenever the machine is current on a
// new link, so a pull lost to a dropped link or a sleeping hub is redone; a turn already
// stored is answered at once. snapshot.restore goes the other way: the hub puts a bundle
// of a stored snapshot into its blob store and the machine checks it out (a fork's, a
// migration's or a machine switch's checkout), reverts a chat's checkout to it, or removes
// checkouts a restore made. snapshot.capture asks a machine for a snapshot of checkouts
// now, outside any turn (a migration's, a machine switch's), bundled into the hub's blob
// store like a pull's.
const (
	MsgSnapshotTurn     = "snapshot.turn"
	MsgSnapshotPull     = "snapshot.pull"
	MsgSnapshotPushed   = "snapshot.pushed"
	MsgSnapshotStored   = "snapshot.stored"
	MsgSnapshotReap     = "snapshot.reap"
	MsgSnapshotRestore  = "snapshot.restore"
	MsgSnapshotRestored = "snapshot.restored"
	MsgSnapshotCapture  = "snapshot.capture"
	MsgSnapshotCaptured = "snapshot.captured"
)

// TurnSnapshotSpec is what a chat's turns snapshot (AgentChatOpen.Snapshots): its sid
// (the refs' namespace) and its repos. A chat whose open carries none takes no snapshots.
type TurnSnapshotSpec struct {
	ChatSID string         `json:"chat_sid"`
	Repos   []SnapshotRepo `json:"repos"`
}

// SnapshotRepo is one repo a chat's turns snapshot. Dir "" is the chat's managed worktree
// of the repo (TaskWorktree.RepoName equals Repo); else it is a checkout of a person's own
// (a direct chat in a repo that opted in) or one the hub restored (a fork).
type SnapshotRepo struct {
	RepoID string `json:"repo_id"`
	Repo   string `json:"repo"`
	Dir    string `json:"dir,omitempty"`
}

// TurnSnapshot (snapshot.turn, syred → hub, spooled final_status) is one turn's
// snapshots: one entry per repo of the spec.
type TurnSnapshot struct {
	ChatID  string             `json:"chat_id"`
	ChatSID string             `json:"chat_sid"`
	TurnID  string             `json:"turn_id"`
	Seq     int                `json:"seq"`
	Repos   []RepoTurnSnapshot `json:"repos"`
	At      time.Time          `json:"at"`
}

// RepoTurnSnapshot is a turn's snapshots of one repo. Before and After are commits ("":
// none was taken, Error says why); BeforeHead and AfterHead are HEAD then. Checkout is the
// repository holding the objects (the clone a worktree belongs to); Base is the commit
// the worktree started from ("" for a checkout of a person's own).
type RepoTurnSnapshot struct {
	RepoID     string         `json:"repo_id"`
	Repo       string         `json:"repo"`
	Checkout   string         `json:"checkout"`
	Worktree   string         `json:"worktree"`
	Base       string         `json:"base,omitempty"`
	BeforeRef  string         `json:"before_ref,omitempty"`
	Before     string         `json:"before,omitempty"`
	BeforeHead string         `json:"before_head,omitempty"`
	AfterRef   string         `json:"after_ref,omitempty"`
	After      string         `json:"after,omitempty"`
	AfterHead  string         `json:"after_head,omitempty"`
	Skipped    []SnapshotSkip `json:"skipped,omitempty"`
	Error      string         `json:"error,omitempty"`
}

// SnapshotSkipReason is why a changed file is not in a snapshot.
type SnapshotSkipReason string

const (
	SnapshotSkipFileTooLarge SnapshotSkipReason = "file_too_large"
	SnapshotSkipTurnTooLarge SnapshotSkipReason = "turn_too_large"
)

// SnapshotSkip is a changed file a snapshot left out.
type SnapshotSkip struct {
	Path   string             `json:"path"`
	Size   int64              `json:"size"`
	Reason SnapshotSkipReason `json:"reason"`
}

// SnapshotPull (snapshot.pull, hub → syred) asks for a bundle of Refs in the repository
// Checkout without what is reachable from Have (commits the shadow repo has). PullID
// scopes the bundle's upload.
//
// Commits are commits to send too (a delivered merge, for the provenance domain): syred
// names each refs/syre/fetch/<pull id>/<commit> for the bundle and drops those refs once
// it is written. A commit the checkout lacks is first fetched with Branch from its
// remote (a merge a forge made); one still missing makes the answer Gone.
type SnapshotPull struct {
	PullID   string   `json:"pull_id"`
	Checkout string   `json:"checkout"`
	Refs     []string `json:"refs"`
	Have     []string `json:"have,omitempty"`
	Commits  []string `json:"commits,omitempty"`
	Branch   string   `json:"branch,omitempty"`
}

// SnapshotFetchRefPrefix is where a pull's Commits are named, in the checkout's bundle and
// in the shadow repo until the hub points what it asked for at them.
func SnapshotFetchRefPrefix(pullID string) string { return "refs/syre/fetch/" + pullID + "/" }

// SnapshotPlaceRefPrefix is where a restore's bundle names what it carries
// (refs/syre/place/<op id>/<repo>), in the hub's shadow repo while it is written and in
// the machine's repository until the restore ends.
func SnapshotPlaceRefPrefix(opID string) string { return "refs/syre/place/" + opID + "/" }

// SnapshotBundle is a bundle in the hub's blob store.
type SnapshotBundle struct {
	Digest string `json:"digest"`
	Size   int64  `json:"size"`
}

// SnapshotPushed (snapshot.pushed, syred → hub, not spooled: the hub asks again on the
// next link) answers a pull: the bundle, or none when the hub has everything already.
// Gone: the refs are not in the repository (nothing will ever come).
type SnapshotPushed struct {
	PullID string          `json:"pull_id"`
	Bundle *SnapshotBundle `json:"bundle,omitzero"`
	Gone   bool            `json:"gone,omitzero"`
	Error  string          `json:"error,omitempty"`
}

// SnapshotStored (snapshot.stored, hub → syred) says a turn's snapshots of one repo are in
// the hub's shadow repo: syred deletes its refs of that turn in Checkout.
type SnapshotStored struct {
	ChatSID  string `json:"chat_sid"`
	Seq      int    `json:"seq"`
	Repo     string `json:"repo"`
	Checkout string `json:"checkout"`
}

// SnapshotReap (snapshot.reap, hub → syred) deletes every turn ref of a deleted chat in
// these repositories.
type SnapshotReap struct {
	ChatSID   string   `json:"chat_sid"`
	Checkouts []string `json:"checkouts"`
}

// SnapshotRestoreMode is what a restore does with a snapshot.
type SnapshotRestoreMode string

const (
	// SnapshotRestoreCheckout: a checkout of the snapshot under the workdir root at
	// .syre/checkouts/<Dir>/<repo>, on the repo's Branch at the snapshot's HEAD, with its
	// uncommitted work uncommitted again (a fork's, a migration's, a machine switch's). A
	// checkout Syre made of the same repository already there is reused: what it had
	// uncommitted is stashed first. Every repo's checkout is made, or none.
	SnapshotRestoreCheckout SnapshotRestoreMode = "checkout"
	// SnapshotRestoreRevert: the chat's own checkout goes back to the snapshot
	// (gitutil.RevertToSnapshot, refused for a merged branch).
	SnapshotRestoreRevert SnapshotRestoreMode = "revert"
	// SnapshotRestoreRemove: the checkouts a restore made (each repo's Worktree, only in
	// the machine's layout) are removed: a later step of a migration or a switch failed.
	SnapshotRestoreRemove SnapshotRestoreMode = "remove"
)

// SnapshotRestore (snapshot.restore, hub → syred) restores snapshots. OpID scopes the
// bundles' downloads and names the answer. Dir names a checkout's folder (mode
// checkout): .syre/checkouts/<Dir>/<repo>.
type SnapshotRestore struct {
	OpID  string                `json:"op_id"`
	Mode  SnapshotRestoreMode   `json:"mode"`
	Dir   string                `json:"dir,omitempty"`
	Repos []SnapshotRestoreRepo `json:"repos"`
}

// SnapshotRestoreRepo is one repo of a restore: the snapshot commit Target, the bundle
// carrying it (nil: the machine should have it), and where it goes. A checkout takes the
// repo's history from Source (the machine's checkout of the repo, else a clone of its
// remote, else an empty repository) and is on Branch; a revert reverts Worktree; a removal
// removes Worktree.
type SnapshotRestoreRepo struct {
	RepoID   string           `json:"repo_id"`
	Repo     string           `json:"repo"`
	Target   string           `json:"target,omitempty"`
	Branch   string           `json:"branch,omitempty"`
	Bundle   *SnapshotBundle  `json:"bundle,omitzero"`
	Source   *TaskRepoBinding `json:"source,omitzero"`
	Worktree string           `json:"worktree,omitempty"`
}

// SnapshotRestored (snapshot.restored, syred → hub, not spooled) is how a restore ended,
// per repo.
type SnapshotRestored struct {
	OpID  string                 `json:"op_id"`
	Repos []SnapshotRestoredRepo `json:"repos"`
}

// SnapshotRestoredRepo is one repo of a restore: the checkout's path, or the error.
// Missing: the machine lacks a commit the bundle assumes (the hub sends a full one).
// Aborted: not restored because another repo of the restore failed. Reused: the checkout
// was there already (Stashed names the stash holding what it had uncommitted). Source is
// the repository on the machine a checkout was cloned from.
type SnapshotRestoredRepo struct {
	Repo    string `json:"repo"`
	Path    string `json:"path,omitempty"`
	Source  string `json:"source,omitempty"`
	Error   string `json:"error,omitempty"`
	Missing bool   `json:"missing,omitzero"`
	Aborted bool   `json:"aborted,omitzero"`
	Reused  bool   `json:"reused,omitzero"`
	Stashed string `json:"stashed,omitempty"`
}

// SnapshotCapture (snapshot.capture, hub → syred) asks for a snapshot of each repo's
// checkout now (gitutil.CreateWorktreeSnapshot, kind capture) and a bundle of it in the
// hub's blob store (blob.put scoped to OpID), without what Have reaches. The machine's
// refs of the capture are dropped once the bundle is written.
type SnapshotCapture struct {
	OpID  string                `json:"op_id"`
	Repos []SnapshotCaptureRepo `json:"repos"`
}

// SnapshotCaptureRepo is one checkout to capture: Dir on the machine, Have the commits the
// hub's shadow repo has.
type SnapshotCaptureRepo struct {
	Repo string   `json:"repo"`
	Dir  string   `json:"dir"`
	Have []string `json:"have,omitempty"`
}

// SnapshotCaptured (snapshot.captured, syred → hub, not spooled) answers a capture.
type SnapshotCaptured struct {
	OpID  string                 `json:"op_id"`
	Repos []SnapshotCapturedRepo `json:"repos"`
}

// SnapshotCapturedRepo is one repo's capture: the snapshot Commit (HEAD itself when the
// checkout is clean), HEAD, the branch checked out ("" detached), the bundle (nil: the
// hub has everything), the files the snapshot left out, or the error.
type SnapshotCapturedRepo struct {
	Repo    string          `json:"repo"`
	Commit  string          `json:"commit,omitempty"`
	Head    string          `json:"head,omitempty"`
	Branch  string          `json:"branch,omitempty"`
	Bundle  *SnapshotBundle `json:"bundle,omitzero"`
	Skipped []SnapshotSkip  `json:"skipped,omitempty"`
	Error   string          `json:"error,omitempty"`
}
