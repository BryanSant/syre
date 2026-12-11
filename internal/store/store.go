package store

import (
	"context"
	"encoding/json/v2"
	"errors"
	"slices"
	"time"

	"github.com/BryanSant/syre/internal/audit"
	"github.com/BryanSant/syre/internal/ids"
	"github.com/BryanSant/syre/internal/protocol"
)

var (
	ErrNotFound         = errors.New("record not found")
	ErrProtectedDefault = errors.New("cannot delete built-in default resource")
	// ErrConflict is a unique name already in use.
	ErrConflict = errors.New("name already in use")
	// ErrMachineHasCredential: a join code cannot take over a machine that holds an
	// active credential (JoinMachine).
	ErrMachineHasCredential = errors.New("this machine already has a credential")
)

const (
	DefaultProjectID = ids.DefaultProjectID
)

// WorkerStatus is whether a machine's syred is connected to the hub (Worker.Status).
type WorkerStatus string

const (
	WorkerOnline  WorkerStatus = "online"
	WorkerOffline WorkerStatus = "offline"
)

type Worker struct {
	ID             string                  `json:"id"`
	SID            string                  `json:"sid"`
	Name           string                  `json:"name"`
	HostGroup      string                  `json:"host_group"`
	OS             string                  `json:"os"`
	Arch           string                  `json:"arch"`
	Isolation      string                  `json:"isolation"` // "vm", "container", "host"
	PermissionMode protocol.PermissionMode `json:"permission_mode"`
	Agents         []string                `json:"agents"`
	Tags           map[string]string       `json:"tags"`
	Status         WorkerStatus            `json:"status"`
	LastSeenAt     time.Time               `json:"last_seen_at"`
	FactsJSON      string                  `json:"facts_json,omitempty"`
	FactsUpdatedAt *time.Time              `json:"facts_updated_at,omitzero"`
	// Version is the syred build version last reported in worker.hello.
	Version string `json:"version,omitempty"`

	// Launch is how the hub (re)starts this machine's syred: LaunchManual (""),
	// LaunchLocal or LaunchSSH, which also picks the transport (local socket, SSH, or
	// outbound for manual). SSHTarget is what an SSH (re)start and the SSH transport
	// use. The fields are set by EnsureWorker/SetWorkerLaunchState, never by UpsertWorker,
	// so a worker.hello keeps them.
	Launch      string     `json:"launch,omitempty"`
	SSHTarget   string     `json:"ssh_target,omitempty"`
	LaunchState string     `json:"launch_state,omitempty"` // "" | "starting" | "failed"
	LaunchError string     `json:"launch_error,omitempty"`
	LaunchAt    *time.Time `json:"launch_at,omitzero"`

	// Host-proxied guest fields (Launch == LaunchGuest, docs/design/guest-machines.md).
	// ParentWorkerID is empty when the guest is hosted directly by the local hub.
	ParentWorkerID string `json:"parent_worker_id,omitempty"`
	GuestKind      string `json:"guest_kind,omitempty"`
	GuestTarget    string `json:"guest_target,omitempty"`

	// Drained machines finish their current work and receive nothing new (persisted).
	Drained   bool       `json:"drained"`
	DrainedAt *time.Time `json:"drained_at,omitzero"`

	// DefaultShell is the operator's preferred terminal shell ID for this machine
	// (e.g. "git-bash", "pwsh", "powershell", "zsh", "bash", "fish"); "" = worker default.
	DefaultShell string `json:"default_shell,omitempty"`

	// AgentsUseGitBash, on Windows machines with Git Bash installed, asks supported
	// agent drivers to point their shell tool at Git Bash (default true).
	AgentsUseGitBash bool `json:"agents_use_git_bash"`

	// PolicyJSON is the machine policy (protocol.MachinePolicy) the user set; "" = none.
	PolicyJSON string `json:"policy_json,omitempty"`
}

// MachineCredential is one syred credential (SYR-RK9YD). The secret itself is never
// stored, only its hash (see internal/auth). A credential authenticates exactly its
// machine (WorkerID).
type MachineCredential struct {
	ID            string     `json:"id"`
	SID           string     `json:"sid"`
	WorkerID      string     `json:"worker_id"`
	Source        string     `json:"source"` // MachineCredJoin, MachineCredRotate, MachineCredGit
	CreatedAt     time.Time  `json:"created_at"`
	LastUsedAt    *time.Time `json:"last_used_at,omitzero"`
	RevokedAt     *time.Time `json:"revoked_at,omitzero"`
	RevokedReason string     `json:"revoked_reason,omitempty"`
}

// Machine credential sources: how the credential reached the machine.
const (
	MachineCredJoin   = "join"   // traded for a join code (syred join)
	MachineCredRotate = "rotate" // pushed to a connected syred by a rotation
	// MachineCredGit: minted for a machine the hub attaches to itself (no join), sent
	// over its link when it links, for git to fetch and push the hub's hosted repos.
	MachineCredGit = "git"
)

// MachineJoinCode is a short-lived, single-use code a machine trades for a credential.
// Only the code's hash is stored.
type MachineJoinCode struct {
	ID        string     `json:"id"`
	CreatedBy string     `json:"created_by,omitempty"`
	CreatedAt time.Time  `json:"created_at"`
	ExpiresAt time.Time  `json:"expires_at"`
	UsedAt    *time.Time `json:"used_at,omitzero"`
	WorkerID  string     `json:"worker_id,omitempty"`
}

// Worker launch modes and states (workers.launch / workers.launch_state).
const (
	LaunchManual = ""
	LaunchLocal  = "local"
	LaunchSSH    = "ssh"
	LaunchGuest  = "guest"

	LaunchStateNone     = ""
	LaunchStateStarting = "starting"
	LaunchStateFailed   = "failed"
)

// MemoryEntry persists compact Orchestrator fleet/thread/project state in SQLite across context resets.
type MemoryEntry struct {
	ID        string    `json:"id"`
	Scope     string    `json:"scope"` // "fleet" | "session:<id>" | "project:<id>"
	Key       string    `json:"key"`
	Summary   string    `json:"summary"`
	MetaJSON  string    `json:"meta_json,omitempty"`
	UpdatedAt time.Time `json:"updated_at"`
}

// Project is a conceptual product owning a repo registry, work hierarchy, and defaults
// (docs/design/work.md).
type Project struct {
	ID        string `json:"id"`
	SID       string `json:"sid"`
	Name      string `json:"name"`
	IsDefault bool   `json:"is_default"`
	// Headline is the project's current goal as the orchestrator states it ("" = none;
	// the UI falls back to facts). HeadlineAt is when it was set.
	Headline        string         `json:"headline,omitempty"`
	HeadlineAt      *time.Time     `json:"headline_at,omitzero"`
	Autonomy        AutonomyPolicy `json:"autonomy,omitzero"`
	Autopilot       bool           `json:"autopilot"`
	AutopilotPaused bool           `json:"autopilot_paused"`
	DeliveryMode    DeliveryMode   `json:"delivery_mode,omitempty"`
	MergeStyle      string         `json:"merge_style,omitempty"`
	// MaxConcurrent caps the project's tasks and issue runs at once (0 = no cap; SYR-WZGZ6).
	MaxConcurrent int `json:"max_concurrent,omitzero"`
	// ContainerImage / Containerfile opt the project into hermetic_container: its
	// sessions run in this image (a reference), or in one built from this Containerfile
	// (a path in the repo), with the host's agent and login mounted in (SYR-4HJ5Q).
	ContainerImage string `json:"container_image,omitempty"`
	Containerfile  string `json:"containerfile,omitempty"`
	// BranchTemplate names the branches Syre suggests for this project's work
	// (internal/branchtpl; "" = the fleet default; SYR-3XZER).
	BranchTemplate string `json:"branch_template,omitempty"`
	// DispatchUnit overrides the fleet dispatch_unit ("initiative" | "epic" | "issue";
	// "" inherits the fleet default; SYR-RMP1P).
	DispatchUnit string `json:"dispatch_unit,omitempty"`
	// EpicAffinity overrides the fleet epic_affinity (nil inherits the fleet default; SYR-RMP1P).
	EpicAffinity *bool `json:"epic_affinity,omitzero"`
	// RoutingPolicy overrides fleet per-stage model/subscription routing rules (nil inherits fleet default; SYR-7PHCM).
	RoutingPolicy *RoutingPolicy `json:"routing_policy,omitzero"`
	// RecoveryPolicy overrides fleet per-category failure recovery ladders (nil inherits fleet default; SYR-8D5WZ).
	RecoveryPolicy *RecoveryPolicy `json:"recovery_policy,omitzero"`
	CreatedAt      time.Time       `json:"created_at"`
}

// Repo is a fleet-wide repository registry entry keyed by RemoteURL (docs/design/work.md),
// linked many-to-many to Projects via project_repos; ProjectIDs holds all linked project IDs.
// Per-machine checkouts are reported as daemon facts, not stored here.
type Repo struct {
	ID         string   `json:"id"`
	SID        string   `json:"sid"`
	ProjectIDs []string `json:"project_ids"`
	Name       string   `json:"name"`
	// Identity is what the repo is known by: its remote URL, or the hub that hosts it
	// (RemoteURL is then empty; machines get a URL on the hub's current address).
	Identity      RepoIdentity `json:"identity"`
	RemoteURL     string       `json:"remote_url"`
	DefaultBranch string       `json:"default_branch,omitempty"`
	// Pipeline is the repo's hub-stored pipeline (TOML, internal/pipeline/spec) for a repo
	// that cannot carry .syre/pipeline.toml (someone else's repo). "" = the repo's own
	// file, if any.
	Pipeline     string       `json:"pipeline,omitempty"`
	DeliveryMode DeliveryMode `json:"delivery_mode,omitempty"`
	MergeStyle   string       `json:"merge_style,omitempty"`
	CreatedAt    time.Time    `json:"created_at"`
}

