// Package pipeline is the pipeline domain (docs/design/factory.md, "Pipeline runs";
// docs/design/modules.md): runs of a repo's pipeline at a commit, their steps and the
// artifacts a passed run produced. The pipeline file itself is internal/pipeline/spec.
//
//   - A merge into a repo's default branch (events.MergeLanded) queues a run at the
//     merged commit; a person can ask for one at any ref or commit (REST). A branch
//     under syre/ never triggers a run.
//   - The hub's scheduler places queued runs (Service.Schedule) as automatic work of
//     class pipeline through the fleet.Dispatcher: the placement gate (holds, machine
//     policy, caps, admission), the pipeline's requires, the project's container, near
//     a checkout of the repo. The machine gets pipeline.run.
//   - syred reports each step (pipeline.step) and the outcome (pipeline.result); both
//     are spooled. A machine that does not meet the requires it read from the commit
//     refuses the run, and the run is placed again by them.
//   - A passed run's artifacts are already in the blob store when its result arrives
//     (syred uploads them first, internal/blob); they are recorded in the same
//     transaction that ends the run, with the RunFinished event.
//
// The package knows nothing of the hub's links, store or controller: it reaches the
// legacy core through Repos, machines through fleet.Dispatcher, blobs through Blobs,
// browsers through Updates, and other domains through events.
package pipeline

import (
	"time"

	"github.com/BryanSant/syre/internal/fleet"
	"github.com/BryanSant/syre/internal/hubapi"
	"github.com/BryanSant/syre/internal/protocol"
)

// Errors of the Service. Wrapped errors say what was wrong.
var (
	ErrNotFound = hubapi.NewError(hubapi.NotFound, "not found")
	ErrInvalid  = hubapi.NewError(hubapi.Invalid, "invalid pipeline run request")
)

// Run triggers.
const (
	// TriggerMerge: a delivery merged into the repo's default branch (a direct merge, or
	// a PR/MR Syre merged or saw merged).
	TriggerMerge = "merge"
	// TriggerManual: a person (REST) asked for a run at a ref or commit.
	TriggerManual = "manual"
	// TriggerPush: a push (or an import) changed the default branch of a repo the hub
	// hosts, or a push outside Syre moved the default branch of a repo's external remote
	// (githost.RefsUpdated; the git host polls such remotes).
	TriggerPush = "push"
)

// Run is one run of a repo's pipeline at a commit, on one machine. States are the
// protocol.Pipeline* constants (queued, running, passed, failed, canceled, error,
// skipped); step states the protocol.Step* constants.
type Run struct {
	ID        string `json:"id"`
	SID       string `json:"sid"`
	ProjectID string `json:"project_id"`
	RepoID    string `json:"repo_id"`
	// Ref is the branch the commit is on; SHA the commit ("" until the machine resolved
	// the ref, for a run asked for by ref).
	Ref string `json:"ref,omitempty"`
	SHA string `json:"sha,omitempty"`
	// Trigger is what queued it (Trigger*); TaskID the delivered task of a merge.
	Trigger string `json:"trigger"`
	TaskID  string `json:"task_id,omitempty"`
	// Key makes queuing idempotent: a second request with the same key returns the run
	// the first made ("merge:<event id>" for a merge).
	Key string `json:"-"`
	// WorkerID is the machine it was placed on ("" while queued).
	WorkerID string `json:"worker_id,omitempty"`
	State    string `json:"state"`
	// Error says why a run ended in error or was skipped, or why a machine refused it.
	Error string `json:"error,omitempty"`
	// Requires is what the machine must have: the union of the pipeline's steps'
	// requires (from the hub-stored pipeline, or as a machine last read the repo's file).
	Requires fleet.Requires `json:"requires"`
	// Refusals counts machines that refused the run for its requires; past a few the run
	// ends in error instead of being placed again.
	Refusals int `json:"refusals,omitzero"`
	// DigestJSON is the run's protocol.RunDigest (for a failed run, the failing step's).
	DigestJSON string     `json:"digest_json,omitempty"`
	CreatedAt  time.Time  `json:"created_at"`
	StartedAt  *time.Time `json:"started_at,omitzero"`
	FinishedAt *time.Time `json:"finished_at,omitzero"`
	UpdatedAt  time.Time  `json:"updated_at"`
	// Steps are filled by Store.GetRun only, in run order.
	Steps []Step `json:"steps,omitempty"`
}

// Step is one step of a run.
type Step struct {
	RunID   string `json:"run_id"`
	Index   int    `json:"index"`
	Name    string `json:"name"`
	Run     string `json:"run,omitempty"`
	Release bool   `json:"release,omitzero"`
	State   string `json:"state"`
	// Exit is the command's exit code (-1: it could not start or timed out).
	Exit       int        `json:"exit,omitzero"`
	DurationMS int64      `json:"duration_ms,omitzero"`
	StartedAt  *time.Time `json:"started_at,omitzero"`
	FinishedAt *time.Time `json:"finished_at,omitzero"`
	// OutputTail is the end of the step's redacted output (protocol.PipelineTailMax).
	OutputTail string `json:"output_tail,omitempty"`
}

// RunFilter selects runs, newest first.
type RunFilter struct {
	ProjectID string
	RepoID    string
	WorkerID  string
	Ref       string
	// States limits the runs to these states (none: any).
	States []string
	// OldestFirst orders the runs oldest first (default: newest first), so a Limit keeps
	// the oldest.
	OldestFirst bool
	Limit       int
}

