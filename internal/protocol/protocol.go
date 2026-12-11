package protocol

import (
	"encoding/json/jsontext"
	"encoding/json/v2"
	"fmt"
	"time"
)

// WebSocket JSON control plane message types.
const (
	MsgWorkerHello = "worker.hello"
	// MsgWorkerDirectives (hub → worker) replaces syred's active policy directives
	// for this machine. Sent on hello and whenever that machine's directives change.
	MsgWorkerDirectives = "worker.directives"
	MsgWorkerHeartbeat  = "worker.heartbeat"
	MsgWorkerFacts      = "worker.facts"
	MsgExternalSession  = "worker.external_session"
	// MsgWorkerPorts carries the listening ports (WorkerPortsPayload): sent every few
	// minutes and as the reply (same envelope id) to MsgWorkerPortsRequest.
	MsgWorkerPorts = "worker.ports"
	// Process-level attribution (SYR-AT7T1): a watched daemon process exited (with
	// who could have stopped it), and a user's request to kill one process.
	MsgProcessExit        = "worker.process_exit"
	MsgProcessKill        = "worker.process_kill"
	MsgProcessKillResult  = "worker.process_kill_result"
	MsgWorkerPortsRequest = "worker.ports.request"
	// MsgWorkerCheckoutsRefresh asks syred to re-scan local git checkouts and report
	// updated machine facts immediately (on-demand refresh).
	MsgWorkerCheckoutsRefresh = "worker.checkouts.refresh"

	MsgTaskStart  = "task.start"
	MsgTaskCancel = "task.cancel"
	MsgTaskSteer  = "task.steer"
	MsgTaskStatus = "task.status"
	MsgTaskEvent  = "task.event"

	MsgPtySubscribe   = "pty.subscribe"
	MsgPtyUnsubscribe = "pty.unsubscribe"
	MsgPtyResize      = "pty.resize"
	// MsgPtyScrollback asks the worker that ran a task for a range of its terminal
	// scrollback, or the lines matching a search (SYR-HXACJ); the reply has the same
	// type and id.
	MsgPtyScrollback = "pty.scrollback"

	MsgChatSend  = "chat.send"
	MsgChatDelta = "chat.delta"
	MsgChatTool  = "chat.tool"
	MsgChatDone  = "chat.done"
	MsgChatError = "chat.error"

	MsgFleetUpdate = "fleet.update"
	MsgUsageUpdate = "usage.update"

	MsgGitInspect               = "git.inspect"
	MsgGitInspectResult         = "git.inspect.result"
	MsgGitCommit                = "git.commit"
	MsgGitCommitResult          = "git.commit.result"
	MsgGitCheckoutCleanup       = "git.checkout.cleanup"
	MsgGitCheckoutCleanupResult = "git.checkout.cleanup.result"

	// Lightweight decision checkpoints (SYR-7RDXB): capture checkout state under
	// refs/syre/decisions/<question_sid> on auto-decision commit and optionally revert.
	MsgCheckpointCreate       = "checkpoint.create"
	MsgCheckpointCreateResult = "checkpoint.create.result"
	MsgCheckpointRevert       = "checkpoint.revert"
	MsgCheckpointRevertResult = "checkpoint.revert.result"

	// MsgArtifactFetch asks the daemon that ran a task for one capped artifact
	// (diff, log, stderr, file). The hub serves digest and transcript itself.
	MsgArtifactFetch       = "artifact.fetch"
	MsgArtifactFetchResult = "artifact.fetch.result"

	MsgFSList       = "fs.list"
	MsgFSListResult = "fs.list.result"
	// MsgFSRoots, MsgFSRead and MsgFSImage (hub -> worker, answered with the same type
	// and id) serve the file viewer (SYR-AGZBX, SYR-4BX4X) and chat image thumbnails
	// (SYR-5FQ0H): a session's repo roots and home, one file's current content, and one
	// bounded image file on the session's machine.
	MsgFSRoots            = "fs.roots"
	MsgFSRead             = "fs.read"
	MsgFSImage            = "fs.image"
	MsgCheckoutScan       = "git.checkout.scan"
	MsgCheckoutScanResult = "git.checkout.scan.result"

	// WSCloseWorkerRemoved is sent by the controller when an operator removes a machine
	// from the fleet so syred exits cleanly instead of auto-reconnecting.
	WSCloseWorkerRemoved = 4001

	// WSCloseCredentialRevoked is sent by the controller when an operator revokes the
	// machine's credential. syred keeps retrying slowly (re-reading its saved
	// credential), so `syred join` with a new code brings it back.
	WSCloseCredentialRevoked = 4003

	// WSCloseTryAgainLater (RFC 6455 1013) is sent by the controller to a new worker
	// connection while another live connection holds the same identity. syred
	// reconnects with backoff; only WSCloseWorkerRemoved makes it exit.
	WSCloseTryAgainLater = 1013

	// WSCloseHubConflict is sent by syred when a second hub tries to attach while
	// another hub already holds the active session.
	WSCloseHubConflict = 4009
)

// The local-socket transport (SYR-K1B60): the hub (or `syred attach` on its behalf,
// over SSH) opens a WebSocket on syred's local socket at AttachPath and speaks the
// same worker protocol as on /ws/worker, with the roles of who dials reversed.
const (
	// AttachPath is the HTTP path of the WebSocket upgrade on the local socket.
	AttachPath = "/syred/attach"
	// HubIDHeader carries the attaching hub's id, so syred knows which
	// authorized_keys line to drop when that hub removes the machine.
	HubIDHeader = "X-Syre-Hub"
	// TransportHeader names the transport the hub attaches over ("ssh" or "local"), for
	// `syred status`.
	TransportHeader = "X-Syre-Transport"
	// AttachInUseMarker starts the error message when syred rejects an attach (or SSH
	// bootstrap refuses to take over) because another hub is already attached.
	AttachInUseMarker = "syred is already in use by another hub"
)

// Task origins distinguish Direct Mode sessions, Orchestrator-dispatched jobs, and Floating Scratch sessions.
const (
	TaskOriginOrchestrator = "orchestrator"
	TaskOriginDirect       = "direct"
	TaskOriginScratch      = "scratch"
	TaskOriginExternal     = "external"
)

// TaskStatus is where a task (a session) is in its life.
type TaskStatus string

const (
	TaskStatusQueued       TaskStatus = "queued"
	TaskStatusAssigned     TaskStatus = "assigned"
	TaskStatusRunning      TaskStatus = "running"
	TaskStatusIdle         TaskStatus = "idle"
	TaskStatusWaitingInput TaskStatus = "waiting_input"
	// TaskStatusSuspended is a task whose process tree is frozen by the user (or Pause
	// everything).
	TaskStatusSuspended TaskStatus = "suspended"
	TaskStatusCompleted TaskStatus = "completed"
	TaskStatusFailed    TaskStatus = "failed"
	TaskStatusCanceled  TaskStatus = "canceled"
)

// TaskStatuses is every task status, in life order.
var TaskStatuses = []TaskStatus{
	TaskStatusQueued, TaskStatusAssigned, TaskStatusRunning, TaskStatusIdle, TaskStatusWaitingInput,
	TaskStatusSuspended, TaskStatusCompleted, TaskStatusFailed, TaskStatusCanceled,
}

// Task execution modes.
const (
	TaskModeOneshot     = "oneshot"
	TaskModeInteractive = "interactive"
)

// PermissionMode is whether a machine (and the agents it runs) has full access to
// its host or runs sandboxed.
type PermissionMode string

const (
	PermissionFullAccess PermissionMode = "full_access" // Default ("YOLO")
	PermissionSandboxed  PermissionMode = "sandboxed"   // Opt-in restriction
)

// Orphan policies.
const (
	OrphanPolicyFail    = "fail"
	OrphanPolicyRequeue = "requeue"
)

// Envelope is the JSON text frame wrapper used on both /ws/worker and /ws/client.
type Envelope struct {
	// Seq is the daemon's spool sequence number of a spooled worker → hub message (0:
	// not spooled). See spool.go.
	Seq uint64 `json:"seq,omitzero"`
	// Sent is when the daemon streamed a spooled record, on the daemon's clock (zero:
	// not spooled). Sent minus the payload's own
	// time is how long the record waited, measured on one clock.
	Sent    time.Time      `json:"sent,omitzero"`
	Type    string         `json:"type"`
	ID      string         `json:"id,omitempty"`
	TS      time.Time      `json:"ts"`
	Payload jsontext.Value `json:"payload,omitzero"`
}

// JSONOptions are the options for JSON Syre exchanges over its wire
// protocols and REST API. Strings that come from the outside world (file
// names, command and agent output) are not guaranteed to be valid UTF-8; v2
// rejects invalid UTF-8 by default, which would drop a whole frame or
// response, so invalid bytes are replaced with U+FFFD (as v1 did).
var JSONOptions = jsontext.AllowInvalidUTF8(true)

// outEnvelope is Envelope with the payload marshaled in place (one encoding
// pass instead of marshaling the payload and then re-validating it).
type outEnvelope struct {
	Type    string    `json:"type"`
	ID      string    `json:"id,omitempty"`
	TS      time.Time `json:"ts"`
	Payload any       `json:"payload,omitzero"`
}

// NewEnvelope marshals a typed control-plane message into JSON bytes. A nil
// payload is omitted.
func NewEnvelope(msgType, id string, payload any) ([]byte, error) {
	b, err := json.Marshal(outEnvelope{Type: msgType, ID: id, TS: time.Now().UTC(), Payload: payload}, JSONOptions)
	if err != nil {
		return nil, fmt.Errorf("marshal payload for %s: %w", msgType, err)
	}
	return b, nil
}

// DecodeEnvelope unmarshals a JSON text frame into an Envelope.
func DecodeEnvelope(data []byte) (Envelope, error) {
	var env Envelope
	if err := json.Unmarshal(data, &env, JSONOptions); err != nil {
		return Envelope{}, fmt.Errorf("decode envelope: %w", err)
	}
	if env.Type == "" {
		return Envelope{}, fmt.Errorf("envelope missing type")
	}
	return env, nil
}

// DecodePayload unmarshals an envelope's payload into T.
func DecodePayload[T any](env Envelope) (T, error) {
	var out T
	if len(env.Payload) == 0 {
		return out, nil
	}
	if err := json.Unmarshal(env.Payload, &out, JSONOptions); err != nil {
		return out, fmt.Errorf("decode payload for %s: %w", env.Type, err)
	}
	return out, nil
}

