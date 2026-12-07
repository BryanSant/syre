package protocol

import "time"

// Pipeline runs at a commit (docs/design/factory.md, "Pipeline runs"). The hub places a
// run on one machine as automatic work and sends pipeline.run; syred provisions a
// detached checkout at the commit, reads the repo's pipeline from it (or uses the
// hub-stored one), runs every step in needs order and reports each step and the outcome.
// Step reports and the result are spooled, so a run that ends while the hub sleeps is
// still recorded when it wakes.
const (
	// MsgPipelineRun (hub → worker): run a repo's pipeline at a commit (PipelineRun).
	MsgPipelineRun = "pipeline.run"
	// MsgPipelineCancel (hub → worker): stop a run (PipelineCancel). The worker answers
	// with a pipeline.result whose state is canceled.
	MsgPipelineCancel = "pipeline.cancel"
	// MsgPipelineStep (worker → hub, spooled): a step was planned, started or finished
	// (PipelineStepReport).
	MsgPipelineStep = "pipeline.step"
	// MsgPipelineResult (worker → hub, spooled): how the run ended (PipelineResult).
	MsgPipelineResult = "pipeline.result"
	// MsgPipelineGate (hub → worker): run the gate (the issue gate's steps: a verify
	// command, then each repo's gate steps) in checkouts that are already there
	// (PipelineGate): an epic's integration branch, restored from the hub's shadow repo.
	MsgPipelineGate = "pipeline.gate"
	// MsgPipelineGated (worker → hub, not spooled: the hub asks again): how it went
	// (PipelineGated).
	MsgPipelineGated = "pipeline.gated"
)

// PipelineGate asks for a gate in Dir's checkouts. OpID names the answer.
type PipelineGate struct {
	OpID      string             `json:"op_id"`
	Dir       string             `json:"dir"`
	VerifyCmd string             `json:"verify_cmd,omitempty"`
	TimeoutS  int                `json:"timeout_s,omitzero"`
	Repos     []PipelineGateRepo `json:"repos"`
}

// PipelineGateRepo is one checkout of a gate: Base is the commit its pipeline file is read
// at; Pipeline the repo's hub-stored pipeline ("" none).
type PipelineGateRepo struct {
	Repo     string `json:"repo"`
	Checkout string `json:"checkout"`
	Base     string `json:"base"`
	Pipeline string `json:"pipeline,omitempty"`
}

// PipelineGated is a gate's outcome: Passed, the steps that ran, and the failing step's
// name, exit and output tail (Error: the gate could not run).
type PipelineGated struct {
	OpID       string `json:"op_id"`
	Passed     bool   `json:"passed"`
	Steps      int    `json:"steps"`
	FailedStep string `json:"failed_step,omitempty"`
	Exit       int    `json:"exit,omitzero"`
	Output     string `json:"output,omitempty"`
	Error      string `json:"error,omitempty"`
}

// Pipeline run states. A run is queued until the hub places it, running on its machine,
// then one of the final states.
const (
	PipelineQueued   = "queued"
	PipelineRunning  = "running"
	PipelinePassed   = "passed"
	PipelineFailed   = "failed"
	PipelineCanceled = "canceled"
	// PipelineError: the run could not run its steps (the commit could not be fetched,
	// the pipeline does not parse, the machine was lost). It says nothing about the code.
	PipelineError = "error"
	// PipelineSkipped: the repo has no pipeline at that commit; nothing ran.
	PipelineSkipped = "skipped"
)

// PipelineRefused is the state of a pipeline.result from a machine that does not meet
// the pipeline's requires (or whose policy refuses pipeline work). It is not a final
// state: the hub queues the run again, placed by the requires the result names.
const PipelineRefused = "refused"

// PipelineFinal reports whether state is one a run ends in.
func PipelineFinal(state string) bool {
	switch state {
	case PipelinePassed, PipelineFailed, PipelineCanceled, PipelineError, PipelineSkipped:
		return true
	}
	return false
}

// Pipeline step states.
const (
	StepPending = "pending"
	StepRunning = "running"
	StepPassed  = "passed"
	StepFailed  = "failed"
	// StepSkipped: the step did not run because an earlier step failed or the run was
	// canceled.
	StepSkipped = "skipped"
)

