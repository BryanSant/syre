package protocol

// Task migration (SYR-M7HZ5): the hub stops a task on machine A, moves its repo state
// to machine B over the transfer channel (Hub.MoveRepoState) and starts it again on B.
// Besides the transfer messages it uses three of its own:
//
//  1. migrate.inspect (hub → A): what the task's work tree holds: the repo, its branch
//     and head, its remote, and the files changed since the task's base commit.
//  2. migrate.checkout (hub → B): a checkout of that repo on B: the one the hub names,
//     else a clone of A's remote, else a new empty repository (no shared remote).
//  3. migrate.apply (hub → B), after the bundle and the tarball arrived: bring the
//     commits into B's checkout, put the branch on them, add a worktree and restore the
//     uncommitted files into it. The staged data is removed afterwards.
const (
	MsgMigrateInspect        = "migrate.inspect"
	MsgMigrateInspectResult  = "migrate.inspect.result"
	MsgMigrateCheckout       = "migrate.checkout"
	MsgMigrateCheckoutResult = "migrate.checkout.result"
	MsgMigrateApply          = "migrate.apply"
	MsgMigrateApplyResult    = "migrate.apply.result"
	// migrate.undo (hub → B) removes what an apply set up when a later step fails: a
	// multi-repo migration rolls back every repo (SYR-RWCFE).
	MsgMigrateUndo       = "migrate.undo"
	MsgMigrateUndoResult = "migrate.undo.result"
)

// ErrKindMigration is the failure category of an attempt whose migration failed.
const ErrKindMigration = "migration"

// MigrateInspectPayload asks A about the work tree at Dir. BaseSHA (optional) is the
// commit the task started from, for the files its commits changed.
type MigrateInspectPayload struct {
	Dir     string `json:"dir"`
	BaseSHA string `json:"base_sha,omitempty"`
}

// MigrateFile is one changed file: Status is git's (M, A, D, R, ?? for untracked).
type MigrateFile struct {
	Path   string `json:"path"`
	Status string `json:"status"`
}

// MigrateInspectResult describes A's work tree.
type MigrateInspectResult struct {
	OK    bool   `json:"ok"`
	Error string `json:"error,omitempty"`
	// Worktree is the work tree's top directory; Checkout the repository it belongs to
	// (the main checkout of a linked worktree); RepoName that checkout's directory name.
	Worktree string `json:"worktree,omitempty"`
	Checkout string `json:"checkout,omitempty"`
	RepoName string `json:"repo_name,omitempty"`
	// Branch is the checked-out branch ("" when HEAD is detached); Head its commit.
	Branch string `json:"branch,omitempty"`
	Head   string `json:"head,omitempty"`
	// RemoteURL is origin's URL as configured (else the first remote's); "" for none.
	RemoteURL string `json:"remote_url,omitempty"`
	// Committed are the files the commits since BaseSHA changed, Commits how many
	// commits that is; Uncommitted the work tree's changes (git status).
	Committed   []MigrateFile `json:"committed,omitempty"`
	Commits     int           `json:"commits,omitzero"`
	Uncommitted []MigrateFile `json:"uncommitted,omitempty"`
}

// MigrateCheckoutPayload asks B for a checkout of A's repo. Path is the checkout the
// hub knows B has ("" none). RepoName names a new clone's directory.
type MigrateCheckoutPayload struct {
	Path      string `json:"path,omitempty"`
	RepoName  string `json:"repo_name"`
	RemoteURL string `json:"remote_url,omitempty"`
}

// MigrateCheckoutResult is B's checkout: Cloned from the remote, or Created empty
// (CloneError says why it could not clone).
type MigrateCheckoutResult struct {
	OK         bool   `json:"ok"`
	Error      string `json:"error,omitempty"`
	Path       string `json:"path,omitempty"`
	Cloned     bool   `json:"cloned,omitzero"`
	Created    bool   `json:"created,omitzero"`
	CloneError string `json:"clone_error,omitempty"`
}

// MigrateApplyPayload asks B to set up the moved work. The commits came either as a
// staged bundle (BundlePath, holding BundleRef) or through the shared remote, fetched
// into the checkout as FetchedRef. Commit is the head they must have. TarballPath (a
// staged worktree tarball, optional) holds the uncommitted files.
type MigrateApplyPayload struct {
	MoveID       string `json:"move_id"`
	Checkout     string `json:"checkout"`
	Branch       string `json:"branch,omitempty"`
	Commit       string `json:"commit"`
	BundlePath   string `json:"bundle_path,omitempty"`
	BundleRef    string `json:"bundle_ref,omitempty"`
	FetchedRef   string `json:"fetched_ref,omitempty"`
	TarballPath  string `json:"tarball_path,omitempty"`
	WorktreeName string `json:"worktree_name"`
	// TicketDir, when set, lays the worktree out as ticket runs do (SYR-RWCFE):
	// <workdir root>/.syre/tickets/<TicketDir>/<RepoName>, where a ticket chat on B finds
	// it, instead of <checkout>/.syre-worktrees/<WorktreeName>. A worktree of this
	// checkout already there (an earlier run of the ticket on B) is reused: its own
	// uncommitted files are stashed first, then it is moved to Commit.
	TicketDir string `json:"ticket_dir,omitempty"`
	RepoName  string `json:"repo_name,omitempty"`
}

// MigrateApplyResult is the worktree B set up: Restored files written from the
// tarball, Removed tracked files the sender had deleted, Uncommitted what git status
// now shows there. CreatedBranch: the branch did not exist on B before.
type MigrateApplyResult struct {
	OK            bool   `json:"ok"`
	Error         string `json:"error,omitempty"`
	WorktreePath  string `json:"worktree_path,omitempty"`
	Head          string `json:"head,omitempty"`
	CreatedBranch bool   `json:"created_branch,omitzero"`
	// Reused: the worktree was there already (TicketDir layout); Stashed names the stash
	// that holds what it had uncommitted.
	Reused      bool          `json:"reused,omitzero"`
	Stashed     string        `json:"stashed,omitempty"`
	Restored    int           `json:"restored,omitzero"`
	Removed     int           `json:"removed,omitzero"`
	Uncommitted []MigrateFile `json:"uncommitted,omitempty"`
}

// MigrateUndoPayload asks B to remove what an apply set up: the worktree (unless the
// apply reused it), the branch when the apply created it, and the checkout when the
// migration created it (an empty repository, not a clone).
type MigrateUndoPayload struct {
	Checkout       string `json:"checkout"`
	WorktreePath   string `json:"worktree_path,omitempty"`
	Branch         string `json:"branch,omitempty"`
	DeleteBranch   bool   `json:"delete_branch,omitzero"`
	RemoveCheckout bool   `json:"remove_checkout,omitzero"`
}

// MigrateUndoResult says whether the undo went through.
type MigrateUndoResult struct {
	OK    bool   `json:"ok"`
	Error string `json:"error,omitempty"`
}