// TerminalShell describes one terminal shell available on a worker machine.
type TerminalShell struct {
	ID    string `json:"id"`             // "git-bash" | "pwsh" | "powershell" | "zsh" | "bash" | "fish"
	Label string `json:"label"`          // "Git Bash" | "PowerShell 7" | "PowerShell 5.1" | "zsh" | "bash" | "fish"
	Path  string `json:"path,omitempty"` // resolved executable path on the worker
}

// Known terminal shell IDs.
const (
	ShellGitBash    = "git-bash"
	ShellPwsh       = "pwsh"
	ShellPowerShell = "powershell"
	ShellZsh        = "zsh"
	ShellBash       = "bash"
	ShellFish       = "fish"
)

// ValidTerminalShellID reports whether id is a known terminal shell identifier.
func ValidTerminalShellID(id string) bool {
	switch id {
	case ShellGitBash, ShellPwsh, ShellPowerShell, ShellZsh, ShellBash, ShellFish:
		return true
	}
	return false
}

// ReportedCheckout describes a local git checkout discovered on a worker machine.
type ReportedCheckout struct {
	Path          string     `json:"path"`
	RemoteURL     string     `json:"remote_url"` // normalized remote URL (e.g. github.com/org/repo)
	Branch        string     `json:"branch,omitempty"`
	Head          string     `json:"head,omitempty"`
	LastFetch     *time.Time `json:"last_fetch,omitzero"`
	SuggestedName string     `json:"suggested_name,omitempty"`
	Summary       string     `json:"summary,omitempty"`
}

// GPUVendor is who made a GPU (GPU.Vendor).
type GPUVendor string

const (
	GPUNvidia GPUVendor = "nvidia"
	GPUAMD    GPUVendor = "amd"
	GPUIntel  GPUVendor = "intel"
	GPUApple  GPUVendor = "apple"
)

// GPU is one graphics processor.
type GPU struct {
	Vendor GPUVendor `json:"vendor"`
	Model  string    `json:"model,omitempty"`
	// VRAMMB is its dedicated memory; for a unified-memory GPU (Apple silicon) the
	// machine's RAM, shared with the CPU.
	VRAMMB  uint64 `json:"vram_mb,omitzero"`
	Unified bool   `json:"unified,omitzero"`
	// Integrated marks a small integrated GPU (an iGPU next to a discrete one, or a
	// laptop's): not one to place compute work on.
	Integrated bool `json:"integrated,omitzero"`
	Cores      int  `json:"cores,omitzero"`
}

// StorageType is the kind of disk the machine's root volume is on (MachineFacts.StorageType).
type StorageType string

const (
	StorageNVMe    StorageType = "nvme"
	StorageSSD     StorageType = "ssd"
	StorageHDD     StorageType = "hdd"
	StorageUnknown StorageType = "unknown" // the platform could not say
)

// Virtualization is what the machine runs on (MachineFacts.Virtualization).
type Virtualization string

const (
	VirtBareMetal    Virtualization = "bare_metal"
	VirtWSL          Virtualization = "wsl"
	VirtContainer    Virtualization = "container"
	VirtMacContainer Virtualization = "mac_container" // an Apple container
	VirtVM           Virtualization = "vm"
)

// Virtualizations lists every valid Virtualization.
var Virtualizations = []Virtualization{VirtBareMetal, VirtWSL, VirtContainer, VirtMacContainer, VirtVM}

// StartMode is how a Windows syred was started (MachineFacts.StartMode, SYR-224K5).
type StartMode string

const (
	// StartModeService: a Windows service (`syred install --service`).
	StartModeService StartMode = "service"
	// StartModeBackgroundTask: a scheduled task that runs whether or not the user is
	// signed in (S4U, batch logon), at boot as well.
	StartModeBackgroundTask StartMode = "background_task"
	// StartModeUserSession: in a signed-in user's session (the logon task, or by hand):
	// it only comes back once that user signs in.
	StartModeUserSession StartMode = "user_session"
)

// MachineFacts captures cached OS, hardware, virtualization, filesystem, and safe tool/auth readiness facts.
// AgentUseWindowDays is how far back a machine looks for agent sessions.
const AgentUseWindowDays = 30

// AgentUse is one agent's use on a machine within AgentUseWindowDays: Days are the
// local dates ("2026-12-09", sorted) on which a session of it was written, and Sessions
// how many sessions were.
type AgentUse struct {
	Agent    string   `json:"agent"`
	Days     []string `json:"days"`
	Sessions int      `json:"sessions"`
}

// HomeFolder is a folder under the user's home: Path is home-relative with "/" between
// parts ("src", "source/repos"), on every OS.
type HomeFolder struct {
	Path  string `json:"path"`
	Repos int    `json:"repos"`
}

type MachineFacts struct {
	OSName    string `json:"os_name,omitempty"`
	OSVersion string `json:"os_version,omitempty"`
	// OSID and OSLike are a Linux machine's os-release ID ("ubuntu") and ID_LIKE
	// ("debian"): what a runbook step's requires.distro is matched against, and the
	// distribution a runbook is proven on (docs/design/runbooks.md).
	OSID           string            `json:"os_id,omitempty"`
	OSLike         []string          `json:"os_like,omitempty"`
	KernelVersion  string            `json:"kernel_version,omitempty"`
	CPUModel       string            `json:"cpu_model,omitempty"`
	CPUCores       int               `json:"cpu_cores"`
	RAMTotalMB     uint64            `json:"ram_total_mb"`
	SwapTotalMB    uint64            `json:"swap_total_mb"`
	SwapUsedMB     uint64            `json:"swap_used_mb"`
	StorageType    StorageType       `json:"storage_type,omitempty"`
	DiskTotalGB    uint64            `json:"disk_total_gb"`
	DiskFreeGB     uint64            `json:"disk_free_gb"`
	TmpIsTmpfs     bool              `json:"tmp_is_tmpfs"`
	IsWSL          bool              `json:"is_wsl"`
	IsContainer    bool              `json:"is_container"`
	IsMacContainer bool              `json:"is_mac_container"`
	IsVM           bool              `json:"is_vm"`
	Virtualization Virtualization    `json:"virtualization,omitempty"`
	Tools          map[string]string `json:"tools,omitempty"`
	AuthReady      map[string]bool   `json:"auth_ready,omitempty"`
	// GPUs are the machine's graphics processors (SYR-M7F13).
	GPUs []GPU `json:"gpus,omitempty"`
	// Shells lists the supported terminal shells detected on this machine.
	Shells []TerminalShell `json:"shells,omitempty"`
	// Checkouts lists local git checkouts discovered under the daemon's configured roots.
	Checkouts []ReportedCheckout `json:"checkouts,omitempty"`
	// HomeFolders is the home survey (SYR-W3SVZ): which common code folders exist under
	// the user's home, and the checkout roots there, with how many git repos sit directly
	// in each. The hub suggests a fleet workspace folder from them. Home itself is not listed.
	HomeFolders []HomeFolder `json:"home_folders,omitempty"`
	// WorkspaceRoots are inferred workspace root candidates under the user's home (probed at
	// shallow depth 1-2, skipping vendor/hidden/OS dirs) with their discovered git repo counts.
	WorkspaceRoots []HomeFolder `json:"workspace_roots,omitempty"`
	// AgentUse is the evidence of which agents the person uses on this machine: for each
	// agent with sessions of its own in the last AgentUseWindowDays days, the days it was
	// used and how many sessions. Sessions Syre itself ran are left out. The hub orders a
	// fleet's agents by it until a person arranges them (subscription.Service.OrderByUse).
	AgentUse []AgentUse `json:"agent_use,omitempty"`
	// WorkdirRoot is the resolved base directory under which Syre's checkouts
	// (<workdir_root>/.syre/checkouts/<sid>/<repo name>) are provisioned on this worker.
	WorkdirRoot string `json:"workdir_root,omitempty"`
	// StartMode (Windows) is how syred was started; "" elsewhere or when unknown.
	StartMode StartMode `json:"start_mode,omitempty"`

	// Guardrails (docs/design/guardrails.md). IsDesktop picks the reserve cap.
	IsDesktop         bool   `json:"is_desktop,omitzero"`
	SurvivalReserveMB uint64 `json:"survival_reserve_mb,omitzero"`
	// PolicyReserveMB is what the machine policy keeps free on top of it (min free RAM
	// plus the user's reservation): the guardrails trip at the sum.
	PolicyReserveMB uint64 `json:"policy_reserve_mb,omitzero"`
	// GuardrailMode is the effective mode (passthrough | adaptive | adaptive_strict)
	// and GuardrailModeSource where it came from (auto | config | hub).
	GuardrailMode       string `json:"guardrail_mode,omitempty"`
	GuardrailModeSource string `json:"guardrail_mode_source,omitempty"`
	// GuardrailBaseMode is the mode without hub directives (config or auto): what a
	// machine.guardrails directive tightens or loosens against.
	GuardrailBaseMode string `json:"guardrail_base_mode,omitempty"`
	// GuardrailMechanism is how sessions are contained: systemd-scope,
	// process-group or job-object.
	GuardrailMechanism string `json:"guardrail_mechanism,omitempty"`
	// ContainerRuntimes are the container runtimes found on the host, preferred first
	// (rootless Podman, Podman, rootless Docker, Docker): what hermetic_container runs
	// sessions with (Linux only; SYR-4HJ5Q).
	ContainerRuntimes []ContainerRuntime `json:"container_runtimes,omitempty"`
	// ContainerImage / Containerfile are the machine's default image for
	// hermetic_container sessions of projects that name none (syred config).
	ContainerImage string `json:"container_image,omitempty"`
	Containerfile  string `json:"containerfile,omitempty"`

	// GuestRuntimes lists host-proxied guest runtimes cheaply detected on this machine
	// (e.g. "wsl", "docker", "podman", "apple-container", "lima", "orbstack").
	GuestRuntimes []string `json:"guest_runtimes,omitempty"`
	// ProofBackends are the backends this machine can make disposable guests with
	// (guest.ProofBackends: "wsl", "podman", "docker"), preferred first: a machine that
	// lists one can prove runbooks (docs/design/runbooks.md).
	ProofBackends []string `json:"proof_backends,omitempty"`
	// DefaultWSLDistro (Windows) is the user's default WSL distribution name read from
	// HKCU\...\Lxss (< 1 ms, no subprocess).
	DefaultWSLDistro string `json:"default_wsl_distro,omitempty"`

	CollectedAt time.Time `json:"collected_at"`
}

type WorkerFactsPayload struct {
	Facts MachineFacts `json:"facts"`
}