// PipelineTailMax caps a step's output tail in a report (its last bytes, redacted).
const PipelineTailMax = 4 << 10

// PipelineRequires is what a machine must have to run a pipeline: the union of its
// steps' requires (internal/pipeline/spec), in the vocabulary of issue hints.
type PipelineRequires struct {
	Machine  string   `json:"machine,omitempty"`
	OS       string   `json:"os,omitempty"`
	Arch     string   `json:"arch,omitempty"`
	GPU      bool     `json:"gpu,omitzero"`
	MinRAMGB int      `json:"min_ram_gb,omitzero"`
	Tools    []string `json:"tools,omitempty"`
	// Container: the pipeline builds images ([[image]]), so the machine needs a container
	// runtime (Podman or Docker).
	Container bool `json:"container,omitzero"`
}

// IsZero reports requires that any machine meets.
func (r PipelineRequires) IsZero() bool {
	return r.Machine == "" && r.OS == "" && r.Arch == "" && !r.GPU && r.MinRAMGB == 0 && len(r.Tools) == 0 && !r.Container
}

// PipelineRun is the payload of pipeline.run.
type PipelineRun struct {
	RunID  string `json:"run_id"`
	RunSID string `json:"run_sid"`
	// Project names the run's project (for logs and the digest).
	Project string `json:"project,omitempty"`
	// RepoID is the hub's repo (what syred's clone of it is keyed by); RepoName names it;
	// RemoteURL is its identity and where the commit is fetched from; CheckoutPath is a
	// checkout of it on this machine the hub knows of ("" none: syred clones RemoteURL).
	RepoID       string `json:"repo_id"`
	RepoName     string `json:"repo_name"`
	RemoteURL    string `json:"remote_url,omitempty"`
	CheckoutPath string `json:"checkout_path,omitempty"`
	// Hosted: the hub hosts the repo; RemoteURL is on the hub's address, and syred's clone
	// asks it for its machine credential (syred git-credential).
	Hosted bool `json:"hosted,omitzero"`
	// Ref is the branch the commit is on (the repo's default branch for a merge). SHA is
	// the commit; empty, syred runs Ref's head after fetching and reports the commit.
	Ref string `json:"ref,omitempty"`
	SHA string `json:"sha,omitempty"`
	// Pipeline is the repo's hub-stored pipeline (TOML). When set it is the pipeline
	// and the commit's .syre/pipeline.toml is not read.
	Pipeline string `json:"pipeline,omitempty"`
	// Container is the project's container image (hermetic_container): every step runs in it.
	Container *ContainerSpec `json:"container,omitzero"`
	// TimeoutS bounds each step (0: the runner's default).
	TimeoutS int `json:"timeout_s,omitzero"`
}

// PipelineCancel is the payload of pipeline.cancel.
type PipelineCancel struct {
	RunID string `json:"run_id"`
}

// PipelineStepReport is the payload of pipeline.step, and one step of a pipeline.result.
type PipelineStepReport struct {
	RunID string `json:"run_id"`
	// SHA is the commit the run is at (resolved from the ref when the hub sent none).
	SHA string `json:"sha,omitempty"`
	// Index is the step's place in run order (0-based).
	Index   int    `json:"index"`
	Name    string `json:"name"`
	Run     string `json:"run,omitempty"`
	Release bool   `json:"release,omitzero"`
	State   string `json:"state"`
	// Exit is the command's exit code; -1 when it could not start or timed out.
	Exit       int       `json:"exit,omitzero"`
	DurationMS int64     `json:"duration_ms,omitzero"`
	StartedAt  time.Time `json:"started_at,omitzero"`
	FinishedAt time.Time `json:"finished_at,omitzero"`
	// Tail is the end of the step's output, redacted, at most PipelineTailMax bytes.
	Tail string `json:"tail,omitempty"`
}