// ConversationChange says how an external session's report relates to the conversation
// its row showed until now (UpsertExternalTask). A row is an agent process, and its
// title, summary, git summary and start belong to the conversation it shows.
type ConversationChange string

const (
	// ConversationSame: the conversation the row showed. An empty title, summary or git
	// summary in the report keeps the row's.
	ConversationSame ConversationChange = "same"
	// ConversationUnused: a conversation that has taken no prompt yet (ready), so none
	// of those fields is its own: they are replaced, empty. The row keeps its start.
	ConversationUnused ConversationChange = "unused"
	// ConversationSwitched: the row's process moved to another conversation (/clear,
	// /resume). Those fields are replaced, even empty, and started_at starts again.
	ConversationSwitched ConversationChange = "switched"
)

// RepoIdentity is what a repo is known by.
type RepoIdentity string

const (
	// RepoIdentityRemote: the repo is its remote URL (a forge, another server, or a
	// path on a machine for a repo that lives only in checkouts).
	RepoIdentityRemote RepoIdentity = "remote"
	// RepoIdentityHosted: the hub hosts the repo (internal/githost). It has no remote URL
	// of its own: each machine is given one on the hub's current address when work is
	// dispatched, so a new hub address does not orphan it.
	RepoIdentityHosted RepoIdentity = "hosted"
)

// Valid reports whether i is a known identity.
func (i RepoIdentity) Valid() bool {
	switch i {
	case RepoIdentityRemote, RepoIdentityHosted:
		return true
	}
	return false
}

// Hosted reports whether the hub hosts the repo.
func (r Repo) Hosted() bool { return r.Identity == RepoIdentityHosted }

// HasProject reports whether the repo is linked to projectID.
func (r Repo) HasProject(projectID string) bool {
	if projectID == "" {
		return false
	}
	return slices.Contains(r.ProjectIDs, projectID)
}

// NonDefaultProjectIDs returns the unique non-default project IDs linked to this repo.
func (r Repo) NonDefaultProjectIDs() []string {
	ids := r.ProjectIDs
	var out []string
	seen := make(map[string]struct{}, len(ids))
	for _, pid := range ids {
		if pid == "" || pid == DefaultProjectID {
			continue
		}
		if _, ok := seen[pid]; ok {
			continue
		}
		seen[pid] = struct{}{}
		out = append(out, pid)
	}
	return out
}

// UnambiguousProjectID returns the repo's sole non-default project ID, or ("", false)
// when the repo belongs only to Ad-hoc or is shared across multiple non-default projects.
func (r Repo) UnambiguousProjectID() (string, bool) {
	nonDef := r.NonDefaultProjectIDs()
	if len(nonDef) == 1 {
		return nonDef[0], true
	}
	return "", false
}

// IgnoredRepo records a discovered repository key (normalized remote URL or checkout path)
// dismissed by the operator so discovery does not re-prompt for it.
type IgnoredRepo struct {
	Key       string    `json:"key"`
	RemoteURL string    `json:"remote_url,omitempty"`
	Path      string    `json:"path,omitempty"`
	CreatedAt time.Time `json:"created_at"`
}

type Task struct {
	ID                 string                  `json:"id"`
	SID                string                  `json:"sid"`
	ExternalID         string                  `json:"external_id,omitempty"` // worker's key for a discovered session
	WorkerID           string                  `json:"worker_id"`
	ProjectID          string                  `json:"project_id,omitempty"`
	RepoID             string                  `json:"repo_id,omitempty"`
	Agent              string                  `json:"agent"`
	Model              string                  `json:"model,omitempty"`
	SessionKind        string                  `json:"session_kind,omitempty"` // "chat" | "terminal"
	Workdir            string                  `json:"workdir"`
	EffectiveDir       string                  `json:"effective_dir"`
	Branch             string                  `json:"branch"`
	Mode               string                  `json:"mode"`   // "oneshot" | "interactive"
	Origin             string                  `json:"origin"` // "orchestrator" | "direct" | "scratch"
	PermissionMode     protocol.PermissionMode `json:"permission_mode"`
	OrphanPolicy       string                  `json:"orphan_policy"` // "fail" | "requeue"
	Prompt             string                  `json:"prompt"`
	Status             protocol.TaskStatus     `json:"status"`
	Summary            string                  `json:"summary"`
	GitSummaryJSON     string                  `json:"git_summary_json,omitempty"`
	DigestJSON         string                  `json:"digest_json,omitempty"`
	Followups          []TaskFollowup          `json:"followups,omitempty"`
	Checkouts          []TaskCheckout          `json:"checkouts,omitempty"`
	CheckoutsCleanedAt *time.Time              `json:"checkouts_cleaned_at,omitzero"`
	ExitCode           *int                    `json:"exit_code,omitzero"`
	// Cause attributes the last status transition.
	Cause *Cause `json:"cause,omitzero"`
	// SuspendedBy is "user" or "pause" while the task is suspended ("" otherwise).
	SuspendedBy string `json:"suspended_by"`
	// ParentChatID is the chat (orchestrator or agent) that dispatched the task.
	ParentChatID string `json:"parent_chat_id,omitempty"`
	// ParentTaskID is the owning parent task when an observed/external session was
	// spawned inside another session's process tree (e.g. claude driving grok).
	ParentTaskID string `json:"parent_task_id,omitempty"`
	// Title is a short name for the task; Narration the orchestrator's one-line "now"
	// (NarrationAt when it was set); IssueID/IssueTitle the ka issue it works on.
	Title       string     `json:"title,omitempty"`
	Narration   string     `json:"narration,omitempty"`
	NarrationAt *time.Time `json:"narration_at,omitzero"`
	IssueID     string     `json:"issue_id,omitempty"`
	IssueTitle  string     `json:"issue_title,omitempty"`
	// Keep: the user pinned the task, so retention never compacts it. CompactedAt is
	// when retention dropped its verbose events (milestones are kept).
	Keep        bool       `json:"keep"`
	CompactedAt *time.Time `json:"compacted_at,omitzero"`
	CreatedAt   time.Time  `json:"created_at"`
	StartedAt   *time.Time `json:"started_at,omitzero"`
	CompletedAt *time.Time `json:"completed_at,omitzero"`

	// PeakRSSMB and PeakCPUPct are the highest memory and CPU the task's processes
	// reached in a minute of metric history (0: never sampled).
	PeakRSSMB  uint64  `json:"peak_rss_mb,omitzero"`
	PeakCPUPct float64 `json:"peak_cpu_pct,omitzero"`

	// WorkKey is "the same kind of work" (project / epic or issue / repo [/ kind]),
	// set at dispatch (SYR-2BE8M); WorkKind the dispatcher's kind (build, test,
	// ml-train, review, …), "" when none was given.
	WorkKey  string `json:"work_key,omitempty"`
	WorkKind string `json:"work_kind,omitempty"`

	// Client is the app that started an observed session, as its agent records it
	// ("vscode-agent-host", "github/cli", ...); "" for Syre's own tasks or when unknown.
	Client string `json:"client,omitempty"`
	// ContinuedInTaskID is the observed session's row its conversation went on in
	// (claude moving it to a background session); "" when it didn't.
	ContinuedInTaskID string `json:"continued_in_task_id,omitempty"`

	// IssueFrom is the status a direct session found its issue in when it moved the
	// issue to running (SYR-80X5C); "" when it didn't move it.
	IssueFrom IssueStatus `json:"issue_from,omitempty"`

	// TurnEndedAt is when the last turn of a chat session the user started on an issue
	// ended, and AgentActiveAt when its agent last reported anything (an event from the
	// machine, written at most every 15 s and at every turn end).
	// Nil until the first turn ends or the agent first reports.
	TurnEndedAt   *time.Time `json:"turn_ended_at,omitzero"`
	AgentActiveAt *time.Time `json:"agent_active_at,omitzero"`
}

// TaskStartSpec is the persisted placement and launch specification of a task:
// the JSON-encoded worker selector and task.start payload, plus whether the
// worker was explicitly pinned (so requeue keeps it instead of clearing it).
type TaskStartSpec struct {
	SelectorJSON string `json:"selector_json,omitempty"`
	PayloadJSON  string `json:"payload_json,omitempty"`
	WorkerPinned bool   `json:"worker_pinned,omitzero"`
}

type TaskEvent struct {
	ID        int64     `json:"id"`
	TaskID    string    `json:"task_id"`
	Kind      string    `json:"kind"` // "milestone","tool_call","file_edit","control","error","exit"
	Message   string    `json:"message"`
	MetaJSON  string    `json:"meta_json,omitempty"`
	CreatedAt time.Time `json:"created_at"`
}

// AuditEvent is one operator control action in the fleet-wide audit log: who
// (User: the authenticated browser/Tailscale identity, "token" for admin bearer
// callers, "mcp" for MCP clients), what (Action, Message), when, and which host
// and task it touched. MetaJSON never carries secret values.
type AuditEvent struct {
	ID        int64        `json:"id"`
	CreatedAt time.Time    `json:"created_at"`
	User      string       `json:"user"`
	Source    audit.Source `json:"source,omitempty"`
	Action    string       `json:"action"` // e.g. "task.steer", "task.cancel", "task.take_control"
	WorkerID  string       `json:"worker_id,omitempty"`
	WorkerSID string       `json:"worker_sid,omitempty"`
	TaskID    string       `json:"task_id,omitempty"`
	TaskSID   string       `json:"task_sid,omitempty"`
	Message   string       `json:"message,omitempty"`
	MetaJSON  string       `json:"meta_json,omitempty"`
	// Cause attributes the action (actor kind, path, confidence, correlation).
	Cause *Cause `json:"cause,omitzero"`
}

