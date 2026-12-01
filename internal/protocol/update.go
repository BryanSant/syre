package protocol

// Self-update (SYR-6CE34, SYR-8S8HF). The hub updates itself first, then tells every
// syred whose version differs to update to the hub's version.
//
// FROZEN: worker.update, worker.update.chunk(.request) and worker.update.status are the
// one cross-version surface of the worker protocol. A hub must be able to update a syred
// built from any earlier release, so these messages and their fields only ever gain
// optional fields; nothing here is renamed, removed or given a new meaning. The test
// TestUpdateProtocolFrozen pins their wire form.
const (
	// MsgWorkerUpdate (hub → syred): update to Version now. syred downloads the archive
	// from the hub in chunks, verifies it against the signed SHA256SUMS with the release
	// key built into syred (the hub is not trusted to vouch for the archive), stops its
	// sessions cleanly, swaps its binary and restarts.
	MsgWorkerUpdate = "worker.update"
	// MsgWorkerUpdateChunkRequest (syred → hub): send the archive bytes at Offset.
	MsgWorkerUpdateChunkRequest = "worker.update.chunk.request"
	// MsgWorkerUpdateChunk (hub → syred): archive bytes, the answer to a chunk request.
	MsgWorkerUpdateChunk = "worker.update.chunk"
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

// WorkerUpdateChunkRequest is the payload of MsgWorkerUpdateChunkRequest.
type WorkerUpdateChunkRequest struct {
	Version string `json:"version"`
	Archive string `json:"archive"`
	Offset  int64  `json:"offset"`
	// Length is the most bytes wanted (the hub may send fewer).
	Length int `json:"length"`
}

// WorkerUpdateChunk is the payload of MsgWorkerUpdateChunk.
type WorkerUpdateChunk struct {
	Version string `json:"version"`
	Archive string `json:"archive"`
	Offset  int64  `json:"offset"`
	Data    []byte `json:"data,omitempty"`
	// EOF: no bytes follow Offset+len(Data).
	EOF bool `json:"eof,omitzero"`
	// Error: the hub cannot serve the archive (no longer staged, ...).
	Error string `json:"error,omitempty"`
}

// Update states syred reports.
const (
	UpdateStateDownloading = "downloading"
	UpdateStateVerifying   = "verifying"
	UpdateStateStopping    = "stopping"
	// UpdateStateRestarting is the last report before syred restarts on the new binary;
	// it carries what the update interrupted.
	UpdateStateRestarting = "restarting"
	UpdateStateFailed     = "failed"
	// UpdateStateUnsupported: this syred cannot update itself (a package manager or a
	// container image owns its binary); Error says how to update it.
	UpdateStateUnsupported = "unsupported"
)

// WorkerUpdateStatus is the payload of MsgWorkerUpdateStatus.
type WorkerUpdateStatus struct {
	Version string `json:"version"`
	State   string `json:"state"`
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