// PipelineResult is the payload of pipeline.result.
type PipelineResult struct {
	RunID string `json:"run_id"`
	SHA   string `json:"sha,omitempty"`
	// State is a final state (PipelineFinal) or PipelineRefused.
	State string `json:"state"`
	// Error says why a run ended in error, was skipped or refused.
	Error string `json:"error,omitempty"`
	// Requires is the pipeline's requires (the union over its steps), when it was read:
	// the hub places the repo's next runs by it.
	Requires *PipelineRequires `json:"requires,omitzero"`
	// Steps are every step of the pipeline in run order, with their final states.
	Steps []PipelineStepReport `json:"steps,omitempty"`
	// Digest is the run's digest: for a failed run, the failing step's command, exit,
	// failing tests and output tail (at most DigestMaxTokens as text).
	Digest *RunDigest `json:"digest,omitzero"`
	// Artifacts are a passed run's artifacts, every one already in the hub's blob store:
	// syred sends a passed result only after the hub confirmed each upload.
	Artifacts []PipelineArtifact `json:"artifacts,omitempty"`
	// Images are a passed run's container images ([[image]]): every blob of each (its
	// manifest, config and layers) is already in the hub's blob store, uploaded like the
	// artifacts; the hub puts each into its registry when it records the run.
	Images []PipelineImage `json:"images,omitempty"`
	// DeployFile is the repo's .syre/deploy.toml at the run's commit ("" when it has
	// none), as read from the commit: the hub builds releases from it (it has no copy of
	// the repo), so a release pins exactly the file of the commit that was built. At most
	// DeployFileMax bytes, plus one when the file is larger (the hub refuses it then).
	DeployFile string `json:"deploy_file,omitempty"`
	// ComposeFiles are the compose files the deploy file's compose services name, read
	// from the commit like it (repo path → text; at most ComposeFilesMax of
	// DeployFileMax bytes each). A file that is missing at the commit is not listed.
	ComposeFiles map[string]string `json:"compose_files,omitempty"`
	// HostFile is the repo's .syre/host.toml (its runbook) at the run's commit ("" when it
	// has none), and HostScripts the scripts its steps name and the files under its tofu
	// steps' directories (repo path → text; at most HostScriptsMax files of HostFileMax
	// bytes each, HostScriptsBytesMax in all; a script missing at the commit is not
	// listed), read from the commit like the deploy file: the runbook domain records a
	// revision of the runbook from them (docs/design/runbooks.md).
	HostFile    string            `json:"host_file,omitempty"`
	HostScripts map[string]string `json:"host_scripts,omitempty"`
	StartedAt   time.Time         `json:"started_at,omitzero"`
	FinishedAt  time.Time         `json:"finished_at,omitzero"`
}

// DeployFileMax bounds the deploy file a pipeline.result carries, and each compose file.
const DeployFileMax = 64 << 10

// ComposeFilesMax bounds how many compose files a pipeline.result carries.
const ComposeFilesMax = 16

// HostFileMax bounds the runbook a pipeline.result carries, and each of its scripts and
// tofu files; HostScriptsMax how many of them, HostScriptsBytesMax their bytes in all.
const (
	HostFileMax         = 64 << 10
	HostScriptsMax      = 128
	HostScriptsBytesMax = 2 << 20
)

// PipelineImage is one container image a passed run built: its root manifest (an image
// manifest, or an index of several), whose blobs are in the hub's blob store.
type PipelineImage struct {
	// Name is the image's name in the pipeline ([[image]] name): its repository in the
	// hub's registry is <project>/<name>.
	Name string `json:"name"`
	// Digest, MediaType and Size describe the root manifest's own bytes.
	Digest    string `json:"digest"`
	MediaType string `json:"media_type"`
	Size      int64  `json:"size"`
	// Platform is the image's os/arch ("linux/amd64"), as its config says.
	Platform string `json:"platform,omitempty"`
}

// PipelineArtifact is one file a step of a passed run declared in its artifacts.
type PipelineArtifact struct {
	// Step is the step that declared it.
	Step string `json:"step"`
	// Name is the file's base name: what a deploy file's artifact = "…" names. It is
	// unique within a run.
	Name string `json:"name"`
	// Path is the file's path in the repo (slash-separated).
	Path   string `json:"path"`
	Digest string `json:"digest"`
	Size   int64  `json:"size"`
}