// WorkerInfo describes a worker node during registration.
type WorkerInfo struct {
	// ID is syred's persistent UUIDv7 identity: the hub's workers.id.
	ID             string            `json:"id"`
	Name           string            `json:"name"`
	HostGroup      string            `json:"host_group"`
	OS             string            `json:"os"`
	Arch           string            `json:"arch"`
	Isolation      string            `json:"isolation"`
	PermissionMode PermissionMode    `json:"permission_mode"`
	Agents         []string          `json:"agents"`
	Tags           map[string]string `json:"tags"`
	Facts          *MachineFacts     `json:"facts,omitzero"`
	// Version is syred's build version (ldflags main.version). Empty or "dev"
	// means unknown and never counts as a mismatch with the hub.
	Version string `json:"version,omitempty"`
	// Hostname is the OS hostname of the daemon's machine (its Name may differ). The hub
	// uses it, with a loopback peer address, to recognize a daemon on its own host.
	Hostname string `json:"hostname,omitempty"`
	// TransferPubKey is the daemon's transfer-channel public key ("ssh-ed25519 AAAA...",
	// SYR-DRQAZ). Only the public half: the private key never leaves the machine.
	TransferPubKey string `json:"transfer_pubkey,omitempty"`
	// ChatAgents are the agents this daemon runs as structured agent chats (it has a chat
	// engine for them). The hub decides from it whether work runs as a chat or as a PTY
	// task, so the decision never waits for the agent capability report.
	ChatAgents []string `json:"chat_agents,omitempty"`
}

// ActiveTaskInfo is sent in worker.hello so the controller can re-adopt in-flight tasks on restart.
type ActiveTaskInfo struct {
	TaskID       string     `json:"task_id"`
	Status       TaskStatus `json:"status"`
	EffectiveDir string     `json:"effective_dir,omitempty"`
	StartedAt    time.Time  `json:"started_at"`
}

type WorkerHelloPayload struct {
	Worker      WorkerInfo       `json:"worker"`
	ActiveTasks []ActiveTaskInfo `json:"active_tasks,omitempty"`
	// ActiveChats are the agent chats open on the daemon.
	ActiveChats []ActiveChatInfo `json:"active_chats,omitempty"`
	// Active lists, by kind ("pipeline"), the factory domains' work still running on the
	// daemon (its handlers report it): work the hub placed here that is not listed (and
	// whose result did not replay) was lost.
	Active map[string][]string `json:"active,omitempty"`
	// Spool describes the daemon's durable outbound spool; the hub answers with
	// worker.spool.resume (nil: the daemon does not spool).
	Spool *SpoolHello `json:"spool,omitzero"`
}

type ListeningPort struct {
	Port    int    `json:"port"`
	Process string `json:"process,omitempty"`
	Address string `json:"address,omitempty"`
}

// WorkerMetrics are the vitals in every heartbeat, read without a subprocess (see
// internal/worker/metrics.go). Disk free is a machine fact; listening ports come in
// worker.ports.
type WorkerMetrics struct {
	// CPUPercent is the busy share since the previous sample (Linux, Windows) or the
	// load average over the core count (macOS).
	CPUPercent  float64 `json:"cpu_percent"`
	MemUsedMB   uint64  `json:"mem_used_mb"`
	MemTotalMB  uint64  `json:"mem_total_mb"`
	SwapUsedMB  uint64  `json:"swap_used_mb,omitzero"`
	SwapTotalMB uint64  `json:"swap_total_mb,omitzero"`
	// DiskFreeGB and DiskTotalGB report live root-volume space (0 when unknown).
	DiskFreeGB  uint64 `json:"disk_free_gb,omitzero"`
	DiskTotalGB uint64 `json:"disk_total_gb,omitzero"`
	// SyreDiskMB is the root-volume space Syre's own files take: syred's state directory
	// and each work root's .syre tree (checkouts, clones, pipeline runs). A background
	// walk measures it every few minutes, never the heartbeat (worker/syredisk.go); nil
	// until the first walk ends. SyreDiskPartial: that walk ran out of its time budget,
	// so SyreDiskMB is a lower bound.
	SyreDiskMB      *uint64 `json:"syre_disk_mb,omitzero"`
	SyreDiskPartial bool    `json:"syre_disk_partial,omitzero"`
	// LoadAvg is the 1-minute load average (0 on Windows, which has none).
	LoadAvg float64 `json:"loadavg"`
	// GPUPercent is GPU utilization 0-100 when the platform reports it (macOS
	// IOAccelerator statistics, nvidia-smi on Linux); nil when unknown. Read on every
	// heartbeat while sessions run, otherwise every 5 minutes.
	GPUPercent *float64 `json:"gpu_percent,omitzero"`
	// OpenChats are the chats whose engine is open (or whose turn runs) on the machine,
	// set by the hub from the heartbeat: an idle chat that is still open is a live
	// session, one that closed is not.
	OpenChats []string `json:"open_chats,omitempty"`
	// Load splits the machine's processes by session (from the process sampler,
	// docs/plan.md Phase 6); nil until the first sample.
	Load *MachineLoad `json:"load,omitzero"`
}

// MachineLoad is the machine's processes split by who runs them.
type MachineLoad struct {
	At time.Time `json:"at"`
	// Sessions are the managed and observed sessions with processes, each with its
	// whole process tree: helpers, builds, and processes that outlived their parent.
	Sessions []SessionLoad `json:"sessions,omitempty"`
	// Agent load is the sessions' processes plus syred and its helpers; other load is
	// everything else (the user's own work, the OS). CPU is 100 per fully used core.
	AgentCPUPercent float64 `json:"agent_cpu_percent"`
	OtherCPUPercent float64 `json:"other_cpu_percent"`
	AgentRSSMB      uint64  `json:"agent_rss_mb"`
	OtherRSSMB      uint64  `json:"other_rss_mb"`
	// TopOther are the busiest processes outside agent work.
	TopOther []ProcessLoad `json:"top_other,omitempty"`
	// Unreported counts processes the OS gave no CPU or memory for (macOS: other
	// users' processes unless syred runs as root); they are in neither total.
	Unreported int `json:"unreported,omitzero"`
	// UserIdleS is how long since someone used the keyboard or mouse here (nil: no
	// user session to read, e.g. a server reached over SSH). UserIdleSource says how
	// it was read.
	UserIdleS      *int64     `json:"user_idle_s,omitzero"`
	UserIdleSource IdleSource `json:"user_idle_source,omitempty"`
}

// IdleSource is how a machine's user idle time was read (MachineLoad.UserIdleSource).
type IdleSource string

const (
	IdleHID       IdleSource = "hid"        // macOS: the HID system's idle time
	IdleLastInput IdleSource = "last_input" // Windows: GetLastInputInfo
	IdleLogind    IdleSource = "logind"     // Linux: coarse, 0 until the desktop's own idle timeout passes
)

// ProcessLoad is one process in a load report.
type ProcessLoad struct {
	PID        int     `json:"pid"`
	Name       string  `json:"name"`
	CPUPercent float64 `json:"cpu_percent"`
	RSSMB      uint64  `json:"rss_mb"`
	// StartedAt identifies the process with PID (PIDs are reused): a kill names both.
	StartedAt time.Time `json:"started_at,omitzero"`
}

// ProcessExitPayload reports that a watched process exited: a long-lived daemon
// (its parent is init, systemd or launchd) that belonged to no session. It exited
// between After and Before (two samples). SSHShells are the interactive shells under
// sshd, outside Syre, at that time: who might have stopped it.
type ProcessExitPayload struct {
	Name      string     `json:"name"`
	PID       int        `json:"pid"`
	StartedAt time.Time  `json:"started_at,omitzero"`
	After     time.Time  `json:"after"`
	Before    time.Time  `json:"before"`
	SSHShells []SSHShell `json:"ssh_shells,omitempty"`
}

// SSHShell is an interactive shell under sshd that Syre did not start.
type SSHShell struct {
	PID  int    `json:"pid"`
	Name string `json:"name"`
	TTY  string `json:"tty,omitempty"` // "/dev/pts/3"
	// LastInput is when its terminal last had input (the tty's access time); zero
	// when unknown.
	LastInput time.Time `json:"last_input,omitzero"`
}

// ProcessKillPayload asks the daemon to stop one process (the user, from the UI). The
// start time must match, so a reused PID is never killed.
type ProcessKillPayload struct {
	PID       int       `json:"pid"`
	StartedAt time.Time `json:"started_at"`
}

// ProcessKillResult is the daemon's answer to a ProcessKillPayload.
type ProcessKillResult struct {
	Name   string `json:"name,omitempty"`
	Killed bool   `json:"killed"`
	// Forced: it ignored the polite signal and was killed outright.
	Forced bool   `json:"forced,omitzero"`
	Error  string `json:"error,omitempty"`
}

// SessionLoadCause is the resource dominating a session's load score (SessionLoad.Cause).
type SessionLoadCause string

const (
	SessionLoadCauseCPU SessionLoadCause = "cpu"
	SessionLoadCauseMem SessionLoadCause = "mem"
)

// SessionLoad is one session's processes in a sample. Exactly one of TaskID, ChatID
// and ExternalID (an observed session) is set.
type SessionLoad struct {
	TaskID     string  `json:"task_id,omitempty"`
	ChatID     string  `json:"chat_id,omitempty"`
	ExternalID string  `json:"external_id,omitempty"`
	CPUPercent float64 `json:"cpu_percent"` // 100 per fully used core
	RSSMB      uint64  `json:"rss_mb"`
	PeakRSSMB  uint64  `json:"peak_rss_mb"`
	Procs      int     `json:"procs"`
	// Orphans are processes kept by lineage: no longer under the session's tree (a
	// build daemon, a dev server), or still running after the session ended.
	Orphans int `json:"orphans,omitzero"`
	// Score is the hub's EWMA-smoothed 0..1 share of the machine's CPU and memory
	// this session's processes account for (omitted by syred; populated by the hub).
	Score float64 `json:"score,omitzero"`
	// Cause is the resource dominating Score ("cpu" or "mem"), set by the hub.
	Cause SessionLoadCause `json:"cause,omitempty"`
}

// WorkerPortsPayload is a machine's listening TCP ports (worker.ports).
type WorkerPortsPayload struct {
	Ports       []ListeningPort `json:"ports"`
	CollectedAt time.Time       `json:"collected_at"`
}