// Machine vitals and load retention (SYR-WY5F2): raw samples, hourly roll-ups and daily
// roll-ups, each kept for a fixed time, so a machine never has more than ~4k rows.
const (
	// VitalsBucket is the raw tier's resolution: heartbeats within one bucket merge.
	VitalsBucket = 15 * time.Second
	// VitalsRawKeep, VitalsHourlyKeep and VitalsDailyKeep are how long each tier is kept.
	VitalsRawKeep    = 12 * time.Hour
	VitalsHourlyKeep = 30 * 24 * time.Hour
	VitalsDailyKeep  = 365 * 24 * time.Hour
	// VitalsHourly and VitalsDaily are the roll-up periods.
	VitalsHourly = time.Hour
	VitalsDaily  = 24 * time.Hour
)

// VitalsSample is one machine's raw vitals over one VitalsBucket: the mean of the N
// heartbeats in it, and the highest smoothed load with its cause.
type VitalsSample struct {
	WorkerID string
	At       time.Time // bucket start (UTC, a multiple of VitalsBucket)
	N        int
	CPU      float64 // %
	LoadAvg  float64 // OS load average
	Mem      float64 // MB used
	MemTotal uint64  // MB
	Swap     float64 // MB used
	// GPU is the mean GPU % of the GPUN heartbeats that carried one (nil: none did).
	GPU     *float64
	GPUN    int
	Load    float64 // mean smoothed load 0..1
	LoadMax float64
	Cause   string // load cause at LoadMax
	// SpoolSeq is the highest daemon spool seq folded into the sample (0: none): storing
	// it advances the worker's applied seq in the same transaction.
	SpoolSeq uint64
}

// VitalsStat is a metric's min, sample-weighted mean and max over a roll-up period.
type VitalsStat struct {
	Min, Avg, Max float64
}

// VitalsRollup is one machine's vitals over an hour or a day.
type VitalsRollup struct {
	WorkerID string
	Period   time.Duration // VitalsHourly or VitalsDaily
	At       time.Time     // period start (UTC)
	N        int           // heartbeats folded in
	CPU      VitalsStat
	LoadAvg  VitalsStat // OS load average
	Mem      VitalsStat
	MemTotal uint64
	Swap     VitalsStat
	GPU      *VitalsStat // nil when no heartbeat in the period had a GPU reading
	GPUN     int
	Load     VitalsStat
	Cause    string // load cause at Load.Max
}

// VitalsRollupResult counts what one RollupVitals run did.
type VitalsRollupResult struct {
	Hourly, Daily int   // roll-up rows written (recomputed)
	Pruned        int64 // rows deleted past their tier's retention
}

// AuditFilter selects audit events. Zero values mean "no filter". Results are
// newest first; BeforeID pages toward older rows and AfterID fetches newer ones.
type AuditFilter struct {
	WorkerID string
	TaskID   string
	User     string
	Action   string
	Since    time.Time
	Until    time.Time
	BeforeID int64
	AfterID  int64
	Limit    int
}

// Chat backends: an agent CLI on a worker (subscription, the default) or the
// optional API-key orchestrator.
const (
	ChatBackendAgent = "agent"
	ChatBackendAPI   = "api"
)

// Chat origins: who launched this chat session.
const (
	ChatOriginDirect       = "direct"
	ChatOriginOrchestrator = "orchestrator"
	ChatOriginAutopilot    = "autopilot"
	ChatOriginReview       = "review"

	// ChatTitleSource* tracks how ChatSession.Title was set so auto-titling
	// (first prompt -> agent-suggested EventTitle) never overwrites explicit
	// user/issue/Orchestrator titles.
	ChatTitleSourceDefault = "default" // placeholder ("New session")
	ChatTitleSourcePrompt  = "prompt"  // derived from the first user prompt
	ChatTitleSourceAgent   = "agent"   // suggested by the agent (EventTitle)
	ChatTitleSourceUser    = "user"    // explicit title (manual /rename, issue, or Orchestrator)
)

type ChatSession struct {
	ID          string    `json:"id"`
	SID         string    `json:"sid"`
	Title       string    `json:"title"`
	TitleSource string    `json:"title_source,omitempty"`
	Provider    string    `json:"provider"`
	Model       string    `json:"model"`
	CreatedAt   time.Time `json:"created_at"`
	UpdatedAt   time.Time `json:"updated_at"`

	// Agent chat fields. Backend is ChatBackendAgent unless set.
	Backend        string                `json:"backend"`
	WorkerID       string                `json:"worker_id,omitempty"`
	Agent          string                `json:"agent,omitempty"`
	AccountID      string                `json:"account_id,omitempty"`
	Effort         string                `json:"effort,omitempty"`
	ApprovalMode   protocol.ApprovalMode `json:"approval_mode,omitempty"`
	Cwd            string                `json:"cwd,omitempty"`
	AgentSessionID string                `json:"agent_session_id,omitempty"`
	Status         protocol.ChatStatus   `json:"status,omitempty"`
	FleetTools     bool                  `json:"fleet_tools"`
	LastErrorJSON  string                `json:"last_error_json,omitempty"`
	// MCPTokenHash is the SHA-256 hex of the chat's MCP bearer token; never serialized.
	MCPTokenHash string `json:"-"`
	// Cause attributes the last status transition.
	Cause *Cause `json:"cause,omitzero"`
	// SuspendedBy is "user" or "pause" while the chat is suspended; SuspendedPrev is the
	// status restored on resume.
	SuspendedBy   string              `json:"suspended_by"`
	SuspendedPrev protocol.ChatStatus `json:"suspended_prev,omitempty"`
	// NotesCursor is the last fleet event id delivered to this chat as a note.
	NotesCursor int64 `json:"-"`
	// QuestionID marks a hidden side-conversation chat answering about that question;
	// ForkOf is the chat whose agent session it forked ("" for the orchestrator fallback).
	QuestionID string `json:"question_id,omitempty"`
	ForkOf     string `json:"fork_of,omitempty"`
	// ProjectID / TaskID / IssueID link a chat session to its project and optional task/issue.
	ProjectID string `json:"project_id"`
	TaskID    string `json:"task_id,omitempty"`
	IssueID   string `json:"issue_id,omitempty"`
	// Origin records who started this chat ("direct", "orchestrator", "autopilot", "review").
	// ParentChatID links an Orchestrator-spawned chat back to the Orchestrator chat that launched it.
	Origin       string `json:"origin,omitempty"`
	ParentChatID string `json:"parent_chat_id,omitempty"`
	// Cumulative token usage across all turns (persisted so pagination and compaction
	// never lose session counts; InputTokens is uncached input).
	InputTokens       int64 `json:"input_tokens,omitzero"`
	OutputTokens      int64 `json:"output_tokens,omitzero"`
	CacheReadTokens   int64 `json:"cache_read_tokens,omitzero"`
	CacheCreateTokens int64 `json:"cache_create_tokens,omitzero"`
	// Keep: the user pinned the chat, so retention never compacts it. CompactedAt is
	// when retention last dropped detailed events (tool calls, reasoning) of turns that
	// ended before CompactedBefore; the transcript itself is kept. Set by retention
	// only (UpdateChatSession leaves them alone).
	Keep            bool       `json:"keep"`
	CompactedAt     *time.Time `json:"compacted_at,omitzero"`
	CompactedBefore *time.Time `json:"compacted_before,omitzero"`
}

// ChatEvent is one stored agent chat event: JSON is the protocol.AgentChatEvent.
type ChatEvent struct {
	ChatID    string                 `json:"chat_id"`
	Seq       int64                  `json:"seq"`
	TurnID    string                 `json:"turn_id,omitempty"`
	Kind      protocol.ChatEventKind `json:"kind"`
	JSON      string                 `json:"json"`
	CreatedAt time.Time              `json:"created_at"`
}

// BeginsTurn is protocol.AgentChatEvent.BeginsTurn for a stored event: a walk over a
// chat's rows finds where a turn starts without decoding every one of them.
func (e ChatEvent) BeginsTurn() bool {
	ev := protocol.AgentChatEvent{Kind: e.Kind}
	if e.Kind == protocol.EventSyreNote {
		// Only a note carries the mark; a row that does not decode starts nothing.
		var note struct {
			StartsTurn bool `json:"starts_turn"`
		}
		if json.Unmarshal([]byte(e.JSON), &note) == nil {
			ev.StartsTurn = note.StartsTurn
		}
	}
	return ev.BeginsTurn()
}

// ChatToolDetail is one tool call's detail kept apart from its chat events (SYR-3K9GB,
// SYR-4BX4X): the edit call's full input and the files it changed (FilesJSON, a JSON
// array of protocol.AgentToolFile). Seq is the chat event that first carried it.
type ChatToolDetail struct {
	ChatID         string
	ToolCallID     string
	Seq            int64
	Input          string
	InputTruncated bool
	FilesJSON      string
	UpdatedAt      time.Time
}

// ChatToolDetailBudget bounds the tool detail stored for one chat.
const ChatToolDetailBudget = 64 << 20

// ChatImage is one inline image kept apart from its chat events (SYR-5FQ0H), served by
// GET /api/{chats,tasks}/{id}/image?id=<ImageID>. Seq is the chat event that first
// carried it, so compaction drops it with its event.
type ChatImage struct {
	ChatID    string
	ImageID   string
	Seq       int64
	MediaType string
	Data      []byte
	CreatedAt time.Time
}

// ChatImageBudget bounds the inline images stored for one chat.
const ChatImageBudget = 32 << 20

