package fleetapi

import (
	"fmt"
	"strings"
	"time"

	"github.com/BryanSant/syre/internal/capacity"
	"github.com/BryanSant/syre/internal/policy"
	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/running"
	"github.com/BryanSant/syre/internal/store"
)

type FleetStatusResult struct {
	Workers          []WorkerStatusView `json:"workers"`
	ActiveTasksCount int                `json:"active_tasks_count"`
	// ControllerVersion is the hub's build version (set by GET /api/fleet).
	ControllerVersion string `json:"controller_version,omitempty"`
	// Pause is the fleet-wide Pause everything state.
	Pause store.FleetPause `json:"pause"`
	// Capacity is the fleet-wide aggregated capacity pool (SYR-R3J1R).
	Capacity *FleetCapacity `json:"capacity,omitzero"`
}

type WorkerStatusView struct {
	ID   string `json:"id"`
	SID  string `json:"sid"`
	Name string `json:"name"`
	// Labels are the user's operator labels (FleetStatus only; "machine_labels" updates
	// carry changes, so a worker update without them keeps the ones the page has).
	Labels         []string                `json:"labels,omitempty"`
	HostGroup      string                  `json:"host_group"`
	OS             string                  `json:"os"`
	Arch           string                  `json:"arch"`
	Isolation      string                  `json:"isolation"`
	PermissionMode protocol.PermissionMode `json:"permission_mode"`
	Agents         []string                `json:"agents"`
	Tags           map[string]string       `json:"tags"`
	Status         store.WorkerStatus      `json:"status"`
	ActiveTasks    int                     `json:"active_tasks"`
	LastSeenAt     time.Time               `json:"last_seen_at"`
	Metrics        *protocol.WorkerMetrics `json:"metrics,omitzero"`
	Facts          *protocol.MachineFacts  `json:"facts,omitzero"`
	// Version is the worker's syred build version ("" when unknown).
	Version string `json:"version,omitempty"`
	// Launch is how the hub (re)starts this machine's syred ("", "local", "ssh");
	// LaunchState/LaunchError report the last start attempt ("starting", "failed").
	Launch string `json:"launch,omitempty"`
	// Transport is how the machine reaches the hub: "ssh" (the hub attaches over SSH),
	// "local" (the hub's own machine, over syred's socket) or "outbound" (syred
	// dials the hub with its machine credential).
	Transport   string     `json:"transport"`
	SSHTarget   string     `json:"ssh_target,omitempty"`
	LaunchState string     `json:"launch_state,omitempty"`
	LaunchError string     `json:"launch_error,omitempty"`
	LaunchAt    *time.Time `json:"launch_at,omitzero"`
	// ParentWorkerID, GuestKind and GuestTarget place a guest machine (launch
	// "guest"): the host machine it runs on, its kind ("wsl", "container", ...) and
	// the distro, container or VM it is.
	ParentWorkerID string `json:"parent_worker_id,omitempty"`
	GuestKind      string `json:"guest_kind,omitempty"`
	GuestTarget    string `json:"guest_target,omitempty"`
	// Restart is the outage of a hub-started daemon the hub cannot attach to: the host
	// is unreachable, or syred is down and being restarted (nil while connected).
	Restart *WorkerRestartView `json:"restart,omitzero"`
	// WakeLock is the host Keep Awake state (nil until reported or requested).
	WakeLock *WorkerWakeLockView `json:"wake_lock,omitzero"`
	// Load is the machine's smoothed load score (nil before its first heartbeat).
	Load *WorkerLoad `json:"load,omitzero"`
	// Admission is the machine's deterministic admission state (SYR-YQW8V).
	Admission *WorkerAdmission `json:"admission,omitzero"`
	// Share is the machine's resolved Syre Share & Boost-when-away state (SYR-6KKCC).
	Share *policy.ShareResolution `json:"share,omitzero"`
	// Drained machines finish their current work and accept nothing new.
	Drained   bool       `json:"drained"`
	DrainedAt *time.Time `json:"drained_at,omitzero"`
	// DefaultShell is the operator's preferred terminal shell ID for this machine
	// ("" = worker default).
	DefaultShell string `json:"default_shell,omitempty"`
	// AgentsUseGitBash, on Windows machines with Git Bash installed, configures
	// supported agent drivers to use Git Bash for their shell tool (default true).
	AgentsUseGitBash bool `json:"agents_use_git_bash"`
	// Spool is the machine's outbound spool as it last reported it (size, oldest unsent
	// record, replay progress, full); nil before its first report.
	Spool *protocol.SpoolStatus `json:"spool,omitzero"`
	// ReconnectingAfterSleep is set while the hub, just woken from sleep, waits for this
	// machine to re-attach (hub_wake.go).
	ReconnectingAfterSleep bool `json:"reconnecting_after_sleep,omitzero"`
	// ClockSkewMS is the connected machine's clock minus the hub's, in milliseconds
	// (positive: fast); nil while it is not connected. ClockSkewWarn is set past
	// clockskew.WarnAfter (SYR-Q73K8).
	ClockSkewMS   *int64 `json:"clock_skew_ms,omitzero"`
	ClockSkewWarn bool   `json:"clock_skew_warn,omitzero"`
	// Policy is the machine policy the user set (nil: none). Read-only for MCP.
	Policy *protocol.MachinePolicy `json:"policy,omitzero"`
	// PolicyRefusing says why the machine's policy refuses new work right now (control-
	// only, quiet hours, sessions, load, RAM floor); absent when it takes work (SYR-V4RER).
	PolicyRefusing *PolicyRefusal `json:"policy_refusing,omitzero"`
	// Headroom is the machine's estimated room for new work (online machines with a
	// heartbeat; SYR-0AANJ).
	Headroom *capacity.Headroom `json:"headroom,omitzero"`
	// Meters are the machine's CPU, memory and disk meters with the admission limits the
	// gate holds automatic work at (online machines; machine_meters.go).
	Meters *MachineMeters `json:"meters,omitzero"`
}