type WorkerHeartbeatPayload struct {
	ActiveTaskIDs []string       `json:"active_task_ids"`
	ActiveChatIDs []string       `json:"active_chat_ids,omitempty"`
	LoadAvg       float64        `json:"loadavg,omitzero"`
	Metrics       *WorkerMetrics `json:"metrics,omitzero"`
	// At is when the vitals were sampled: a heartbeat replayed from the spool after an
	// outage is stored at its original time.
	At time.Time `json:"at,omitzero"`
	// Samples is how many heartbeats Metrics averages (0 or 1: one). The spool compacts
	// old vitals into 1-minute and 1-hour means when it runs out of room.
	Samples int `json:"samples,omitzero"`
	// Progress is what the machine saw of each hosted session's progress (stall
	// handling, docs/design/stall-handling.md): one entry per hosted chat and agent task.
	Progress []SessionProgress `json:"progress,omitempty"`
}

// ExternalSessionPayload reports a coding agent session launched outside Syre
// (discovered via agent hooks or lightweight passive process/transcript inspection).
type ExternalSessionPayload struct {
	ExternalID string `json:"external_id"` // stable per-host session key (e.g. "pid-1234" or hook session id)
	Agent      string `json:"agent"`       // "claude" | "agy" | "codex" | "grok" | "copilot" | "muse"
	Model      string `json:"model,omitempty"`
	Cwd        string `json:"cwd"`
	Branch     string `json:"branch,omitempty"`
	// Status is working, ready (a transcript-observed session that has not taken a
	// prompt: just started, or a new conversation after /clear), idle,
	// awaiting_decision, done or failed.
	Status  ChatStatus `json:"status"`
	Title   string     `json:"title,omitempty"`
	Summary string     `json:"summary,omitempty"`
	// Settlement is the last paragraph of the session's latest reply when idle/done,
	// for Live Work's done row and hover tooltip.
	Settlement string `json:"settlement,omitempty"`
	// LastReplyTail is the raw closing tail of the session's latest assistant message
	// when a live observed session settles to idle, so the hub can run prose-question
	// detection on it (bounded by MaxObservedReplyTailRunes).
	LastReplyTail string         `json:"last_reply_tail,omitempty"`
	ChangedFiles  []string       `json:"changed_files,omitempty"`
	Source        ObservedSource `json:"source"`
	// Account is the agent account whose session store holds a transcript-observed
	// session ("claude2"); "" when unknown.
	Account string `json:"account,omitempty"`
	// Tool is the tool the agent is running (a PreToolUse hook), "" when unknown or
	// finished (PostToolUse); with Status "working" it gives the coarse activity.
	Tool string `json:"tool,omitempty"`
	// Event is the raw hook event (PreToolUse, PostToolUse, Notification, Stop, ...).
	Event string `json:"event,omitempty"`
	// Waiting says what an awaiting_decision session waits for ("approve Bash"), when the agent
	// tells.
	Waiting string `json:"waiting,omitempty"`
	// PendingCall is the tool call an awaiting_decision session's native permission prompt
	// asks about, when syred identified it with certainty; nil when the session waits for
	// something else or the call is not known.
	PendingCall *ObservedPendingCall `json:"pending_call,omitzero"`
	// Client is the app that started a transcript-observed session, when the agent
	// records it (copilot: "vscode-agent-host", "github/cli", "github/acp", ...).
	Client string `json:"client,omitempty"`
	// ContinuedIn is the row (ExternalID) the row's conversation went on in: claude moved
	// it to a background session. "" when it didn't.
	ContinuedIn string `json:"continued_in,omitempty"`
	// Reset is true when a row switched to a different conversation in the same agent
	// process (/clear, /resume): the hub replaces conversation-scoped fields (title,
	// summary, git summary, started_at) even when empty so old metadata does not linger.
	Reset bool `json:"reset,omitempty"`
	// Activity says whether a transcript-observed report carries new work: ActivityNew
	// for a new prompt or step read since the session's previous report, ActivityNone
	// otherwise; syred sets it on every transcript-observed report. A session that ended
	// by its own report is reopened on the hub only by ActivityNew. Hook and process-scan
	// reports leave it "": it does not apply to them.
	Activity ObservedActivity `json:"activity,omitempty"`
	// LastWrite is when a transcript-observed session's transcript was last written: for
	// one between turns, when its last turn ended. The hub dates an idle row from it, so
	// the row's age is the session's and not the time syred or the hub last started.
	LastWrite time.Time `json:"last_write,omitzero"`
}

// ObservedSource is how syred learned of an observed session (ExternalSessionPayload.Source).
type ObservedSource string

const (
	ObservedSourceHook       ObservedSource = "hook"       // the agent's hooks
	ObservedSourcePassive    ObservedSource = "passive"    // a process scan
	ObservedSourceTranscript ObservedSource = "transcript" // the agent's session store
)

// ObservedActivity says whether a transcript-observed report carries new work
// (ExternalSessionPayload.Activity).
type ObservedActivity string

const (
	ActivityNew  ObservedActivity = "new"
	ActivityNone ObservedActivity = "none"
)

// TaskRepoBinding describes one repository bound to an issue-backed task.
type TaskRepoBinding struct {
	// RepoID is the hub's repo (its turn snapshots' shadow repo).
	RepoID       string `json:"repo_id,omitempty"`
	RepoName     string `json:"repo_name"`
	RemoteURL    string `json:"remote_url,omitempty"`
	CheckoutPath string `json:"checkout_path,omitempty"`
	// Hosted: the hub hosts the repo; RemoteURL is on the hub's address as this machine
	// reaches it, and syred's clone asks it for its machine credential.
	Hosted       bool   `json:"hosted,omitzero"`
	BaseBranch   string `json:"base_branch,omitempty"`
	TargetBranch string `json:"target_branch,omitempty"`
	// StackOn lists unmerged blocker branches (in dependency order) that this binding's
	// checkout must stack on top of instead of branching directly from BaseBranch.
	StackOn []string `json:"stack_on,omitempty"`
	// Pipeline is the repo's hub-stored pipeline (TOML, internal/pipeline/spec), sent for a
	// repo that cannot carry .syre/pipeline.toml. When set, it is the repo's pipeline
	// and the file is not read.
	Pipeline string `json:"pipeline,omitempty"`
	// Start is where a new checkout starts when it is not the base branch: an epic's
	// integration branch from the hub's shadow repo (docs/design/epic-consolidator.md).
	// It replaces BaseBranch and StackOn for a new checkout; a reused one ignores it.
	Start *CheckoutStart `json:"start,omitzero"`
}

// CheckoutStart is a new checkout's start from the hub: Commit (in Bundle, a bundle in the
// hub's blob store downloaded with Scope, incremental against what the machine's
// repository has), and Merge, a commit merged in without committing (also in Bundle),
// whose conflicts are left in the checkout for the agent to resolve.
type CheckoutStart struct {
	Commit string          `json:"commit"`
	Merge  string          `json:"merge,omitempty"`
	Bundle *SnapshotBundle `json:"bundle,omitzero"`
	Scope  string          `json:"scope"`
	// Branch names the integration branch it starts from (for the record).
	Branch string `json:"branch,omitempty"`
}

// TaskCheckout records the checkout syred provisioned for one repo binding of a task:
// Path is the checkout (<workdir root>/.syre/checkouts/<sid>/<repo>), SourcePath the
// repository it was cloned from (the machine's checkout of the repo, else its clone
// under <workdir root>/.syre/clones).
type TaskCheckout struct {
	RepoName   string `json:"repo_name"`
	SourcePath string `json:"source_path"`
	Path       string `json:"path"`
	Branch     string `json:"branch,omitempty"`
	// BaseSHA is the commit the checkout started from (after stacking, if any).
	BaseSHA string `json:"base_sha,omitempty"`
	// Prep is how the checkout was prepared from its .syre/checkout.toml (nil: the repo
	// has none at the base commit).
	Prep *CheckoutPrep `json:"prep,omitzero"`
}

// CheckoutPrep is what syred did to a new checkout, before the agent started, from the
// repo's .syre/checkout.toml read at the checkout's base commit (docs/design/checkouts.md).
type CheckoutPrep struct {
	// Base is the commit the file and the prepare script were read from.
	Base string `json:"base"`
	// Linked are the files linked into the checkout, in the file's order.
	Linked []LinkedFile `json:"linked,omitempty"`
	// Prepare is the prepare script's run (nil: the file names none).
	Prepare *PrepareRun `json:"prepare,omitzero"`
}

// LinkKind is how a linked file is linked into a checkout.
type LinkKind string

const (
	// LinkSymlink: a symbolic link to the source (Linux and macOS; Windows when the
	// process may create one: Developer Mode or the privilege).
	LinkSymlink LinkKind = "symlink"
	// LinkHardlink: a hard link to the source file (Windows without symlinks).
	LinkHardlink LinkKind = "hardlink"
)

// LinkedFile is one linked file: Path in the checkout (repo-relative, '/'-separated),
// Source the file it links to (the machine's checkout's copy, else the one under
// <workdir root>/.syre/linked/<repo id>).
type LinkedFile struct {
	Path   string   `json:"path"`
	Source string   `json:"source"`
	Kind   LinkKind `json:"kind"`
}

// PrepareRun is a prepare script's run: its exit (-1 when it could not start or timed
// out) and its redacted output (the last PrepareOutputMax bytes).
type PrepareRun struct {
	Script     string `json:"script"`
	Exit       int    `json:"exit"`
	TimedOut   bool   `json:"timed_out,omitzero"`
	DurationMS int64  `json:"duration_ms"`
	Output     string `json:"output,omitempty"`
}

// PrepareOutputMax caps PrepareRun.Output.
const PrepareOutputMax = 16 << 10

// ContainerRuntime is one container runtime on a machine.
type ContainerRuntime struct {
	Name     string `json:"name"` // "podman" or "docker"
	Path     string `json:"path"`
	Version  string `json:"version,omitempty"`
	Rootless bool   `json:"rootless,omitzero"`
}

// ContainerSpec is the image a hermetic_container session runs in (SYR-4HJ5Q): an
// image reference, or a Containerfile (Dockerfile) path relative to the repo root that
// syred builds. The host's agent binary and its login directory are mounted in.
type ContainerSpec struct {
	Image         string `json:"image,omitempty"`
	Containerfile string `json:"containerfile,omitempty"`
}

// IsZero reports a spec that names no image.
func (c *ContainerSpec) IsZero() bool {
	return c == nil || (c.Image == "" && c.Containerfile == "")
}