// ChatEventSpan is the extent of a chat's stored events, so a client can size its scrollbar.
type ChatEventSpan struct {
	FirstSeq int64 `json:"first_seq"`
	LastSeq  int64 `json:"last_seq"`
	Total    int64 `json:"total"`
}

// ChatEventMatch is one search hit in a chat's stored events (SYR-FHWRV): its seq and
// 0-based position in the chat's ordered events, so the UI can seek straight to it.
type ChatEventMatch struct {
	Seq    int64                  `json:"seq"`
	Offset int64                  `json:"offset"`
	Kind   protocol.ChatEventKind `json:"kind"`
	TurnID string                 `json:"turn_id,omitempty"`
}

// ChatEventSearchResult is the result of searching a chat's stored events.
type ChatEventSearchResult struct {
	Matches   []ChatEventMatch `json:"matches"`
	Total     int              `json:"total"`
	Truncated bool             `json:"truncated,omitzero"`
}

// AgentAccountRecord is a subscription's last probe (JSON of protocol.AgentAccount);
// AccountID is the subscription's id, WorkerID the keeper machine that read it.
type AgentAccountRecord struct {
	WorkerID  string    `json:"worker_id"`
	AccountID string    `json:"account_id"`
	JSON      string    `json:"json"`
	UpdatedAt time.Time `json:"updated_at"`
}

type ChatMessage struct {
	ID        int64     `json:"id"`
	SessionID string    `json:"session_id"`
	Role      string    `json:"role"` // "user","assistant","tool"
	Content   string    `json:"content"`
	ToolJSON  string    `json:"tool_json,omitempty"`
	CreatedAt time.Time `json:"created_at"`
}

type UsageEvent struct {
	Provider     string    `json:"provider"`
	Model        string    `json:"model"`
	AccountID    string    `json:"account_id,omitempty"`
	InputTokens  int64     `json:"input_tokens"`
	OutputTokens int64     `json:"output_tokens"`
	CreatedAt    time.Time `json:"created_at"`
}

type UsageBucket struct {
	Provider     string `json:"provider"`
	Model        string `json:"model"`
	InputTokens  int64  `json:"input_tokens"`
	OutputTokens int64  `json:"output_tokens"`
	Requests     int64  `json:"requests"`
}

type SubscriptionQuota struct {
	ID          string     `json:"id"`
	Provider    string     `json:"provider"`
	Label       string     `json:"label"`
	WindowLabel string     `json:"window_label,omitempty"`
	UsedPercent float64    `json:"used_percent"`
	ResetAt     *time.Time `json:"reset_at,omitzero"`
	Source      string     `json:"source,omitempty"`
	WorkerID    string     `json:"worker_id,omitempty"`
	UpdatedAt   time.Time  `json:"updated_at"`
}

type UsageSummary struct {
	TotalInputTokens  int64               `json:"total_input_tokens"`
	TotalOutputTokens int64               `json:"total_output_tokens"`
	TotalRequests     int64               `json:"total_requests"`
	ByProvider        []UsageBucket       `json:"by_provider"`
	Quotas            []SubscriptionQuota `json:"quotas"`
}