// WorkerLoad is a machine's load as shown in the fleet views.
type WorkerLoad struct {
	// Score is the smoothed 0..1 score; Raw the latest unsmoothed one.
	Score float64            `json:"score"`
	Raw   float64            `json:"raw"`
	Level capacity.LoadLevel `json:"level"`
	// Cause is the component that dominates the raw score.
	Cause capacity.LoadCause `json:"cause"`
	// Components are the latest 0..1 component values (absent when unknown).
	Components map[capacity.LoadCause]float64 `json:"components,omitempty"`
	// Full is set when the machine is at the session limit its user set (machine policy
	// max_sessions or a throttle).
	Full      bool      `json:"full,omitzero"`
	UpdatedAt time.Time `json:"updated_at"`

	// Demand is the smoothed score without the "never cooler than heavy" floor (set
	// when DemandKnown): what admission's hold band weighs. The floor shows conditions
	// the gate checks on their own (full, RAM saturated, cooling down); fed back into
	// the hold band it would keep a machine shut for a heartbeat or more after they end.
	Demand      float64 `json:"-"`
	DemandKnown bool    `json:"-"`
}

// HoldScore is the load admission's hold band weighs.
func (l *WorkerLoad) HoldScore() float64 {
	if l.DemandKnown {
		return l.Demand
	}
	return l.Score
}

// FleetLoad is the fleet's load on the machines' cool-to-hot spectrum (capacity.LoadLevelOf).
type FleetLoad struct {
	Score float64            `json:"score"`
	Level capacity.LoadLevel `json:"level"`
	Cause capacity.LoadCause `json:"cause,omitempty"`
}

// AdmissionState is a machine's admission state (SYR-YQW8V): deterministic two-tier
// watermark hysteresis separating "admit new work", "hold queue while running work
// finishes", and "shed running work".
type AdmissionState string

const (
	AdmissionAccepting   AdmissionState = "accepting"
	AdmissionPacing      AdmissionState = "pacing"
	AdmissionHolding     AdmissionState = "holding"
	AdmissionCoolingDown AdmissionState = "cooling_down"
	AdmissionFull        AdmissionState = "full"
	AdmissionPaused      AdmissionState = "paused"
	// AdmissionOffline is a disconnected machine's state in the fleet's capacity
	// (NodeCapacitySummary, FleetCapacity.MachineStates); evaluate never answers it.
	AdmissionOffline AdmissionState = "offline"
)

// WorkerAdmission is a machine's deterministic admission state for new work.
type WorkerAdmission struct {
	State         AdmissionState `json:"state"`
	Reason        string         `json:"reason,omitempty"`
	NextAdmitAt   *time.Time     `json:"next_admit_at,omitzero"`
	CooldownUntil *time.Time     `json:"cooldown_until,omitzero"`
}

// CoolingDown is a's state while the machine cools down after a memory-pressure shed.
func (a WorkerAdmission) CoolingDown(until, now time.Time) WorkerAdmission {
	a.State = AdmissionCoolingDown
	a.CooldownUntil = &until
	a.Reason = fmt.Sprintf("cooling down after memory-pressure shed (%s left)", until.Sub(now).Round(time.Second))
	return a
}

// WorkerWakeLockView is the per-worker wake lock state in WorkerStatusView.
type WorkerWakeLockView struct {
	// Desired is the effective hub-side wish (per-worker override, else the fleet-wide
	// setting); nil when nobody asked for anything.
	Desired *bool `json:"desired,omitzero"`
	protocol.HostWakeLockState
}