type TaskStartPayload struct {
	TaskID string `json:"task_id"`
	// SID is the task's short user-facing ID (t…); the worker names the task's checkout
	// directory after it (<workdir root>/.syre/checkouts/<sid>/<repo>). The protocol keys
	// on TaskID.
	SID string `json:"sid,omitempty"`
	// IssueSID is the owning issue's short ID (i7qk3m) when this task works an issue
	// with repo bindings; checkouts are provisioned at
	// <workdir root>/.syre/checkouts/<issue_sid>/<repo_name>.
	IssueSID    string            `json:"issue_sid,omitempty"`
	Bindings    []TaskRepoBinding `json:"bindings,omitempty"`
	Agent       string            `json:"agent"`
	Model       string            `json:"model,omitempty"`
	SessionKind string            `json:"session_kind,omitempty"`
	Workdir     string            `json:"workdir"`
	Branch      string            `json:"branch,omitempty"`
	UseCheckout bool              `json:"use_checkout"`
	// CreateWorkdir asks the worker to create a missing home-relative Workdir ("~/src")
	// first: the fleet workspace folder is made only where work lands (SYR-W3SVZ).
	CreateWorkdir  bool           `json:"create_workdir,omitzero"`
	Prompt         string         `json:"prompt"`
	Mode           string         `json:"mode"`
	PermissionMode PermissionMode `json:"permission_mode"`
	TimeoutSeconds int            `json:"timeout_seconds"`
	Cols           uint16         `json:"cols,omitzero"`
	Rows           uint16         `json:"rows,omitzero"`
	// AccountID selects a worker-local agent account (AgentAccount.ID); "" = the
	// daemon's own environment (the agent's default login).
	AccountID string `json:"account_id,omitempty"`
	// CredentialLease carries a hub-leased subscription credential bundle materialized
	// ephemerally into an isolated slot dir and wiped on task exit (SYR-N1YZ4).
	CredentialLease *CredentialLease `json:"credential_lease,omitempty"`
	// AgentSetup carries the resolved Agent Setup mode and canonical AgentProfile
	// compiled into the worker slot (SYR-8WRQY).
	AgentSetup *AgentSetupSpec `json:"agent_setup,omitempty"`
	// ApprovalMode is an AgentApprovalMode.ID of the agent; when set it replaces the
	// PermissionMode-derived approval flags (PermissionMode still controls sandboxing).
	ApprovalMode ApprovalMode `json:"approval_mode,omitempty"`
	// Effort is an AgentEffort.ID of the model.
	Effort string `json:"effort,omitempty"`
	// Shell selects the terminal shell ID (e.g. "git-bash", "pwsh", "powershell",
	// "zsh", "bash", "fish") for shell tasks; "" = worker default.
	Shell string `json:"shell,omitempty"`
	// UseGitBash asks Windows agent drivers to configure their shell tool to use
	// Git Bash when Git Bash is installed on the worker.
	UseGitBash bool `json:"use_git_bash,omitzero"`
	// Container opts the task into hermetic_container: its project names an image or
	// Containerfile (SYR-4HJ5Q). Nil leaves it to the machine's guardrail mode.
	Container *ContainerSpec `json:"container,omitzero"`
	// MCPServers attaches Syre's relayed MCP servers to PTY-launched agent tasks so every
	// managed agent cooperates through syred's MCP relay.
	MCPServers []AgentMCPServer `json:"mcp_servers,omitempty"`
}

type TaskCancelPayload struct {
	TaskID string `json:"task_id"`
	GraceS int    `json:"grace_s,omitzero"`
	// Hangup closes a user's terminal the way a terminal emulator does when its window
	// closes: SIGHUP to the shell and its foreground job, a short wait, then SIGKILL.
	// Without it a cancel interrupts, which an interactive shell ignores.
	Hangup bool `json:"hangup,omitzero"`
}

type TaskSteerPayload struct {
	TaskID        string `json:"task_id"`
	InputText     string `json:"input_text"`
	AppendNewline bool   `json:"append_newline"`
}

type GitSummary struct {
	BaseSHA    string   `json:"base_sha,omitempty"`
	HeadSHA    string   `json:"head_sha,omitempty"`
	Commits    []string `json:"commits,omitempty"`
	DiffStat   string   `json:"diff_stat,omitempty"`
	DirtyFiles []string `json:"dirty_files,omitempty"`
}

type TaskStatusPayload struct {
	TaskID       string         `json:"task_id"`
	Status       TaskStatus     `json:"status"`
	EffectiveDir string         `json:"effective_dir,omitempty"`
	Checkouts    []TaskCheckout `json:"checkouts,omitempty"`
	ExitCode     *int           `json:"exit_code,omitzero"`
	Summary      string         `json:"summary,omitempty"`
	GitSummary   *GitSummary    `json:"git_summary,omitzero"`
	Digest       *RunDigest     `json:"digest,omitzero"`
}

type TaskEventPayload struct {
	TaskID  string         `json:"task_id"`
	Kind    string         `json:"kind"`
	Message string         `json:"message"`
	Meta    map[string]any `json:"meta,omitempty"`
}

// PtySubscribePayload subscribes to a terminal. A task's snapshot is always a
// FramePtySnapshotLines, which says where it sits in the scrollback so the client can
// page older lines in (SYR-HXACJ).
type PtySubscribePayload struct {
	TaskID string `json:"task_id"`
}

const (
	// ScrollbackMaxLines caps the lines of one scrollback range.
	ScrollbackMaxLines = 5000
	// ScrollbackMaxBytes caps the bytes of one scrollback range; a range stops early
	// (More) rather than go over.
	ScrollbackMaxBytes = 256 << 10
	// ScrollbackMaxMatches caps a search's matches; the newest are kept.
	ScrollbackMaxMatches = 1000
)

// PtyScrollbackRequest asks for lines [Line, Line+Count) of a task's terminal
// scrollback, stopping before EndLine when it is set. Lines are numbered from the
// task's first output: line n starts after its n-th newline. With Query set it searches
// instead (case-insensitive, escape sequences ignored) and returns matching line numbers.
type PtyScrollbackRequest struct {
	TaskID  string `json:"task_id"`
	Line    int64  `json:"line"`
	Count   int    `json:"count,omitempty"`
	EndLine int64  `json:"end_line,omitempty"`
	Query   string `json:"query,omitempty"`
}

// PtyScrollbackResult is one range of scrollback, or a search's matches. FirstLine is
// the oldest line retained and EndLine one past the newest (the line being written
// counts); Lines are raw terminal bytes without their newline, starting at Line.
type PtyScrollbackResult struct {
	TaskID    string   `json:"task_id"`
	FirstLine int64    `json:"first_line"`
	EndLine   int64    `json:"end_line"`
	Bytes     int64    `json:"bytes"`
	Line      int64    `json:"line"`
	Lines     []string `json:"lines,omitempty"`
	Matches   []int64  `json:"matches,omitempty"`
	More      bool     `json:"more,omitempty"`
	Error     string   `json:"error,omitempty"`
}

type PtyUnsubscribePayload struct {
	TaskID string `json:"task_id"`
}

type PtyResizePayload struct {
	TaskID string `json:"task_id"`
	Cols   uint16 `json:"cols"`
	Rows   uint16 `json:"rows"`
}

type ChatSendPayload struct {
	SessionID string `json:"session_id"`
	Content   string `json:"content"`
}

type ChatDeltaPayload struct {
	SessionID string `json:"session_id"`
	Delta     string `json:"delta"`
}

type ChatToolPayload struct {
	SessionID string `json:"session_id"`
	CallID    string `json:"call_id"`
	Name      string `json:"name"`
	Args      any    `json:"args,omitzero"`
	Result    any    `json:"result,omitzero"`
	Status    string `json:"status"` // "running" | "completed" | "error"
}

type ChatDonePayload struct {
	SessionID string `json:"session_id"`
	MessageID int64  `json:"message_id,omitzero"`
}

type ChatErrorPayload struct {
	SessionID string `json:"session_id"`
	Error     string `json:"error"`
}

// FleetKind is what a fleet.update carries (FleetUpdatePayload.Kind); the field it
// fills is named after it, and a *_deleted (or revoked) kind fills DeletedID.
type FleetKind string