type Store interface {
	RetentionStore
	SpoolStore

	// NewSID mints a unique short ID (sid) of the given kind (see internal/ids). Create*
	// methods mint one themselves when the record's SID is empty; callers that need the sid
	// up front mint it here.
	NewSID(ctx context.Context, kind ids.Kind) (string, error)
	// ResolveID returns the id of the kind's record named by ref (its id or its sid), or
	// ErrNotFound.
	ResolveID(ctx context.Context, kind ids.Kind, ref string) (string, error)

	// UpsertWorker registers or refreshes a worker by id; its sid is minted on first sight
	// (when w.SID is empty) and never changes after.

	UpsertWorker(ctx context.Context, w Worker) error
	// EnsureWorker records how the hub launches a machine. A machine not seen yet is
	// created offline (with a minted sid) from w's identity fields, so a configured host
	// exists before its daemon ever connects; an existing row only gets w's Launch and
	// SSHTarget. Returns the stored row.
	EnsureWorker(ctx context.Context, w Worker) (Worker, error)
	// SetWorkerLaunchState records the outcome of a start attempt ("" clears it).
	SetWorkerLaunchState(ctx context.Context, id, state, errMsg string, at time.Time) error

	// Machine credentials (SYR-RK9YD). CreateMachineCredential stores c (minting its ids)
	// with the hex SHA-256 of its secret. GetMachineCredential returns a credential and
	// its secret hash, or ErrNotFound. ListMachineCredentials lists a machine's
	// credentials (every machine's when workerID is ""), newest first.
	CreateMachineCredential(ctx context.Context, c MachineCredential, secretHash string) (MachineCredential, error)
	GetMachineCredential(ctx context.Context, id string) (MachineCredential, string, error)
	ListMachineCredentials(ctx context.Context, workerID string) ([]MachineCredential, error)
	// TouchMachineCredential records a successful authentication.
	TouchMachineCredential(ctx context.Context, id string, at time.Time) error
	// RevokeMachineCredentials revokes every active credential of workerID except
	// exceptID ("" revokes all) and returns how many it revoked.
	RevokeMachineCredentials(ctx context.Context, workerID, exceptID, reason string, at time.Time) (int, error)
	// RevokeMachineCredential revokes one credential (no-op when already revoked).
	RevokeMachineCredential(ctx context.Context, id, reason string, at time.Time) error

	// Machine join codes. CreateMachineJoinCode stores c with the hex SHA-256 of the code
	// and deletes codes that expired over a day before c.CreatedAt. JoinMachine trades
	// the unused, unexpired code with codeHash for credential c (its machine c.WorkerID,
	// its secret secretHash) in one transaction: ErrMachineHasCredential when the machine
	// holds an active credential, ErrNotFound when there is no such code; on any error
	// nothing changes (the code stays usable). CountActiveMachineJoinCodes counts the
	// unused, unexpired codes.
	CreateMachineJoinCode(ctx context.Context, c MachineJoinCode, codeHash string) (MachineJoinCode, error)
	GetMachineJoinCode(ctx context.Context, id string) (MachineJoinCode, error)
	JoinMachine(ctx context.Context, codeHash string, at time.Time, c MachineCredential, secretHash string) (MachineJoinCode, MachineCredential, error)
	CountActiveMachineJoinCodes(ctx context.Context, at time.Time) (int, error)
	UpdateWorkerFacts(ctx context.Context, id, factsJSON string, updatedAt time.Time) error
	// SetWorkerAgents replaces the agents a connected worker reports (one was installed).
	SetWorkerAgents(ctx context.Context, id string, agents []string) error
	// TouchWorker marks an existing worker online at seenAt. Unlike UpsertWorker it
	// never recreates a row, so a heartbeat racing a fleet removal can't resurrect it.
	TouchWorker(ctx context.Context, id string, seenAt time.Time) error
	GetWorker(ctx context.Context, id string) (Worker, error)
	ListWorkers(ctx context.Context) ([]Worker, error)
	DeleteWorker(ctx context.Context, id string) error
	MarkStaleWorkersOffline(ctx context.Context, cutoff time.Time) ([]string, error)
	// MarkWorkerOffline flips one online worker to offline and reports whether it changed
	// (its link died).
	MarkWorkerOffline(ctx context.Context, id string) (bool, error)

	EnsureDefaultProject(ctx context.Context) error

	CreateProject(ctx context.Context, p Project) error
	GetProject(ctx context.Context, id string) (Project, error)
	UpdateProject(ctx context.Context, p Project) error
	// SetProjectHeadline sets (or, with "", clears) a project's headline.
	SetProjectHeadline(ctx context.Context, id, headline string, at time.Time) error
	UpdateProjectDelivery(ctx context.Context, id, deliveryMode, mergeStyle string) error
	ListProjects(ctx context.Context) ([]Project, error)
	DeleteProject(ctx context.Context, id string) error

	CreateRepo(ctx context.Context, r Repo) error
	GetRepo(ctx context.Context, id string) (Repo, error)
	GetRepoByRemoteURL(ctx context.Context, remoteURL string) (Repo, error)
	UpdateRepo(ctx context.Context, r Repo) error
	UpdateRepoDelivery(ctx context.Context, id, deliveryMode, mergeStyle, remoteURL string) error
	ListRepos(ctx context.Context, projectID string) ([]Repo, error)
	ListProjectRepos(ctx context.Context, projectID string) ([]Repo, error)
	LinkRepoToProject(ctx context.Context, projectID, repoID string) error
	// UnlinkRepoFromProject detaches repoID from projectID and deletes the repo row
	// if no linked projects remain; it reports whether the repo row was deleted.
	UnlinkRepoFromProject(ctx context.Context, projectID, repoID string) (bool, error)
	DeleteRepo(ctx context.Context, id string) error

	// Discovered repo ignore list (Projects Backbone Phase 3).
	IgnoreRepo(ctx context.Context, r IgnoredRepo) error
	UnignoreRepo(ctx context.Context, key string) error
	ListIgnoredRepos(ctx context.Context) ([]IgnoredRepo, error)

	// Work model: issues, DAG edges, repo bindings, external refs, and computed rollups.
	CreateIssue(ctx context.Context, t Issue) (Issue, error)
	GetIssue(ctx context.Context, id string) (Issue, error)
	// UpdateIssue writes t's fields only over the row t was read from: when the row's
	// version no longer equals t.Version (a claim, release or other write came in
	// between), it writes nothing and returns ErrStale. Use MutateIssue to retry.
	UpdateIssue(ctx context.Context, t Issue) (Issue, error)
	ListIssues(ctx context.Context, f IssueFilter) ([]Issue, error)
	DeleteIssue(ctx context.Context, id string) error
	// SetIssueQueueRanks sets the queue_rank of each issue in ranks (issue id -> rank) in
	// one transaction, and returns the issues as written. An unknown id writes nothing and
	// returns ErrNotFound.
	SetIssueQueueRanks(ctx context.Context, ranks map[string]int) ([]Issue, error)
	// ListAdHocTasks lists the newest tasks that belong to no issue, in projectID and
	// with status when set, up to limit.
	ListAdHocTasks(ctx context.Context, projectID string, status protocol.TaskStatus, limit int) ([]Task, error)
	// CountWorkIssuesByStatus counts the issues that are not containers (initiatives,
	// epics), by project id and then status.
	CountWorkIssuesByStatus(ctx context.Context) (map[string]map[IssueStatus]int, error)

	// AddIssueEdge records that issueID is blocked by blockedByID, rejecting cycles.
	AddIssueEdge(ctx context.Context, issueID, blockedByID string) error
	RemoveIssueEdge(ctx context.Context, issueID, blockedByID string) error
	ListIssueEdges(ctx context.Context, issueID string) ([]IssueEdge, error)
	// ListIssueEdgesByProject returns blocked_by edges for issues in projectID.
	// An empty projectID returns every edge.
	ListIssueEdgesByProject(ctx context.Context, projectID string) ([]IssueEdge, error)
	// ListIssueBlocking returns edges where blockedByID blocks other issues.
	ListIssueBlocking(ctx context.Context, blockedByID string) ([]IssueEdge, error)
	// ListLatestDigestJSON returns each issue's newest non-empty task digest.
	ListLatestDigestJSON(ctx context.Context) ([]IssueDigestRaw, error)
	// LatestDigestJSON returns one issue's newest non-empty task digest, or "" when it has none.
	LatestDigestJSON(ctx context.Context, issueID string) (string, error)

	// Repo bindings per issue.
	PutIssueRepoBinding(ctx context.Context, b IssueRepoBinding) error
	RemoveIssueRepoBinding(ctx context.Context, issueID, repoID string) error
	ListIssueRepoBindings(ctx context.Context, issueID string) ([]IssueRepoBinding, error)

	// External tracker links per issue.
	PutExternalRef(ctx context.Context, ref ExternalRef) error
	RemoveExternalRef(ctx context.Context, issueID, tracker, externalID string) error
	ListExternalRefs(ctx context.Context, issueID string) ([]ExternalRef, error)
	// IssueByExternalRef returns the issue linked to externalID in tracker.
	IssueByExternalRef(ctx context.Context, tracker, externalID string) (Issue, error)
	// ListExternalRefsByTracker returns every ref of tracker.
	ListExternalRefsByTracker(ctx context.Context, tracker string) ([]ExternalRef, error)
	CreateTracker(ctx context.Context, t Tracker) error
	GetTracker(ctx context.Context, id string) (Tracker, error)
	ListTrackers(ctx context.Context, projectID string) ([]Tracker, error)
	UpdateTracker(ctx context.Context, t Tracker) error
	DeleteTracker(ctx context.Context, id string) error

	// Typed comments posted on issues (agent sessions and operators).
	CreateIssueComment(ctx context.Context, c IssueComment) (IssueComment, error)
	ListIssueComments(ctx context.Context, issueID string) ([]IssueComment, error)

	// Append-only issue audit log and cursorable event stream.
	AppendIssueEvent(ctx context.Context, ev IssueEvent) (IssueEvent, error)
	ListIssueEvents(ctx context.Context, issueID string, afterSeq int64, limit int) ([]IssueEvent, error)

	// GetIssueByRef looks up an issue by UUID, SID, external ref ID, or ID-slug reference.
	GetIssueByRef(ctx context.Context, ref string) (Issue, error)

	// UpsertAttempt inserts or updates one attempt row. Attempt 0 assigns the next
	// number for the issue (or, with no issue, for the task). issues.attempt is
	// raised to the written number and never lowered. A failed/lost write does not
	// replace a row that already finished.
	UpsertAttempt(ctx context.Context, a Attempt) (Attempt, error)
	// ListAttempts returns attempts for issueID when it is set, otherwise for taskID,
	// ordered by attempt number. One of the two ids is required.
	ListAttempts(ctx context.Context, issueID, taskID string) ([]Attempt, error)
	// GetAttempt returns one attempt by its id (ErrNotFound when there is none).
	GetAttempt(ctx context.Context, id string) (Attempt, error)
	// ListAttemptsEndedSince returns attempts on any issue or task that ended at or
	// after since, oldest end first.
	ListAttemptsEndedSince(ctx context.Context, since time.Time) ([]Attempt, error)

	// Computed rollups (done/total, blocked, running) for initiative/epic containers; never stored.
	GetIssueRollup(ctx context.Context, id string) (IssueRollup, error)

	// Issue leases & ready queue (SYR-DXMYY, docs/design/work.md).
	// ClaimIssue atomically transitions a dispatchable ready issue to running with a fleet lease.
	ClaimIssue(ctx context.Context, issueID, workerID, taskID string, now time.Time, ttl time.Duration) (Issue, bool, error)
	// ClaimIssueExternal atomically claims a ready (or optionally backlog) non-container issue for an external agent.
	ClaimIssueExternal(ctx context.Context, issueID, actor, sessionID string, allowBacklog bool, now time.Time, ttl time.Duration) (Issue, bool, error)
	// RenewExternalLease extends lease_expires_at and lease_heartbeat_at for active external leases held by sessionID.
	RenewExternalLease(ctx context.Context, sessionID string, now time.Time, ttl time.Duration) (int, error)
	// ReleaseIssue clears an issue's lease and optionally transitions it to nextStatus.
	ReleaseIssue(ctx context.Context, issueID string, nextStatus IssueStatus) (Issue, bool, error)
	// ReleaseIssueFromTask is ReleaseIssue for the end of the run of taskID: it changes
	// nothing (and reports false) when another task or an external agent holds the lease
	// by then. A run's end
	// is handled some time after the hub read the lease; a migration may have handed the
	// lease to the task that carries the work on, and that task's lease is not this
	// run's to release. An empty taskID releases whatever lease there is.
	ReleaseIssueFromTask(ctx context.Context, issueID, taskID string, nextStatus IssueStatus) (Issue, bool, error)
	// MoveIssueLease hands an issue's lease to taskID on workerID with status (running or
	// awaiting_decision), when the lease is free or held by fromTaskID (task migration, SYR-RWCFE).
	// It reports false when another task holds the lease or the issue is done.
	MoveIssueLease(ctx context.Context, issueID, fromTaskID, workerID, taskID string, status IssueStatus, now time.Time, ttl time.Duration) (Issue, bool, error)
	// RenewLeases extends lease_expires_at and lease_heartbeat_at for active leases held by workerID.
	RenewLeases(ctx context.Context, workerID string, issueIDs []string, now time.Time, ttl time.Duration) (int, error)
	// ExpireLeases transitions issues whose leases expired at or before now per their orphan_policy.
	ExpireLeases(ctx context.Context, now time.Time) ([]ExpiredIssueLease, error)
	// ListDispatchableIssues returns ready, unblocked, repo-bound, unheld issues ordered by priority then created_at.
	ListDispatchableIssues(ctx context.Context, projectID string, limit int) ([]Issue, error)
	// ListLeasedIssuesByWorker returns issues currently leased to workerID.
	ListLeasedIssuesByWorker(ctx context.Context, workerID string) ([]Issue, error)

	// Create* insert a record; an empty ID gets a new UUIDv7 and an empty SID a fresh sid.
	CreateTask(ctx context.Context, t Task) error
	// CreateTaskWithStartSpec inserts a task and its start spec atomically (a queued
	// task the scheduler places must never be visible without its spec).
	CreateTaskWithStartSpec(ctx context.Context, t Task, spec TaskStartSpec) error
	// UpsertExternalTask creates or updates the discovered session keyed by (WorkerID,
	// ExternalID) and returns its task id (id and sid minted on first sight; t.ID and
	// t.SID are ignored) and its previous status ("" when new). t.Cause is stored.
	// change says whether the report still describes the conversation the row showed:
	// see ConversationChange for the fields it replaces.
	UpsertExternalTask(ctx context.Context, t Task, change ConversationChange) (string, protocol.TaskStatus, error)
	UpdateTaskAssignment(ctx context.Context, id, workerID, effectiveDir string) error
	// UpdateTaskCheckouts persists the checkout paths reported back by the daemon for a task.
	UpdateTaskCheckouts(ctx context.Context, id string, checkouts []TaskCheckout) error
	// UpdateTaskDigest persists the JSON-encoded post-run RunDigest reported by the daemon.
	UpdateTaskDigest(ctx context.Context, id, digestJSON string) error
	// AppendTaskFollowup appends a proposed follow-up to the task's followups_json array.
	AppendTaskFollowup(ctx context.Context, id string, f TaskFollowup) ([]TaskFollowup, error)
	// MarkTaskCheckoutsCleaned records that the task's provisioned checkouts have been removed.
	MarkTaskCheckoutsCleaned(ctx context.Context, id string, at time.Time) error
	// ListTasksByIssue returns tasks linked to issueID, newest first.
	ListTasksByIssue(ctx context.Context, issueID string) ([]Task, error)
	// ListTasksPendingCheckoutCleanup returns, oldest first, the issue-backed tasks on
	// workerIDs whose provisioned checkouts are due for removal and not removed yet: their
	// issue is done or gone, or failed or canceled and last updated before expiredBefore.
	ListTasksPendingCheckoutCleanup(ctx context.Context, workerIDs []string, expiredBefore time.Time, limit int) ([]Task, error)
	// ListActiveSessionHolders returns, per machine, the ids of the sessions without a PTY
	// there that are working: chat-backed automatic tasks that have not ended, observed
	// sessions (origin external) running or waiting for input, agent chats mid-turn (by
	// their task's id when they have one), and the lease tasks of issues running or
	// awaiting a decision. Idle sessions and Orchestrator chats (fleet_tools) are left out.
	ListActiveSessionHolders(ctx context.Context) (map[string][]string, error)
	// UpdateTaskStatus sets the status (and summary, git summary, exit code when given)
	// with the cause of the transition, and returns the previous status.
	UpdateTaskStatus(ctx context.Context, id string, status protocol.TaskStatus, summary, gitSummaryJSON string, exitCode *int, cause Cause) (protocol.TaskStatus, error)
	// SetTaskSuspendedBy records who suspended a task ("" when it is not suspended).
	SetTaskSuspendedBy(ctx context.Context, id, by string) error
	// SetTaskParentChat records the chat that dispatched a task.
	SetTaskParentChat(ctx context.Context, id, chatID string) error
	// SetTaskNarration sets (or, with "", clears) a task's one-line narration.
	SetTaskNarration(ctx context.Context, id, narration string, at time.Time) error
	// SetTaskIssue records the ka issue a task works on (title may be filled in later).
	SetTaskIssue(ctx context.Context, id, issueID, issueTitle string) error
	// SetTaskIssueFrom records the status a direct session found its issue in when it
	// moved the issue to running.
	SetTaskIssueFrom(ctx context.Context, id string, status IssueStatus) error
	// SetTaskTurnEnded records when the last turn of a chat-backed task's session ended.
	SetTaskTurnEnded(ctx context.Context, id string, at time.Time) error
	// SetTaskAgentActive records when a chat-backed task's agent last reported activity.
	SetTaskAgentActive(ctx context.Context, id string, at time.Time) error
	GetTask(ctx context.Context, id string) (Task, error)
	// GetExternalTask returns the discovered session keyed by (workerID, externalID);
	// ErrNotFound when there is none.
	GetExternalTask(ctx context.Context, workerID, externalID string) (Task, error)
	ListTasks(ctx context.Context, status protocol.TaskStatus, workerID string, limit int) ([]Task, error)
	// CountProjectSlotTasks counts, by project id, the tasks in one of statuses that hold
	// one of their project's slots: neither observed sessions (origin external) nor the
	// user's own chat session on an issue (mode chat, origin direct).
	CountProjectSlotTasks(ctx context.Context, statuses []protocol.TaskStatus) (map[string]int, error)
	// ListOldestQueuedTasks returns the limit longest-waiting queued tasks, newest
	// first (ListTasks' order), so a long queue never starves its oldest.
	ListOldestQueuedTasks(ctx context.Context, limit int) ([]Task, error)
	// ListLiveWorkerTasks returns every task on a machine that has not ended
	// (not completed, failed or canceled), however many and however old.
	ListLiveWorkerTasks(ctx context.Context, workerID string) ([]Task, error)

	// Task placement persistence and atomic scheduling transitions.
	GetTaskStartSpec(ctx context.Context, taskID string) (TaskStartSpec, error)
	ClaimQueuedTask(ctx context.Context, taskID, workerID string, cause Cause) (bool, error)
	// ClaimQueuedTaskAsChat is ClaimQueuedTask for work that runs as an agent chat: the
	// task goes from queued straight to running (mode "chat", started at).
	ClaimQueuedTaskAsChat(ctx context.Context, taskID, workerID string, at time.Time, cause Cause) (bool, error)
	RequeueTask(ctx context.Context, taskID, summary string, keepWorker bool, cause Cause) (bool, error)

	AppendEvent(ctx context.Context, e TaskEvent) (int64, error)
	ListEvents(ctx context.Context, taskID string, afterID int64, limit int) ([]TaskEvent, error)
	// ListLatestEvents returns a task's newest limit events, oldest first.
	ListLatestEvents(ctx context.Context, taskID string, limit int) ([]TaskEvent, error)
	// LatestTaskEvents returns each task's newest event, by task id (tasks with none
	// are absent), in one query.
	LatestTaskEvents(ctx context.Context, taskIDs []string) (map[string]TaskEvent, error)

	// Fleet-wide operator audit log.
	AppendAudit(ctx context.Context, e AuditEvent) (int64, error)
	ListAudit(ctx context.Context, f AuditFilter) ([]AuditEvent, error)
	// PruneAudit deletes rows older than olderThan and, when maxRows > 0, all but
	// the newest maxRows rows. It returns the number of rows deleted.
	PruneAudit(ctx context.Context, olderThan time.Time, maxRows int) (int64, error)

	// Machine vitals and load (SYR-WY5F2). UpsertVitals merges raw samples into stored
	// buckets (sample-weighted means, max load and its cause); samples of machines that
	// no longer exist are dropped.
	// Metric history (SYR-PEEBE): per-session and agent/other load series.
	UpsertMetricSamples(ctx context.Context, samples []MetricSample) error
	ListMetricSamples(ctx context.Context, f MetricFilter) ([]MetricSample, error)
	// RollupMetrics recomputes the hourly rows of every complete hour the minute tier
	// still covers and prunes each tier past its retention.
	RollupMetrics(ctx context.Context, now time.Time, minuteKeep, hourlyKeep time.Duration) (MetricRollupResult, error)
	// RaiseTaskPeaks raises a task's recorded peaks to at least rssMB and cpuPct.
	RaiseTaskPeaks(ctx context.Context, taskID string, rssMB uint64, cpuPct float64) error
	// Work profiles (SYR-VYFYX).
	SetAttemptProfileFields(ctx context.Context, attemptID, workKey, machineClass string, peakRSSMB uint64, cpuS float64) error
	ListProfileAttempts(ctx context.Context, workKey, machineClass string, limit int) ([]Attempt, error)
	// Web Push subscriptions (SYR-Z15J6).
	UpsertPushSubscription(ctx context.Context, s PushSubscription) error
	// ListPushSubscriptions returns every subscription; ListDevicePushSubscriptions
	// those of one device id exactly ("" is the device-less identities' own, not all).
	ListPushSubscriptions(ctx context.Context) ([]PushSubscription, error)
	ListDevicePushSubscriptions(ctx context.Context, deviceID string) ([]PushSubscription, error)
	DeletePushSubscription(ctx context.Context, endpoint string) error
	DeletePushSubscriptionsForDevice(ctx context.Context, deviceID string) (int64, error)
	RecordPushResult(ctx context.Context, endpoint string, at time.Time, errText string) error
	// Transfer channel keys and grants (SYR-DRQAZ). SetTransferKey stores a machine's
	// daemon key and returns the one it replaced (nil the first time).
	// CreateTransferGrant records a signed grant and deletes grants issued over a day
	// before it. RedeemTransferGrant atomically spends the unused, unrevoked, unexpired
	// grant id for fromWorker's key senderKey (ErrNotFound when there is none).
	// RevokeTransferGrants revokes every unspent grant from or to workerID.
	SetTransferKey(ctx context.Context, k TransferKey) (*TransferKey, error)
	GetTransferKey(ctx context.Context, workerID string) (TransferKey, error)
	ListTransferKeys(ctx context.Context) ([]TransferKey, error)
	DeleteTransferKey(ctx context.Context, workerID string) error
	CreateTransferGrant(ctx context.Context, g TransferGrant) error
	GetTransferGrant(ctx context.Context, id string) (TransferGrant, error)
	RedeemTransferGrant(ctx context.Context, id, fromWorker, senderKey string, at time.Time) (TransferGrant, error)
	RevokeTransferGrants(ctx context.Context, workerID, reason string, at time.Time) (int, error)
	// Operator labels, machine groups and chat scope (SYR-FJA2T).
	ListMachineLabels(ctx context.Context) (map[string][]string, error)
	AddMachineLabel(ctx context.Context, workerID, label string) error
	RemoveMachineLabel(ctx context.Context, workerID, label string) error
	ListMachineGroups(ctx context.Context) ([]MachineGroup, error)
	GetMachineGroup(ctx context.Context, id string) (MachineGroup, error)
	CreateMachineGroup(ctx context.Context, g MachineGroup) (MachineGroup, error)
	UpdateMachineGroup(ctx context.Context, g MachineGroup) error
	DeleteMachineGroup(ctx context.Context, id string) error
	// GetChatScope returns a chat's scope; all machines when none is stored.
	GetChatScope(ctx context.Context, chatID string) (MachineTarget, error)
	SetChatScope(ctx context.Context, chatID string, t MachineTarget) error
	// GetIssueScope returns an issue's Run on; all machines when none is stored (SYR-0M4QQ).
	GetIssueScope(ctx context.Context, issueID string) (MachineTarget, error)
	SetIssueScope(ctx context.Context, issueID string, t MachineTarget) error
	// GetChatWorkFolder returns a chat's own workspace folder, "" for the fleet default (SYR-W3SVZ).
	GetChatWorkFolder(ctx context.Context, chatID string) (string, error)
	SetChatWorkFolder(ctx context.Context, chatID, folder string) error
	// Placement rules and log (SYR-880CP).
	CreatePlacementRule(ctx context.Context, r PlacementRule) (PlacementRule, error)
	ListPlacementRules(ctx context.Context, activeAt time.Time) ([]PlacementRule, error)
	EndPlacementRule(ctx context.Context, id string, at time.Time) error
	AppendPlacementLog(ctx context.Context, e PlacementLogEntry) error
	ListPlacementLog(ctx context.Context, f PlacementLogFilter) ([]PlacementLogEntry, error)
	PrunePlacementLog(ctx context.Context, before time.Time) (int64, error)
	// SetWorkRequirements remembers the requirements declared for a work key (JSON of
	// a worker selector's requirement fields); GetWorkRequirements returns them ("" and
	// ErrNotFound when none).
	SetWorkRequirements(ctx context.Context, workKey, requirementsJSON, setBy string) error
	GetWorkRequirements(ctx context.Context, workKey string) (string, error)
	UpsertWorkProfile(ctx context.Context, p WorkProfile) error
	ListWorkProfiles(ctx context.Context, workKey string) ([]WorkProfile, error)
	// Policy blocks (SYR-ADQZX): hourly counters of work a rule kept off a machine.
	RecordPolicyBlocks(ctx context.Context, blocks []PolicyBlock) error
	ListPolicyBlocks(ctx context.Context, since time.Time) ([]PolicyBlock, error)
	PrunePolicyBlocks(ctx context.Context, before time.Time) (int64, error)
	UpsertVitals(ctx context.Context, samples []VitalsSample) error
	// ListVitals returns every machine's raw samples in [since, until), oldest first.
	ListVitals(ctx context.Context, since, until time.Time) ([]VitalsSample, error)
	// ListVitalsRollups returns every machine's roll-ups of period starting in
	// [since, until), oldest first.
	ListVitalsRollups(ctx context.Context, period time.Duration, since, until time.Time) ([]VitalsRollup, error)
	// RollupVitals recomputes the hourly roll-up of every complete hour still in the raw
	// tier and the daily roll-up of every complete day those hours touch, then deletes
	// rows past each tier's retention, all as of now. Recomputing from the finer tier
	// makes it idempotent: running it twice, late, or after a gap gives the same rows.
	RollupVitals(ctx context.Context, now time.Time) (VitalsRollupResult, error)

	CreateChatSession(ctx context.Context, s ChatSession) error
	GetChatSession(ctx context.Context, id string) (ChatSession, error)
	ListChatSessions(ctx context.Context, limit int) ([]ChatSession, error)
	RenameChatSession(ctx context.Context, id, title string) error
	DeleteChatSession(ctx context.Context, id string) error
	AppendChatMessage(ctx context.Context, m ChatMessage) (int64, error)
	ListChatMessages(ctx context.Context, sessionID string) ([]ChatMessage, error)
	// UpdateChatSession writes every mutable column of an existing session
	// (title, provider, model and the agent chat fields) and bumps updated_at.
	UpdateChatSession(ctx context.Context, s ChatSession) error
	// ListChatSessionsByWorker returns the agent chat sessions hosted on workerID.
	ListChatSessionsByWorker(ctx context.Context, workerID string) ([]ChatSession, error)
	// GetChatSessionByTaskID returns the agent chat session linked to taskID.
	GetChatSessionByTaskID(ctx context.Context, taskID string) (ChatSession, error)
	// ListChatSessionsByIssue returns the agent chat sessions linked to issueID, newest first.
	ListChatSessionsByIssue(ctx context.Context, issueID string) ([]ChatSession, error)

	// Agent chat events. AppendChatEvent ignores a duplicate (chat_id, seq) and
	// reports whether the row was inserted.
	AppendChatEvent(ctx context.Context, e ChatEvent) (bool, error)
	ListChatEvents(ctx context.Context, chatID string, afterSeq int64, limit int) ([]ChatEvent, error)
	// ListChatEventsBefore pages backwards: the newest limit events with seq < beforeSeq
	// (from the end when beforeSeq <= 0), in seq order.
	ListChatEventsBefore(ctx context.Context, chatID string, beforeSeq int64, limit int) ([]ChatEvent, error)
	// ListChatEventsAt returns limit events from position offset (0 = oldest), in seq order.
	ListChatEventsAt(ctx context.Context, chatID string, offset int64, limit int) ([]ChatEvent, error)
	// ChatEventSpan reports a chat's first and last stored seq and its event count.
	ChatEventSpan(ctx context.Context, chatID string) (ChatEventSpan, error)
	// CountChatEventsBefore counts a chat's events with seq < beforeSeq.
	CountChatEventsBefore(ctx context.Context, chatID string, beforeSeq int64) (int64, error)
	// SearchChatEvents returns matching events in seq order (oldest first) for a
	// case-insensitive substring query over user messages and agent prose (and tool
	// calls when includeTools is true).
	SearchChatEvents(ctx context.Context, chatID, query string, includeTools bool) (ChatEventSearchResult, error)
	MaxChatEventSeq(ctx context.Context, chatID string) (int64, error)
	// UpsertChatToolDetail merges d into the call's stored detail (a non-empty Input or
	// FilesJSON replaces the stored one) unless that takes the chat past budget bytes.
	// It reports whether the call has stored detail afterwards.
	UpsertChatToolDetail(ctx context.Context, d ChatToolDetail, budget int64) (bool, error)
	// GetChatToolDetail returns a call's detail (ErrNotFound when none is stored).
	GetChatToolDetail(ctx context.Context, chatID, toolCallID string) (ChatToolDetail, error)
	// HasChatToolDetail reports whether a call has stored detail.
	HasChatToolDetail(ctx context.Context, chatID, toolCallID string) (bool, error)
	// PutChatImage stores an inline image unless that takes the chat past budget bytes.
	// It reports whether the image is stored afterwards.
	PutChatImage(ctx context.Context, img ChatImage, budget int64) (bool, error)
	// GetChatImage returns a stored inline image (ErrNotFound when absent).
	GetChatImage(ctx context.Context, chatID, imageID string) (ChatImage, error)
	// CoalesceChatTurn replaces a finished turn's streamed deltas with complete
	// events: a message's deltas are dropped when the turn has that message's event
	// (same message_id) and folded into one otherwise; thought deltas are folded into
	// one thought_delta.
	CoalesceChatTurn(ctx context.Context, chatID, turnID string) error

	// Each subscription's last probe, as its keeper machine reported it
	// (agent.capabilities). A row goes with its subscription.
	UpsertAgentAccount(ctx context.Context, a AgentAccountRecord) error
	ListAgentAccounts(ctx context.Context) ([]AgentAccountRecord, error)

	RecordUsage(ctx context.Context, u UsageEvent) error
	GetUsageSummary(ctx context.Context) (UsageSummary, error)
	// AgentUse counts how often each agent ran through Syre since a time: sessions
	// started (not shells or scratch) plus turns the user sent in agent chats.
	AgentUse(ctx context.Context, since time.Time) (map[string]int, error)
	UpsertSubscriptionQuota(ctx context.Context, q SubscriptionQuota) error
	ListSubscriptionQuotas(ctx context.Context) ([]SubscriptionQuota, error)

	GetAllSettings(ctx context.Context) (map[string]string, error)
	// GetSetting reads one setting; ok is false when the key is not stored.
	GetSetting(ctx context.Context, key string) (value string, ok bool, err error)
	SetSettings(ctx context.Context, kv map[string]string) error

	// Stall handling (docs/design/stall-handling.md): the hub's stall record of an agent
	// chat, as JSON. PutSessionStall stores (replaces) it, ListSessionStalls returns every
	// record (chat id → JSON), DeleteSessionStall drops one.
	PutSessionStall(ctx context.Context, chatID, stallJSON string, at time.Time) error
	ListSessionStalls(ctx context.Context) (map[string]string, error)
	DeleteSessionStall(ctx context.Context, chatID string) error

	// Human control: drain, fleet timeline, holds and open requests.
	SetWorkerDrained(ctx context.Context, id string, drained bool, at time.Time) error
	SetWorkerDefaultShell(ctx context.Context, id, shell string) error
	SetWorkerAgentsUseGitBash(ctx context.Context, id string, enabled bool) error
	SetWorkerPolicy(ctx context.Context, id, policyJSON string) error
	AppendFleetEvent(ctx context.Context, e FleetEvent) (int64, error)
	ListFleetEvents(ctx context.Context, f FleetEventFilter) ([]FleetEvent, error)
	MaxFleetEventID(ctx context.Context) (int64, error)
	CreateHold(ctx context.Context, h Hold) (Hold, error)
	GetHold(ctx context.Context, id string) (Hold, error)
	ListHolds(ctx context.Context, f HoldFilter) ([]Hold, error)
	// ReleaseHold marks an active hold released; false when it was already released.
	ReleaseHold(ctx context.Context, id, by, note string, at time.Time) (bool, error)
	CreateUserRequest(ctx context.Context, r UserRequest) (UserRequest, error)
	GetUserRequest(ctx context.Context, id string) (UserRequest, error)
	ListUserRequests(ctx context.Context, f UserRequestFilter) ([]UserRequest, error)
	// ResolveUserRequest closes an open request; false when it was no longer open.
	ResolveUserRequest(ctx context.Context, id, status, by, resolution, commandID string, at time.Time) (bool, error)

	// Override requests (break-glass) and vetoes awaiting acknowledgement.
	CreateOverride(ctx context.Context, o Override) (Override, error)
	GetOverride(ctx context.Context, id string) (Override, error)
	ListOverrides(ctx context.Context, f OverrideFilter) ([]Override, error)
	// DecideOverride approves (expiresAt set) or denies a pending override; false when
	// it was no longer pending.
	DecideOverride(ctx context.Context, id, status, by, note string, at time.Time, expiresAt *time.Time) (bool, error)
	// ExpireOverride ends an approved override; false when it was not approved.
	ExpireOverride(ctx context.Context, id string, at time.Time) (bool, error)
	// MarkOverrideUsed counts one action the override let through.
	MarkOverrideUsed(ctx context.Context, id string, at time.Time) error
	CreateVeto(ctx context.Context, v Veto) (Veto, error)
	GetVeto(ctx context.Context, id string) (Veto, error)
	ListVetoes(ctx context.Context, f VetoFilter) ([]Veto, error)
	// MarkVetoesDelivered records that the open vetoes of these fleet events were told to
	// chatID in turn turnID; it returns the vetoes it updated.
	MarkVetoesDelivered(ctx context.Context, fleetEventIDs []int64, chatID, turnID string, at time.Time) ([]Veto, error)
	// AckVetoes acknowledges the open vetoes last delivered in chatID's turn turnID and
	// returns them.
	AckVetoes(ctx context.Context, chatID, turnID string, at time.Time) ([]Veto, error)
	// EscalateVeto marks an open, unescalated veto escalated; false otherwise.
	EscalateVeto(ctx context.Context, id string, at time.Time) (bool, error)
	// DismissVeto closes an open veto without acknowledgement; false when not open.
	DismissVeto(ctx context.Context, id, by string, at time.Time) (bool, error)

	// Policy directives (docs/design/autopilot.md).
	CreateDirective(ctx context.Context, d Directive) (Directive, error)
	GetDirective(ctx context.Context, id string) (Directive, error)
	ListDirectives(ctx context.Context, f DirectiveFilter) ([]Directive, error)
	// EndDirective stamps ended_at when the directive is still open; false when it
	// was already ended (the timer and the reaper may both pass).
	EndDirective(ctx context.Context, id, by string, at time.Time) (bool, error)

	// Policy proposals: Orchestrator set_policy changes waiting for the user (confirm mode).
	CreatePolicyProposal(ctx context.Context, p PolicyProposal) (PolicyProposal, error)
	GetPolicyProposal(ctx context.Context, id string) (PolicyProposal, error)
	ListPolicyProposals(ctx context.Context, f PolicyProposalFilter) ([]PolicyProposal, error)
	// DecidePolicyProposal approves or denies a pending proposal. appliedID is the
	// directive created on approval. false when it was no longer pending.
	DecidePolicyProposal(ctx context.Context, id, status, by, appliedID string, at time.Time) (bool, error)

	// Questions (PRD §5.8b).
	CreateQuestion(ctx context.Context, q Question) (Question, error)
	GetQuestion(ctx context.Context, id string) (Question, error)
	// UpdateQuestion writes every mutable field of an existing question.
	UpdateQuestion(ctx context.Context, q Question) error
	ListQuestions(ctx context.Context, f QuestionFilter) ([]Question, error)
	// AppendQuestionMessage adds a side-conversation message (seq assigned).
	AppendQuestionMessage(ctx context.Context, m QuestionMessage) (QuestionMessage, error)
	ListQuestionMessages(ctx context.Context, questionID string) ([]QuestionMessage, error)
	AddQuestionReject(ctx context.Context, r QuestionReject) error
	ListQuestionRejects(ctx context.Context, since time.Time) ([]QuestionReject, error)

	// Reviews (SYR-H50YW): one per task or chat. GetReview takes a task id or a chat id
	// (the other "") and is ErrNotFound when the session has none. SaveReview inserts or
	// updates the session's review (id/sid assigned on insert, updated_at bumped).
	GetReview(ctx context.Context, taskID, chatID string) (Review, error)
	SaveReview(ctx context.Context, r Review) (Review, error)
	// ListReviews returns every review, oldest first.
	ListReviews(ctx context.Context) ([]Review, error)
	// ListTrackedPRReviews returns, oldest first, the task reviews with a PR/MR on a
	// remote that may still change: its own PR open (or of unknown state), or a
	// multi-repo issue's other PRs present.
	ListTrackedPRReviews(ctx context.Context) ([]Review, error)
	// MarkReviewCommentSeen records a PR/MR review comment as processed for taskID.
	// Returns true if it was not seen before, false if already recorded.
	MarkReviewCommentSeen(ctx context.Context, taskID, commentID string, at time.Time) (bool, error)
	// ReviewCommentSeen reports whether a PR/MR review comment was processed for taskID.
	ReviewCommentSeen(ctx context.Context, taskID, commentID string) (bool, error)
	// AddReviewDecision records a Review decision for the decision timing; its Round is
	// assigned (1 + the decisions recorded before on its Subject).
	AddReviewDecision(ctx context.Context, d ReviewDecision) (ReviewDecision, error)
	// ListReviewDecisions returns the Review decisions made at or after f.Since, newest
	// first.
	ListReviewDecisions(ctx context.Context, f ReviewDecisionFilter) ([]ReviewDecision, error)

	// Devices (SYR-W0P8B). CreateDevice assigns id/sid when empty. GetDeviceBySecretHash
	// returns revoked and expired devices too: callers decide. ListDevices returns the
	// devices that are not revoked, most recently used first.
	CreateDevice(ctx context.Context, d Device) (Device, error)
	GetDevice(ctx context.Context, id string) (Device, error)
	GetDeviceBySecretHash(ctx context.Context, hash string) (Device, error)
	ListDevices(ctx context.Context) ([]Device, error)
	// TouchDevice records a use: last_used_at, the sliding expires_at, and where from.
	TouchDevice(ctx context.Context, id string, at, expiresAt time.Time, ip, userAgent string) error
	RenameDevice(ctx context.Context, id, name string) error
	// RevokeDevice revokes a device; false when it was not active.
	RevokeDevice(ctx context.Context, id string, at time.Time) (bool, error)

	// Pairing codes (SYR-V5JZB, SYR-A29CT). CreatePairingCode assigns id/sid when empty.
	CreatePairingCode(ctx context.Context, p PairingCode) (PairingCode, error)
	GetPairingCodeByHash(ctx context.Context, codeHash string) (PairingCode, error)
	GetPairingCodeByPollHash(ctx context.Context, pollHash string) (PairingCode, error)
	// DecidePairingCode approves or denies a pending, unexpired login code; false when it
	// was not pending.
	DecidePairingCode(ctx context.Context, id string, approve bool, by string, at time.Time) (bool, error)
	// RedeemPairingCode atomically marks a code used and creates its device. It succeeds
	// once, only before expiry, and (for login codes) only after approval; otherwise it
	// returns false and creates nothing.
	RedeemPairingCode(ctx context.Context, codeID string, d Device, at time.Time) (Device, bool, error)
	// PruneAuth deletes pairing codes that expired before cutoff and devices revoked
	// before it (expired devices stay: they are rejected and visible as expired).
	PruneAuth(ctx context.Context, cutoff time.Time) error

	UpsertMemory(ctx context.Context, m MemoryEntry) error
	ListMemory(ctx context.Context, scope string, limit int) ([]MemoryEntry, error)
	DeleteMemory(ctx context.Context, scope, key string) error

	// Subscriptions (docs/design/subscriptions.md, SYR-N1YZ4).
	CreateSubscription(ctx context.Context, p Subscription) (Subscription, error)
	GetSubscription(ctx context.Context, idOrName string) (Subscription, error)
	ListSubscriptions(ctx context.Context, f SubscriptionFilter) ([]Subscription, error)
	UpdateSubscription(ctx context.Context, p Subscription) error
	DeleteSubscription(ctx context.Context, id string) error
	// ReorderSubscriptions puts the subscriptions in the order of ids, which names
	// every one exactly once (else ErrConflict).
	ReorderSubscriptions(ctx context.Context, ids []string) error
	AcquireSubscriptionSlot(ctx context.Context, id string) (bool, error)
	ReleaseSubscriptionSlot(ctx context.Context, id string) error
	ResetAllSubscriptionActiveSlots(ctx context.Context) error
	RecoverExpiredSubscriptionCooldowns(ctx context.Context, now time.Time) (int64, error)

	// Isolated Agent Profiles & Setup Bindings (docs/design/isolated-agent-profiles.md, SYR-8WRQY).
	CreateAgentProfile(ctx context.Context, p AgentProfileRecord) (AgentProfileRecord, error)
	GetAgentProfile(ctx context.Context, idOrName string) (AgentProfileRecord, error)
	ListAgentProfiles(ctx context.Context) ([]AgentProfileRecord, error)
	UpdateAgentProfile(ctx context.Context, p AgentProfileRecord) error
	DeleteAgentProfile(ctx context.Context, idOrName string) error
	UpsertAgentSetupBinding(ctx context.Context, b AgentSetupBinding) error
	GetAgentSetupBinding(ctx context.Context, scopeType SetupScope, scopeID string) (AgentSetupBinding, error)
	ListAgentSetupBindings(ctx context.Context) ([]AgentSetupBinding, error)
	DeleteAgentSetupBinding(ctx context.Context, scopeType SetupScope, scopeID string) error

	Close() error
}

// Metric periods (MetricSample.Period, seconds).
const (
	MetricMinute = 60
	MetricHour   = 3600
)

// MetricSample is one subject's load over one period: a task's, chat's or observed
// session's processes, or a machine's agent or other load. CPU is 100 per fully used
// core; RSS is in MB. Averages are weighted by N, the heartbeats folded in.
type MetricSample struct {
	Subject  string    `json:"subject"`
	WorkerID string    `json:"worker_id"`
	Period   int       `json:"period"`
	At       time.Time `json:"t"`
	N        int       `json:"n"`
	CPUAvg   float64   `json:"cpu_avg"`
	CPUMax   float64   `json:"cpu_max"`
	RSSAvg   float64   `json:"rss_avg_mb"`
	RSSMax   float64   `json:"rss_max_mb"`
	ProcsMax int       `json:"procs_max"`
}

// MetricFilter selects metric rows: one period, the subjects listed (or every
// subject of WorkerID), from Since until Until (exclusive; zero = open).
type MetricFilter struct {
	Subjects     []string
	WorkerID     string
	Period       int
	Since, Until time.Time
	Limit        int
}

// MetricRollupResult counts what one RollupMetrics run did.
type MetricRollupResult struct {
	Hourly int64
	Pruned int64
}
