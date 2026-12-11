package protocol

// Self-update (SYR-6CE34, SYR-8S8HF). The hub updates itself first, then tells every
// syred whose version differs to update to the hub's version.
const (
	// MsgWorkerUpdate (hub → syred): update to Version now. syred pulls the archive from
	// the hub over the uncompressed bulk stream channel (StreamKindWorkerUpdate),
	// verifies it against the signed SHA256SUMS with the release key built into syred
	// (the hub is not trusted to vouch for the archive), stops its sessions cleanly,
	// swaps its binary and restarts.
	MsgWorkerUpdate = "worker.update"
	// MsgWorkerUpdateStatus (syred → hub): progress, failure, or the report sent just
	// before syred restarts (spooled, so it reaches the hub after the restart too).
	MsgWorkerUpdateStatus = "worker.update.status"
)

// WorkerUpdate is the payload of MsgWorkerUpdate.
type WorkerUpdate struct {
	// Version is the release to update to (the hub's version, without "v").
	Version string `json:"version"`
	// Archive is the release archive for the machine's OS and CPU
	// (syre_<version>_<os>_<arch>.tar.gz, .zip on Windows), Size its length in bytes.
	Archive string `json:"archive"`
	Size    int64  `json:"size"`
	// Sums and SumsSig are the release's SHA256SUMS and its signature, as published.
	Sums    string `json:"sums"`
	SumsSig string `json:"sums_sig"`
	// GraceSeconds bounds how long syred waits for a running turn to end after asking the
	// agent to stop, before it kills the agent (0: the default, 10 s).
	GraceSeconds int `json:"grace_seconds,omitzero"`
}

// UpdateState is where syred is in an update (WorkerUpdateStatus.State).
type UpdateState string

const (
	UpdateStateDownloading UpdateState = "downloading"
	UpdateStateVerifying   UpdateState = "verifying"
	UpdateStateStopping    UpdateState = "stopping"
	// UpdateStateRestarting is the last report before syred restarts on the new binary;
	// it carries what the update interrupted.
	UpdateStateRestarting UpdateState = "restarting"
	UpdateStateFailed     UpdateState = "failed"
	// UpdateStateUnsupported: this syred cannot update itself (a package manager or a
	// container image owns its binary); Error says how to update it.
	UpdateStateUnsupported UpdateState = "unsupported"
)

// WorkerUpdateStatus is the payload of MsgWorkerUpdateStatus.
type WorkerUpdateStatus struct {
	Version string      `json:"version"`
	State   UpdateState `json:"state"`
	// Done and Total are download progress in bytes.
	Done  int64  `json:"done,omitzero"`
	Total int64  `json:"total,omitzero"`
	Error string `json:"error,omitempty"`
	// Interrupted (UpdateStateRestarting) lists the sessions the update stopped while they
	// were busy, each with its last activity: the running tool call, background shells
	// and sub-agents. The hub tells each resumed chat what was cut off.
	Interrupted []SessionActivity `json:"interrupted,omitempty"`
	// InterruptedTasks are terminal tasks (PTY sessions) the update stopped.
	InterruptedTasks []string `json:"interrupted_tasks,omitempty"`
	// RolledBack (UpdateStateFailed): the new version did not start and the old one was
	// put back; the hub does not try that version again on its own.
	RolledBack bool `json:"rolled_back,omitzero"`
}
