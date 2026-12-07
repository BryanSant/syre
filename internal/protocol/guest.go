package protocol

// Host-proxied guest machines (docs/design/guest-machines.md, SYR-HZNXW).
const (
	// MsgGuestList (hub → host syred): enumerate guest machines (WSL, containers, VMs).
	MsgGuestList = "guest.list"
	// MsgGuestListResult (host syred → hub): discovered guests on this host.
	MsgGuestListResult = "guest.list.result"

	// MsgGuestBootstrap (hub → host syred): install, register, and start syred in a guest.
	MsgGuestBootstrap = "guest.bootstrap"
	// MsgGuestBootstrapStage (host syred → hub): progress stage during guest bootstrap.
	MsgGuestBootstrapStage = "guest.bootstrap.stage"
	// MsgGuestBootstrapResult (host syred → hub): final outcome of guest bootstrap.
	MsgGuestBootstrapResult = "guest.bootstrap.result"

	// MsgGuestBinaryRequest (host syred → hub): pull a chunk of the guest syred binary.
	MsgGuestBinaryRequest = "guest.binary.req"
	// MsgGuestBinaryChunk (hub → host syred): chunk of the guest syred binary.
	MsgGuestBinaryChunk = "guest.binary.chunk"

	// MsgGuestStart / MsgGuestStop / MsgGuestRemove (hub → host syred): guest lifecycle.
	MsgGuestStart        = "guest.start"
	MsgGuestStartResult  = "guest.start.result"
	MsgGuestStop         = "guest.stop"
	MsgGuestStopResult   = "guest.stop.result"
	MsgGuestRemove       = "guest.remove"
	MsgGuestRemoveResult = "guest.remove.result"
	// MsgGuestStatus (hub → host syred): run `syred status --json` in the guest, for the
	// hub to say why the guest's syred is not running.
	MsgGuestStatus       = "guest.status"
	MsgGuestStatusResult = "guest.status.result"
)

// GuestState is whether a guest is running (GuestInfo.State).
type GuestState string

const (
	GuestRunning      GuestState = "running"
	GuestStopped      GuestState = "stopped"
	GuestStateUnknown GuestState = "unknown" // the runtime does not say without waking it
)

// StageStatus is how a bootstrap stage went (GuestBootstrapStage.Status, an SSH
// bootstrap's stages).
type StageStatus string

const (
	StageRunning StageStatus = "running"
	StageOK      StageStatus = "ok"
	StageSkipped StageStatus = "skipped"
	StageError   StageStatus = "error"
)

// GuestListRequest is the payload of MsgGuestList.
type GuestListRequest struct {
	// Kinds optionally limits discovery to specific guest kinds (empty = all available).
	Kinds []string `json:"kinds,omitempty"`
}

// GuestInfo describes one guest instance discovered on a host.
type GuestInfo struct {
	Kind           string     `json:"kind"`
	Target         string     `json:"target"`
	Label          string     `json:"label"`
	OS             string     `json:"os"`
	Arch           string     `json:"arch,omitempty"`
	State          GuestState `json:"state"`
	IsDefault      bool       `json:"is_default,omitzero"`
	IsDevContainer bool       `json:"is_dev_container,omitzero"`
	WorkerID       string     `json:"worker_id,omitempty"`
}

// GuestListResult is the payload of MsgGuestListResult.
type GuestListResult struct {
	Guests []GuestInfo `json:"guests,omitempty"`
	Error  string      `json:"error,omitempty"`
}

// GuestBootstrapRequest is the payload of MsgGuestBootstrap.
type GuestBootstrapRequest struct {
	// BootstrapID correlates stage events and binary chunk requests with this bootstrap.
	BootstrapID string `json:"bootstrap_id"`
	Kind        string `json:"kind"`
	Target      string `json:"target"`
	User        string `json:"user,omitempty"`
	// Name is the desired worker display name (optional; defaults to "<host>-<target>").
	Name      string `json:"name,omitempty"`
	HostGroup string `json:"host_group,omitempty"`
	// HubID and HubPublicKey let the host append the guest worker ID to authorized_keys
	// (--allow) when this host is SSH-attached.
	HubID        string `json:"hub_id,omitempty"`
	HubPublicKey string `json:"hub_public_key,omitempty"`
	Sandbox      bool   `json:"sandbox,omitzero"`
	EnableMock   bool   `json:"enable_mock,omitzero"`
}

// GuestBootstrapStage is the payload of MsgGuestBootstrapStage.
type GuestBootstrapStage struct {
	BootstrapID string      `json:"bootstrap_id"`
	Stage       string      `json:"stage"`
	Label       string      `json:"label"`
	Status      StageStatus `json:"status"`
	Detail      string      `json:"detail,omitempty"`
}

// GuestBootstrapResult is the payload of MsgGuestBootstrapResult.
type GuestBootstrapResult struct {
	BootstrapID    string `json:"bootstrap_id"`
	OK             bool   `json:"ok"`
	WorkerID       string `json:"worker_id,omitempty"`
	Name           string `json:"name,omitempty"`
	OS             string `json:"os,omitempty"`
	Arch           string `json:"arch,omitempty"`
	Exe            string `json:"exe,omitempty"`
	ServiceMode    string `json:"service_mode,omitempty"`
	HooksInstalled bool   `json:"hooks_installed,omitzero"`
	Error          string `json:"error,omitempty"`
}

// GuestBinaryRequest is the payload of MsgGuestBinaryRequest.
type GuestBinaryRequest struct {
	BootstrapID string `json:"bootstrap_id"`
	OS          string `json:"os"`
	Arch        string `json:"arch"`
	Offset      int64  `json:"offset"`
	Length      int    `json:"length"`
}

// GuestBinaryChunk is the payload of MsgGuestBinaryChunk.
type GuestBinaryChunk struct {
	BootstrapID string `json:"bootstrap_id"`
	OS          string `json:"os"`
	Arch        string `json:"arch"`
	Offset      int64  `json:"offset"`
	TotalSize   int64  `json:"total_size,omitzero"`
	SHA256      string `json:"sha256,omitempty"`
	Data        []byte `json:"data,omitempty"`
	EOF         bool   `json:"eof,omitzero"`
	Error       string `json:"error,omitempty"`
}

// GuestActionRequest is the payload of MsgGuestStart, MsgGuestStop, MsgGuestRemove and
// MsgGuestStatus.
type GuestActionRequest struct {
	WorkerID string `json:"worker_id"`
	HubID    string `json:"hub_id,omitempty"`
}

// GuestActionResult is the payload of MsgGuestStartResult, MsgGuestStopResult,
// MsgGuestRemoveResult and MsgGuestStatusResult.
type GuestActionResult struct {
	OK    bool   `json:"ok"`
	Error string `json:"error,omitempty"`
	// Output is what the guest's `syred status --json` printed (MsgGuestStatusResult).
	Output string `json:"output,omitempty"`
}