const (
	FleetKindWorker             FleetKind = "worker"               // a machine (WorkerStatusView)
	FleetKindWorkerDeleted      FleetKind = "worker_deleted"       // a removed machine (DeletedID)
	FleetKindTask               FleetKind = "task"                 // a task
	FleetKindEvent              FleetKind = "event"                // a task event
	FleetKindAudit              FleetKind = "audit"                // a fleet audit log entry
	FleetKindAgentAccounts      FleetKind = "agent_accounts"       // a machine's agent accounts (Accounts, WorkerID)
	FleetKindSubscriptions      FleetKind = "subscriptions"        // the subscriptions' metadata (Subscriptions)
	FleetKindAgentProfiles      FleetKind = "agent_profiles"       // the Agent Profiles
	FleetKindChatSession        FleetKind = "chat_session"         // a created or updated chat
	FleetKindChatSessionDeleted FleetKind = "chat_session_deleted" // a deleted chat (DeletedID)
	FleetKindProject            FleetKind = "project"              // a project
	FleetKindProjectDeleted     FleetKind = "project_deleted"      // a deleted project (DeletedID)
	FleetKindRepo               FleetKind = "repo"                 // a repo
	FleetKindRepoDeleted        FleetKind = "repo_deleted"         // a deleted repo (DeletedID)
	FleetKindIssue              FleetKind = "issue"                // an issue
	FleetKindIssueDeleted       FleetKind = "issue_deleted"        // a deleted issue (DeletedID)
	FleetKindIssueEdge          FleetKind = "issue_edge"           // a blocked_by edge
	FleetKindIssueEdgeDeleted   FleetKind = "issue_edge_deleted"   // a removed blocked_by edge
	FleetKindFleetEvent         FleetKind = "fleet_event"          // a human-control fleet event
	FleetKindHold               FleetKind = "hold"                 // a hold
	FleetKindRequest            FleetKind = "request"              // a user request
	FleetKindPause              FleetKind = "pause"                // the fleet-wide Pause everything state
	FleetKindOverride           FleetKind = "override"             // an override request (break-glass)
	FleetKindVeto               FleetKind = "veto"                 // a veto with its acknowledgement state
	FleetKindQuestion           FleetKind = "question"             // a question with its side conversation
	FleetKindActivity           FleetKind = "activity"             // a session's activity
	FleetKindReview             FleetKind = "review"               // a review (decision, Expedite)
	FleetKindObservedAdopt      FleetKind = "observed_adopt"       // an observed session's adoption
	FleetKindDevice             FleetKind = "device"               // a signed-in device
	FleetKindDeviceRevoked      FleetKind = "device_revoked"       // a revoked device (DeletedID)
	FleetKindShellReminder      FleetKind = "shell_reminder"       // a "shells left running" Needs-you item
	FleetKindAutopilot          FleetKind = "autopilot"            // the fleet and project autopilot snapshot
	FleetKindDirective          FleetKind = "directive"            // a policy directive
	FleetKindPolicyProposal     FleetKind = "policy_proposal"      // an Orchestrator set_policy approval card
	FleetKindMachineLabels      FleetKind = "machine_labels"       // one machine's operator labels (Labels, WorkerID)
	FleetKindMachineGroups      FleetKind = "machine_groups"       // every saved machine group
	FleetKindChatScope          FleetKind = "chat_scope"           // an Orchestrator chat's machines (ChatScope)
	FleetKindIssueScope         FleetKind = "issue_scope"          // an issue's Run on (ChatScope)
	FleetKindPerson             FleetKind = "person"               // a login's display name
	FleetKindStall              FleetKind = "stall"                // a session's stall state
	FleetKindStallDeleted       FleetKind = "stall_deleted"        // a cleared stall (DeletedID, the chat id)
	FleetKindPipelineRun        FleetKind = "pipeline_run"         // a pipeline run with its steps
	FleetKindDeploy             FleetKind = "deploy"               // a deploy with its targets
	FleetKindEnvironment        FleetKind = "environment"          // an environment
	FleetKindRelease            FleetKind = "release"              // a release
	FleetKindIncident           FleetKind = "incident"             // an incident
	FleetKindRunbook            FleetKind = "runbook"              // a runbook application, proof or revision
	FleetKindMaintenance        FleetKind = "maintenance"          // a maintenance schedule
	FleetKindDeployHead         FleetKind = "deploy_head"          // a repo's head the release gate looks at
	FleetKindAlertSource        FleetKind = "alert_source"         // an alert source
	FleetKindRegistryPush       FleetKind = "registry_push"        // a push of a pipeline image to an external registry
	FleetKindTurnSnapshot       FleetKind = "turn_snapshot"        // one turn's snapshots of one repo
	FleetKindReviewRound        FleetKind = "review_round"         // a review round
	FleetKindReviewComment      FleetKind = "review_comment"       // an inline review comment
	FleetKindReviewGuide        FleetKind = "review_guide"         // a Change Guide
	FleetKindEpicMerge          FleetKind = "epic_merge"           // a child's fan-in to its epic
	FleetKindEpicSync           FleetKind = "epic_sync"            // an epic's sync with its default branch
	FleetKindEpicFinal          FleetKind = "epic_final"           // an epic's final gate
)

type FleetUpdatePayload struct {
	Kind    FleetKind `json:"kind"`
	Worker  any       `json:"worker,omitzero"`
	Task    any       `json:"task,omitzero"`
	Event   any       `json:"event,omitzero"`
	Project any       `json:"project,omitzero"`
	Repo    any       `json:"repo,omitzero"`
	Issue   any       `json:"issue,omitzero"`
	// IssueEdge carries a blocked_by edge when Kind is "issue_edge" or "issue_edge_deleted".
	IssueEdge any `json:"issue_edge,omitzero"`
	// Audit carries a new fleet audit log entry when Kind is "audit" (additive).
	Audit any `json:"audit,omitzero"`
	// Accounts carries a worker's agent accounts when Kind is "agent_accounts" (additive).
	Accounts any `json:"accounts,omitzero"`
	// Subscriptions carries the hub's subscriptions metadata list when Kind is "subscriptions".
	Subscriptions any `json:"subscriptions,omitzero"`
	// AgentProfiles carries the hub Agent Profiles list when Kind is "agent_profiles".
	AgentProfiles any `json:"agent_profiles,omitzero"`
	// ChatSession carries a created/updated chat (status, title, settings) when Kind is
	// "chat_session"; "chat_session_deleted" uses DeletedID (additive).
	ChatSession any    `json:"chat_session,omitzero"`
	DeletedID   string `json:"deleted_id,omitempty"`
	// WorkerID names the worker for worker-scoped kinds such as "agent_accounts" (additive).
	WorkerID string `json:"worker_id,omitempty"`
	// Human control kinds: "fleet_event" (FleetEvent), "hold" (Hold), "request"
	// (Request) and "pause" (Pause, the fleet-wide Pause everything state).
	FleetEvent any `json:"fleet_event,omitzero"`
	Hold       any `json:"hold,omitzero"`
	Request    any `json:"request,omitzero"`
	Pause      any `json:"pause,omitzero"`
	// Override carries an override request (break-glass) when Kind is "override"; Veto a
	// veto with its acknowledgement state when Kind is "veto".
	Override any `json:"override,omitzero"`
	Veto     any `json:"veto,omitzero"`
	// Question carries a question (with its side conversation) when Kind is "question".
	Question any `json:"question,omitzero"`
	// Activity carries a SessionActivity when Kind is "activity".
	Activity any `json:"activity,omitzero"`
	// Review carries a store.Review (decision, Expedite) when Kind is "review".
	Review any `json:"review,omitzero"`
	// ObservedAdopt carries an ObservedAdoptUpdate when Kind is "observed_adopt".
	ObservedAdopt any `json:"observed_adopt,omitzero"`
	// Device carries a signed-in device (Settings → Devices) when Kind is "device";
	// "device_revoked" uses DeletedID.
	Device any `json:"device,omitzero"`
	// ShellReminder carries a "shells left running" Needs-you item when Kind is
	// "shell_reminder" (resolved: true when it is gone).
	ShellReminder any `json:"shell_reminder,omitzero"`
	// Autopilot carries the fleet/project autopilot snapshot when Kind is "autopilot".
	Autopilot any `json:"autopilot,omitzero"`
	// Directive carries a policy directive when Kind is "directive".
	Directive any `json:"directive,omitzero"`
	// PolicyProposal carries an Orchestrator set_policy approval card when Kind is "policy_proposal".
	PolicyProposal any `json:"policy_proposal,omitzero"`
	// Labels carries one machine's operator labels (WorkerID) when Kind is "machine_labels";
	// MachineGroups every saved group when Kind is "machine_groups"; ChatScope an Orchestrator
	// chat's machines when Kind is "chat_scope" (SYR-FJA2T), or an issue's Run on when Kind
	// is "issue_scope" (SYR-0M4QQ).
	Labels        any `json:"labels,omitzero"`
	MachineGroups any `json:"machine_groups,omitzero"`
	ChatScope     any `json:"chat_scope,omitzero"`
	// PipelineRun carries a pipeline run with its steps (no output tails) when Kind is
	// "pipeline_run".
	PipelineRun any `json:"pipeline_run,omitzero"`
	// Deploy carries a deploy with what it changes and its targets (deploy.DeployView)
	// when Kind is "deploy"; Environment an environment with its targets and secret set
	// names and keys, never values (deploy.EnvironmentView; {id, project_id, deleted} once
	// deleted) when Kind is "environment"; Release a release when Kind is "release".
	Deploy      any `json:"deploy,omitzero"`
	Environment any `json:"environment,omitzero"`
	Release     any `json:"release,omitzero"`
	// Incident carries an incident (incident.Incident) when Kind is "incident".
	Incident any `json:"incident,omitzero"`
	// Runbook (kind "runbook") is {application: runbook.ApplicationView}, {proof:
	// runbook.Proof} or {revision: runbook.Revision} (docs/design/runbooks.md).
	Runbook any `json:"runbook,omitzero"`
	// Maintenance (kind "maintenance") is {schedule: maintenance.ScheduleView} or {deleted:
	// <schedule id>} (docs/design/maintenance.md).
	Maintenance any `json:"maintenance,omitzero"`
	// DeployHead carries a repo's head the release gate looks at, with its external CI
	// (deploy.Head) when Kind is "deploy_head"; AlertSource an alert source after a poll or
	// a change (alert.AlertSource, never its credentials) when Kind is "alert_source";
	// RegistryPush a push of a pipeline image to an external registry (registry.ImagePush)
	// when Kind is "registry_push".
	DeployHead   any `json:"deploy_head,omitzero"`
	AlertSource  any `json:"alert_source,omitzero"`
	RegistryPush any `json:"registry_push,omitzero"`
	// Person carries a login's display name when Kind is "person" (SYR-98VFV).
	Person any `json:"person,omitzero"`
	// Stall carries a session's stall state (stall.SessionStall) when Kind is "stall";
	// "stall_deleted" uses DeletedID (the chat id).
	Stall any `json:"stall,omitzero"`
	// TurnSnapshot carries one turn's snapshots of one repo (snapshot.RepoView) when Kind
	// is "turn_snapshot" (docs/design/snapshots.md).
	TurnSnapshot any `json:"turn_snapshot,omitzero"`
	// ReviewRound, ReviewComment and ReviewGuide carry a review round, an inline comment
	// and a Change Guide when Kind is "review_round", "review_comment" or "review_guide"
	// (docs/design/review.md).
	ReviewRound   any `json:"review_round,omitzero"`
	ReviewComment any `json:"review_comment,omitzero"`
	ReviewGuide   any `json:"review_guide,omitzero"`
	// EpicMerge, EpicSync and EpicFinal carry a child's fan-in, an epic's sync with its
	// default branch and its final gate when Kind is "epic_merge", "epic_sync" or
	// "epic_final" (docs/design/epic-consolidator.md).
	EpicMerge any `json:"epic_merge,omitzero"`
	EpicSync  any `json:"epic_sync,omitzero"`
	EpicFinal any `json:"epic_final,omitzero"`
}

// Policy directive kinds.
const (
	DirectiveKindMachinePause    = "machine.pause"
	DirectiveKindMachineThrottle = "machine.throttle"
	DirectiveKindMachineDrain    = "machine.drain"
	DirectiveKindAutopilotPause  = "autopilot.pause"
	DirectiveKindProviderDisable = "provider.disable"
	// DirectiveKindMachineGuardrails sets a machine's guardrail mode
	// (docs/design/guardrails.md). The newest active one wins.
	DirectiveKindMachineGuardrails = "machine.guardrails"
)