// WorkerRestartView is the outage of a machine the hub starts and cannot attach to.
type WorkerRestartView struct {
	// State is "unreachable" (ssh cannot reach the host: the hub keeps re-dialing),
	// "down" (the host answers, syred is not running: the hub restarts it), or
	// "in_use" (syred is attached to another hub: not restarted).
	State string `json:"state"`
	// Attempt counts the restarts in this outage; NextAt is the earliest next one.
	Attempt int        `json:"attempt,omitempty"`
	NextAt  *time.Time `json:"next_at,omitzero"`
	// Error is the last attach error.
	Error string    `json:"error,omitempty"`
	Since time.Time `json:"since"`
}

// MachineDaemonStatus is GET /api/workers/{id}/daemon.
type MachineDaemonStatus struct {
	WorkerID string `json:"worker_id"`
	// Via is how the hub asked: "local" (its own machine), "ssh" or "guest"; "" when it
	// did not ask (the machine is connected, or it cannot ask).
	Via string `json:"via,omitempty"`
	// Report is what `syred status --json` said there.
	Report *running.Report `json:"report,omitempty"`
	// CannotAsk says why the hub cannot ask this machine.
	CannotAsk string `json:"cannot_ask,omitempty"`
	// Summary is the answer in one line, for the machine's detail and `syre status`.
	Summary string    `json:"summary"`
	At      time.Time `json:"at"`
}

// FleetPauseState is the GET/POST /api/fleet/pause and POST /api/fleet/stop response.
type FleetPauseState struct {
	store.FleetPause
	// Affected counts the sessions the call suspended, stopped, or resumed.
	Affected int `json:"affected,omitzero"`
	GraceS   int `json:"grace_s,omitzero"`
}

// WorkerControlResult is the response of machine-scope interventions.
type WorkerControlResult struct {
	OK       bool   `json:"ok"`
	WorkerID string `json:"worker_id"`
	Drained  bool   `json:"drained"`
	Affected int    `json:"affected"`
	GraceS   int    `json:"grace_s,omitzero"`
}

// PolicyRefusal is why a machine's policy refuses new work now.
type PolicyRefusal struct {
	Rule    string `json:"rule"`
	Message string `json:"message"`
}

// CredentialRotation reports what a rotation did for one machine.
type CredentialRotation struct {
	WorkerID  string         `json:"worker_id"`
	WorkerSID string         `json:"worker_sid,omitempty"`
	Name      string         `json:"name"`
	Action    RotationAction `json:"action"`
	NeedsJoin bool           `json:"needs_join,omitzero"`
	Error     string         `json:"error,omitempty"`
}

// RotationAction is what a credential rotation did for one machine.
type RotationAction string

const (
	// RotationRevoked: its credentials are revoked; it needs a new join code.
	RotationRevoked RotationAction = "revoked"
	RotationFailed  RotationAction = "failed"
)

// RotationResponse is POST /api/machines/credentials/rotate.
type RotationResponse struct {
	Results   []CredentialRotation `json:"results"`
	NeedsJoin int                  `json:"needs_join"`
	Failed    int                  `json:"failed"`
}

// WorkerCapabilityKey groups machines by OS/arch, RAM size, GPU and state.
func WorkerCapabilityKey(w WorkerStatusView) string {
	osArch := strings.TrimSpace(w.OS)
	if w.Arch != "" {
		osArch += "/" + strings.TrimSpace(w.Arch)
	}
	if osArch == "" {
		osArch = "unknown"
	}
	parts := []string{osArch}
	if w.Facts != nil && w.Facts.RAMTotalMB > 0 {
		gb := (w.Facts.RAMTotalMB + 512) / 1024
		if gb > 0 {
			parts = append(parts, fmt.Sprintf("%dGB", gb))
		}
	}
	if workerHasGPU(w) {
		parts = append(parts, "GPU")
	}
	state := "idle"
	switch {
	case w.Status != store.WorkerOnline:
		state = "offline"
	case w.Drained:
		state = "drained"
	case w.ActiveTasks > 0:
		state = "busy"
	}
	parts = append(parts, state)
	return strings.Join(parts, " ")
}

func workerHasGPU(w WorkerStatusView) bool {
	if g := strings.ToLower(strings.TrimSpace(w.Tags["gpu"])); g != "" && g != "false" && g != "0" && g != "no" {
		return true
	}
	if w.Facts != nil {
		if hasComputeGPU(w.Facts) {
			return true
		}
		for _, k := range []string{"nvidia-smi", "rocm-smi", "cuda"} {
			if strings.TrimSpace(w.Facts.Tools[k]) != "" {
				return true
			}
		}
	}
	return false
}

// hasComputeGPU reports a GPU to place compute work on: any but a small integrated one.
func hasComputeGPU(f *protocol.MachineFacts) bool {
	for _, g := range f.GPUs {
		if !g.Integrated {
			return true
		}
	}
	return false
}