// Artifact is one file a passed run produced, stored as a blob in the hub's blob store
// (internal/blob) and named by its file name, unique within a run. F3's deploy file
// names one (artifact = "api-linux-amd64") and finds it with Service.FindArtifact.
type Artifact struct {
	ID        string `json:"id"`
	RunID     string `json:"run_id"`
	ProjectID string `json:"project_id"`
	RepoID    string `json:"repo_id"`
	// SHA is the commit the run built.
	SHA string `json:"sha"`
	// Step is the step that declared it; Name its file name; Path its repo path.
	Step string `json:"step"`
	Name string `json:"name"`
	Path string `json:"path"`
	// Digest names its blob ("sha256:…"); Size is in bytes.
	Digest    string    `json:"digest"`
	Size      int64     `json:"size"`
	CreatedAt time.Time `json:"created_at"`
}

// ArtifactFile is an artifact as a run's end names it (before it is recorded).
type ArtifactFile struct {
	Step   string `json:"step"`
	Name   string `json:"name"`
	Path   string `json:"path"`
	Digest string `json:"digest"`
	Size   int64  `json:"size"`
}

// Image is one container image a passed run built ([[image]]), recorded with the run's
// end like its artifacts: its root manifest's digest, every other blob it reaches (all in
// the hub's blob store, kept while the row is), and where the hub's registry keeps it. A
// deploy file's compose service names one by Name and finds it with Service.FindImage.
type Image struct {
	ID        string `json:"id"`
	RunID     string `json:"run_id"`
	ProjectID string `json:"project_id"`
	RepoID    string `json:"repo_id"`
	SHA       string `json:"sha"`
	ImageFile
	CreatedAt time.Time `json:"created_at"`
}

// ImageFile is an image as a run's end names it (before it is recorded).
type ImageFile struct {
	// Name is the pipeline's name for it ([[image]] name), unique within a run.
	Name string `json:"name"`
	// Digest, MediaType and ManifestSize are its root manifest's; Size is the bytes of the
	// manifest and every blob it reaches.
	Digest       string `json:"digest"`
	MediaType    string `json:"media_type"`
	ManifestSize int64  `json:"manifest_size"`
	Size         int64  `json:"size"`
	// Platform is its os/arch ("linux/amd64").
	Platform string `json:"platform,omitempty"`
	// Reference is where the hub's registry keeps it: <project key>/<name>:<commit>.
	Reference string `json:"reference"`
	// Blobs are every other digest it reaches (configs, layers, an index's manifests).
	Blobs []string `json:"blobs,omitempty"`
}

// Digests are every blob the image names, its manifest first.
func (f ImageFile) Digests() []string { return append([]string{f.Digest}, f.Blobs...) }

// ImageFilter selects images (empty fields match any).
type ImageFilter struct {
	RunID  string
	RepoID string
	SHA    string
	Name   string
	Limit  int
}

// ArtifactFilter selects artifacts (empty fields match any).
type ArtifactFilter struct {
	RunID  string
	RepoID string
	SHA    string
	Name   string
	Digest string
	Limit  int
}

// RunEnd is how a run ended: its final state, the commit, why (error), its digest
// (protocol.RunDigest JSON) and, for a passed run, its artifacts.
type RunEnd struct {
	ID         string
	State      string
	SHA        string
	Error      string
	DigestJSON string
	At         time.Time
	Artifacts  []ArtifactFile
	// Images are a passed run's images, already in the hub's registry.
	Images []ImageFile
	// DeployFile is the repo's deploy file at the commit, as the machine read it ("" none),
	// and ComposeFiles the compose files it names (repo path → text).
	DeployFile   string
	ComposeFiles map[string]string
	// HostFile is the repo's runbook at the commit ("" none), and HostScripts the scripts
	// it names (repo path → text).
	HostFile    string
	HostScripts map[string]string
}

// RunFinished is published once when a run ends, in the transaction that ends it. A
// passed run's artifacts are recorded by then. F3 builds a release from it when every
// bound repo's latest default-branch run passed.
type RunFinished struct {
	RunID     string `json:"run_id"`
	RunSID    string `json:"run_sid"`
	ProjectID string `json:"project_id"`
	RepoID    string `json:"repo_id"`
	// Repo is the repo's name when the run ended.
	Repo string `json:"repo"`
	Ref  string `json:"ref,omitempty"`
	SHA  string `json:"sha,omitempty"`
	// DefaultBranch: Ref is the repo's default branch.
	DefaultBranch bool   `json:"default_branch,omitzero"`
	Trigger       string `json:"trigger"`
	TaskID        string `json:"task_id,omitempty"`
	MachineID     string `json:"machine_id,omitempty"`
	// State is the final state (protocol.Pipeline*); FailedStep names the failing step of
	// a failed run.
	State      string         `json:"state"`
	Error      string         `json:"error,omitempty"`
	FailedStep string         `json:"failed_step,omitempty"`
	Artifacts  []ArtifactFile `json:"artifacts,omitempty"`
	// Images are a passed run's container images, in the hub's registry.
	Images []ImageFile `json:"images,omitempty"`
	// DeployFile is the repo's .syre/deploy.toml at the commit ("" none, or the run did
	// not get as far as reading the commit). The deploy domain builds releases from it.
	// ComposeFiles are the compose files its compose services name, read from the commit
	// too (repo path → text).
	DeployFile   string            `json:"deploy_file,omitempty"`
	ComposeFiles map[string]string `json:"compose_files,omitempty"`
	// HostFile is the repo's .syre/host.toml at the commit ("" none) and HostScripts the
	// scripts its steps name, read from the commit too (repo path → text). The runbook
	// domain records a revision of the runbook from them.
	HostFile    string            `json:"host_file,omitempty"`
	HostScripts map[string]string `json:"host_scripts,omitempty"`
	FinishedAt  time.Time         `json:"finished_at"`
}

func (RunFinished) EventType() string { return "pipeline.run_finished" }

// Passed reports whether the run passed.
func (e RunFinished) Passed() bool { return e.State == protocol.PipelinePassed }