// WorkerDirectiveParams is the machine-facing copy of a directive's params.
// syred enforces pause, drain, the concurrency cap, the guardrail mode, and
// throttle CPU priority / cpu_ceiling_pct through its guardrails.
type WorkerDirectiveParams struct {
	MaxConcurrency *int `json:"max_concurrency,omitempty"`
	CPUCeilingPct  *int `json:"cpu_ceiling_pct,omitempty"`
	SuspendRunning bool `json:"suspend_running,omitzero"`
	// Guardrails is machine.guardrails' mode: passthrough, adaptive or adaptive_strict.
	Guardrails string `json:"guardrails,omitempty"`
}

// WorkerDirective is one active directive for the machine that receives it.
type WorkerDirective struct {
	ID     string                `json:"id"`
	SID    string                `json:"sid"`
	Kind   string                `json:"kind"`
	Until  *time.Time            `json:"until,omitzero"`
	Params WorkerDirectiveParams `json:"params"`
}

// WorkerDirectivesPayload replaces the daemon's directive set (empty clears it) and
// its machine policy (nil clears it).
type WorkerDirectivesPayload struct {
	Directives []WorkerDirective `json:"directives"`
	Policy     *MachinePolicy    `json:"policy,omitzero"`
	// PolicyLifts are policy rules approved break-glass overrides suspend until Until.
	PolicyLifts []PolicyLift `json:"policy_lifts,omitempty"`
	// AgentPins are the agent CLI pins in force on the machine (the fleet's with the
	// machine's own over them): syred turns a pinned agent's own self-updater off in the
	// sessions it launches.
	AgentPins AgentPins `json:"agent_pins,omitempty"`
}

// PolicyLift suspends machine policy rules until Until (an approved override).
type PolicyLift struct {
	OverrideSID string    `json:"override_sid"`
	Rules       []string  `json:"rules"`
	Until       time.Time `json:"until"`
}

// Machine roles (MachinePolicy.Role). Each role has default work classes
// (policy.DefaultAllowedWork) that an explicit AllowedWork replaces.
const (
	MachineRoleDedicated   = "dedicated"    // runs any work (the default)
	MachineRoleInteractive = "interactive"  // someone works here: automatic work waits while they use it; no deploys unless allowed
	MachineRoleServing     = "serving"      // runs deployed services: takes deploys and runs their checks, never agent sessions or pipeline runs
	MachineRoleControlOnly = "control_only" // runs no work: hub, phone, laptop on the go
)

// AdmissionMode is how the hub admits automatic work on a machine beyond its policy's
// own limits (MachinePolicy.Admission).
type AdmissionMode string

const (
	// AdmissionMeasured (the default, also ""): new automatic work also waits while the
	// machine's measured RAM headroom is below the work's launch reserve, while its load
	// is in the hold band, and for the launch pace after another start.
	AdmissionMeasured AdmissionMode = "measured"
	// AdmissionLimits: only the policy's own limits (max sessions, load average, CPU and
	// RAM reserves, quiet hours, Syre Share), the disk survival floor and a shed's
	// cooldown hold new work: for a machine whose work is light enough that the
	// estimates would only keep it idle. The guardrails still shed under real memory
	// pressure.
	AdmissionLimits AdmissionMode = "limits"
)

// Valid reports whether m is "" or one of the admission modes.
func (m AdmissionMode) Valid() bool {
	switch m {
	case "", AdmissionMeasured, AdmissionLimits:
		return true
	}
	return false
}

// Work classes (MachinePolicy.AllowedWork).
const (
	WorkChat     = "chat"     // an agent chat
	WorkTask     = "task"     // a dispatched task or terminal
	WorkIssue    = "issue"    // an issue run (task or chat working an issue)
	WorkPipeline = "pipeline" // a pipeline run: build and test steps at a commit (docs/design/factory.md)
	WorkDeploy   = "deploy"   // applying a release to the machine (docs/design/factory.md)
)

// WorkClasses is every work class, in the order the UI lists them.
var WorkClasses = []string{WorkChat, WorkTask, WorkIssue, WorkPipeline, WorkDeploy}

// MachinePolicy is a machine's standing rules for new work, set by the user in the UI
// or CLI (audited) and enforced twice: the hub admits no work that breaks it, and the
// daemon refuses such work even if the hub is wrong. MCP reads it but cannot change
// it; set_policy tightens through timed directives on top (docs/plan.md, Phase 8).
// Zero values mean no rule.
type MachinePolicy struct {
	Role string `json:"role,omitempty"`
	// MaxSessions caps the managed sessions hosted at once.
	MaxSessions int `json:"max_sessions,omitempty"`
	// MaxLoadAvg refuses new work while the 1-minute load average is above it (Linux,
	// macOS; Windows has no load average).
	MaxLoadAvg float64 `json:"max_loadavg,omitempty"`
	// ReserveCPU keeps cores for the user: new work waits while the load average is
	// above the core count minus ReserveCPU.
	ReserveCPU float64 `json:"reserve_cpu,omitempty"`
	// MinFreeRAMMB and ReserveRAMMB are kept free on top of the guardrails' survival
	// reserve, never instead of it: new work waits while available memory is below
	// survival reserve + both, and the guardrails' watchdog trips at that floor too.
	MinFreeRAMMB int `json:"min_free_ram_mb,omitempty"`
	ReserveRAMMB int `json:"reserve_ram_mb,omitempty"`
	// QuietHours are windows when the machine accepts no new work, in TimeZone (an IANA
	// name, required with quiet hours).
	QuietHours []QuietWindow `json:"quiet_hours,omitempty"`
	TimeZone   string        `json:"time_zone,omitempty"`
	// AllowedWork limits the work classes the machine runs (empty: the role's defaults,
	// policy.DefaultAllowedWork).
	AllowedWork []string `json:"allowed_work,omitempty"`
	// SharePct is the Syre Share availability dial (0..100; nil = 100% Dedicated).
	// Compiles deterministically into RAM/CPU reserves (SYR-6KKCC); 0 pauses the machine.
	SharePct *int `json:"share_pct,omitempty"`
	// BoostWhenAway promotes effective_share_pct to AwaySharePct (default 100) after
	// AwayAfterS (default 300s) of user input inactivity (UserIdleS).
	BoostWhenAway bool `json:"boost_when_away,omitempty"`
	AwaySharePct  int  `json:"away_share_pct,omitempty"`
	AwayAfterS    int  `json:"away_after_s,omitempty"`
	// Admission is how the hub admits automatic work here beyond the limits above
	// ("": AdmissionMeasured).
	Admission AdmissionMode `json:"admission,omitempty"`
	// WorkspaceRoots overrides or adds per-machine workspace root directories
	// (e.g. "~/Projects", "D:\code") used by syred's Auto-mode workspace-root sandbox
	// guard on this host (SYR-QMZXW). Never allows $HOME, /, or drive roots.
	WorkspaceRoots []string `json:"workspace_roots,omitempty"`
	// AgentUpdatePin pins agents' CLIs on this machine (agent CLI updates); an agent's pin
	// here replaces the fleet-wide one.
	AgentUpdatePin AgentPins `json:"agent_update_pin,omitempty"`
}

// QuietWindow is a daily window, "22:00" to "07:00" (an end before the start runs past
// midnight). Days, when set, are the days the window starts on ("mon" … "sun").
type QuietWindow struct {
	Start string   `json:"start"`
	End   string   `json:"end"`
	Days  []string `json:"days,omitempty"`
}

type GitChangedFile struct {
	Path    string `json:"path"`
	Status  string `json:"status"` // "M", "A", "D", "??", etc.
	Added   int    `json:"added"`
	Deleted int    `json:"deleted"`
	Diff    string `json:"diff,omitempty"`
}

type GitInspectRequest struct {
	Workdir string `json:"workdir"`
}

type GitInspectResult struct {
	IsGitRepo         bool             `json:"is_git_repo"`
	Branch            string           `json:"branch,omitempty"`
	EffectiveDir      string           `json:"effective_dir,omitempty"`
	IsManagedCheckout bool             `json:"is_managed_checkout"`
	Added             int              `json:"added"`
	Deleted           int              `json:"deleted"`
	Files             []GitChangedFile `json:"files"`
	Commits           []string         `json:"commits,omitempty"`
	Error             string           `json:"error,omitempty"`
}

type GitCommitRequest struct {
	Workdir  string `json:"workdir"`
	Message  string `json:"message"`
	StageAll bool   `json:"stage_all"`
}

type GitCommitResult struct {
	OK        bool   `json:"ok"`
	CommitSHA string `json:"commit_sha,omitempty"`
	Summary   string `json:"summary,omitempty"`
	Error     string `json:"error,omitempty"`
}

// Plain-git delivery operations (SYR-H50YW) run on the daemon that owns the checkout,
// using that machine's git credentials.
const (
	MsgGitInfo        = "git.info"
	MsgGitInfoResult  = "git.info.result"
	MsgGitPush        = "git.push"
	MsgGitPushResult  = "git.push.result"
	MsgGitMerge       = "git.merge"
	MsgGitMergeResult = "git.merge.result"
)

type GitInfoRequest struct {
	Workdir string `json:"workdir"`
}

type GitInfoResult struct {
	OK            bool   `json:"ok"`
	IsGitRepo     bool   `json:"is_git_repo"`
	Branch        string `json:"branch,omitempty"`
	DefaultBranch string `json:"default_branch,omitempty"`
	RemoteName    string `json:"remote_name,omitempty"`
	RemoteURL     string `json:"remote_url,omitempty"`
	HasRemote     bool   `json:"has_remote"`
	Dirty         bool   `json:"dirty"`
	Error         string `json:"error,omitempty"`
}

type GitPushRequest struct {
	Workdir string `json:"workdir"`
	// Branch to push ("" = current branch of Workdir).
	Branch string `json:"branch,omitempty"`
	// Remote name (default "origin"). Ignored when RemoteURL is set.
	Remote string `json:"remote,omitempty"`
	// RemoteURL pushes directly to a URL (e.g. a user's fork when upstream is read-only).
	RemoteURL string `json:"remote_url,omitempty"`
	// CommitMessage: when non-empty and the working tree has uncommitted changes, stage
	// and commit them before pushing.
	CommitMessage string `json:"commit_message,omitempty"`
	// RebaseOnto and StackBaseSHA, when both set, rebase the branch onto RebaseOnto
	// (replaying commits after StackBaseSHA) before pushing with --force-with-lease.
	RebaseOnto   string `json:"rebase_onto,omitempty"`
	StackBaseSHA string `json:"stack_base_sha,omitempty"`
}

type GitPushResult struct {
	OK        bool   `json:"ok"`
	Branch    string `json:"branch,omitempty"`
	RemoteURL string `json:"remote_url,omitempty"`
	HeadSHA   string `json:"head_sha,omitempty"`
	Error     string `json:"error,omitempty"`
}

type GitMergeRequest struct {
	Workdir string `json:"workdir"`
	// SourceBranch is the task branch to merge ("" = current branch of Workdir).
	SourceBranch string `json:"source_branch,omitempty"`
	// TargetBranch is the branch to merge into ("" = repo default branch).
	TargetBranch string `json:"target_branch,omitempty"`
	// Style is "squash" (default), "merge", or "rebase".
	Style string `json:"style,omitempty"`
	// Push pushes TargetBranch to Remote (default "origin") after merging when a remote exists.
	Push   bool   `json:"push"`
	Remote string `json:"remote,omitempty"`
	// CommitMessage is used for squash/merge commits (and auto-committing dirty checkout changes).
	CommitMessage string `json:"commit_message,omitempty"`
	// TaskSID is the short task ID used to name syre/merged/<sid> if the local target
	// branch is checked out with uncommitted changes.
	TaskSID string `json:"task_sid,omitempty"`
	// StackBaseSHA, when set on a stacked issue whose blockers have already merged into
	// TargetBranch, rebases commits after StackBaseSHA onto TargetBranch before merging.
	StackBaseSHA string `json:"stack_base_sha,omitempty"`
}

type GitMergeResult struct {
	OK            bool     `json:"ok"`
	Merged        bool     `json:"merged"`
	Pushed        bool     `json:"pushed"`
	Conflict      bool     `json:"conflict,omitzero"`
	ConflictFiles []string `json:"conflict_files,omitempty"`
	TargetBranch  string   `json:"target_branch,omitempty"`
	MergeSHA      string   `json:"merge_sha,omitempty"`
	// MergedBranch is set when the local target branch was checked out dirty and the
	// merge result was left on syre/merged/<sid> instead of touching the checkout.
	MergedBranch string `json:"merged_branch,omitempty"`
	// LocalBehind is true when the merge was pushed to the remote while the local target
	// branch was left untouched because it is checked out (in the user's checkout or a
	// git worktree of it).
	LocalBehind bool `json:"local_behind,omitzero"`
	// Message carries a human-readable outcome notice (e.g. local behind or merged branch).
	Message string `json:"message,omitempty"`
	Error   string `json:"error,omitempty"`
}

// GitCheckoutCleanupRequest asks syred to remove the checkout Syre made at Workdir
// (<workdir root>/.syre/checkouts/<sid>/<repo>; anything else is refused). Its branch is
// kept in the repository it was cloned from; the <sid> directory goes once empty.
type GitCheckoutCleanupRequest struct {
	Workdir string `json:"workdir"`
}

type GitCheckoutCleanupResult struct {
	OK    bool   `json:"ok"`
	Error string `json:"error,omitempty"`
}

// CheckpointCreateRequest asks syred to snapshot Workdir under refs/syre/decisions/<QuestionSID>.
type CheckpointCreateRequest struct {
	Workdir     string `json:"workdir"`
	QuestionSID string `json:"question_sid"`
}

// CheckpointCreateResult returns the private git ref and commit SHA of the decision checkpoint.
type CheckpointCreateResult struct {
	OK    bool   `json:"ok"`
	Ref   string `json:"ref,omitempty"`
	SHA   string `json:"sha,omitempty"`
	Error string `json:"error,omitempty"`
}

// CheckpointRevertRequest asks syred to reset Workdir cleanly to the decision checkpoint Ref.
type CheckpointRevertRequest struct {
	Workdir string `json:"workdir"`
	Ref     string `json:"ref"`
}

// CheckpointRevertResult reports whether reverting Workdir to the decision checkpoint succeeded.
type CheckpointRevertResult struct {
	OK    bool   `json:"ok"`
	Error string `json:"error,omitempty"`
}

type FSEntry struct {
	Name      string `json:"name"`
	Path      string `json:"path"`
	IsDir     bool   `json:"is_dir"`
	IsGitRepo bool   `json:"is_git_repo,omitzero"`
}

type FSListRequest struct {
	Path     string `json:"path"`
	Prefix   string `json:"prefix,omitempty"`
	DirsOnly bool   `json:"dirs_only"`
}

type FSListResult struct {
	CurrentDir string    `json:"current_dir"`
	ParentDir  string    `json:"parent_dir,omitempty"`
	Entries    []FSEntry `json:"entries"`
	Error      string    `json:"error,omitempty"`
}

// FSRootsRequest lists a session's folders (its cwd, workdir, checkouts).
type FSRootsRequest struct {
	Dirs []string `json:"dirs"`
}

// FSRoot is a git repo a session works in: Path its toplevel, Name the main repo's
// folder name (also for a linked git worktree).
type FSRoot struct {
	Path string `json:"path"`
	Name string `json:"name"`
}

// FSRootsResult is the worker user's home and the repos of the requested folders.
type FSRootsResult struct {
	Home  string   `json:"home"`
	Roots []FSRoot `json:"roots"`
	Error string   `json:"error,omitempty"`
}

// FSReadRequest reads Path on the worker for metadata and redacted text preview. The
// read is governed by OS permissions and, when configured, confined to the daemon's
// allowed_roots. Original file bytes travel over StreamKindFSRead on the bulk channel.
type FSReadRequest struct {
	Path string `json:"path"`
}

// FS read failures (FSReadResult.Code, FSImageResult.Code).
const (
	FSReadOutside  = "outside"
	FSReadNotFound = "not_found"
	FSReadIsDir    = "is_dir"
	FSReadInvalid  = "invalid"
	FSReadTooLarge = "too_large"
)

// FSReadResult describes the current file. Content is a redacted text preview with a
// ToolFileReadMax limit. Version ties a subsequent StreamKindFSRead pull to the
// inspected size and modification time.
type FSReadResult struct {
	Path      string `json:"path"`
	MediaType string `json:"media_type,omitempty"`
	Modified  string `json:"modified,omitempty"`
	Version   string `json:"version,omitempty"`
	Content   string `json:"content,omitempty"`
	Size      int64  `json:"size"`
	Truncated bool   `json:"truncated"`
	Binary    bool   `json:"binary"`
	Code      string `json:"code,omitempty"`
	Error     string `json:"error,omitempty"`
}

// FSImageRequest reads an image file at Path up to MaxBytes (default ChatImageMax),
// confined like FSReadRequest (OS permissions and the daemon's allowed_roots).
type FSImageRequest struct {
	Path     string `json:"path"`
	MaxBytes int64  `json:"max_bytes,omitzero"`
}

// FSImageResult is an image file's bytes and MIME type, or a failure Code (FSRead*).
type FSImageResult struct {
	Path      string `json:"path"`
	MediaType string `json:"media_type,omitempty"`
	Data      []byte `json:"data,omitempty"`
	Size      int64  `json:"size"`
	Code      string `json:"code,omitempty"`
	Error     string `json:"error,omitempty"`
}

// CheckoutScanRequest asks syred for the checkouts under RootPath (default: its workdir
// root): Syre's own (<root>/.syre/checkouts/<sid>/<repo>) and, with Query, other git
// repositories whose name contains it.
type CheckoutScanRequest struct {
	RootPath string `json:"root_path,omitempty"`
	Query    string `json:"query,omitempty"` // optional substring filter (e.g. "epic-123" or "123")
}

// ScanMatchKind is what a CheckoutScanMatch found.
type ScanMatchKind string

const (
	// ScanSyreCheckout: a checkout Syre made (removable).
	ScanSyreCheckout ScanMatchKind = "syre_checkout"
	// ScanGitRepo: another git repository or worktree whose name matched the query (never
	// removed by Syre).
	ScanGitRepo ScanMatchKind = "git_repo"
)

// CheckoutScanMatch is one checkout found: RepoRoot is the repository a Syre checkout
// was cloned from.
type CheckoutScanMatch struct {
	Path      string        `json:"path"`
	RepoRoot  string        `json:"repo_root,omitempty"`
	Branch    string        `json:"branch,omitempty"`
	Kind      ScanMatchKind `json:"kind"`
	Removable bool          `json:"removable"`
}

type CheckoutScanResult struct {
	RootPath string              `json:"root_path"`
	Matches  []CheckoutScanMatch `json:"matches"`
	Error    string              `json:"error,omitempty"`
}

// IsTerminalTaskStatus reports whether a task status is final.
func IsTerminalTaskStatus(status TaskStatus) bool {
	switch status {
	case TaskStatusCompleted, TaskStatusFailed, TaskStatusCanceled:
		return true
	case TaskStatusQueued, TaskStatusAssigned, TaskStatusRunning, TaskStatusIdle, TaskStatusWaitingInput, TaskStatusSuspended:
		return false
	}
	return false
}

// Host wake lock (Keep Awake) control plane.
const (
	// MsgHostWakeLock (hub → worker) asks syred to hold or release an OS-level
	// idle-sleep inhibitor. syred answers with MsgHostWakeLockState.
	MsgHostWakeLock = "host.wakelock"
	// MsgHostWakeLockState (worker → hub) reports the current wake lock state. syred
	// sends it right after every worker.hello (so the hub learns the state after a
	// reconnect) and whenever the state changes.
	MsgHostWakeLockState = "host.wakelock.state"
)

// HostWakeLockPayload is the hub → worker request carried by MsgHostWakeLock.
type HostWakeLockPayload struct {
	Enabled bool   `json:"enabled"`
	Reason  string `json:"reason,omitempty"`
}

// HostWakeLockState is the worker → hub report carried by MsgHostWakeLockState.
type HostWakeLockState struct {
	// Active reports whether an inhibitor is currently held.
	Active bool `json:"active"`
	// Method names the mechanism: "caffeinate", "systemd-inhibit" or
	// "SetThreadExecutionState" (empty when the platform has none).
	Method string `json:"method,omitempty"`
	// Error explains why the last enable request failed or why a held lock was lost.
	Error string `json:"error,omitempty"`
	// Reason echoes the reason the current lock was taken with.
	Reason string `json:"reason,omitempty"`
	// Since is when the current lock was acquired (nil while inactive).
	Since *time.Time `json:"since,omitzero"`
}

// LinkCompresses reports whether a worker link compresses its messages (SYR-SFYXV):
// permessage-deflate with context takeover on ssh and outbound links, where JSON
// (hello state, spool replays, transcripts, terminal output) shrinks 5-10x over a WAN
// or tailnet; never on the local unix socket, where it would only cost CPU. The
// accepting side always allows it, so the dialing side decides.
func LinkCompresses(transport string) bool {
	return transport == "ssh" || transport == "outbound"
}
