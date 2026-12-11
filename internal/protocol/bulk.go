package protocol

import (
	"net/url"
	"strings"
)

// Uncompressed bulk binary channel: a dedicated WebSocket alongside the compressed JSON
// control link so large binary transfers (blobs, file downloads/uploads, update archives,
// relayed transfers) never run through permessage-deflate, never pollute the control
// link's deflate dictionary, and never head-of-line block heartbeats, RPCs or PTYs.
const (
	// BulkAttachPath is the HTTP path of the uncompressed bulk WebSocket upgrade on
	// syred's local socket (alongside AttachPath).
	BulkAttachPath = "/syred/bulk"
	// BulkWorkerPath is the HTTP path of the uncompressed bulk WebSocket upgrade on the
	// hub (alongside /ws/worker).
	BulkWorkerPath = "/ws/worker/bulk"
	// WorkerIDHeader identifies which worker's link an outbound bulk WebSocket binds to
	// (verified against the authenticated machine credential).
	WorkerIDHeader = "X-Syre-Worker"
	// LinkTokenHeader carries the per-link secret token minted by the hub for one live
	// control link, binding the bulk WebSocket strictly to that link.
	LinkTokenHeader = "X-Syre-Link-Token"

	// MsgBulkReady (hub -> syred) delivers the per-link token once worker.hello is
	// accepted.
	MsgBulkReady = "bulk.ready"
	// MsgBulkDial (either direction) asks the dialing side of the link (syred for
	// outbound, hub for ssh/local) to open the uncompressed bulk WebSocket now.
	MsgBulkDial = "bulk.dial"
)

// BulkReadyPayload is the payload of MsgBulkReady.
type BulkReadyPayload struct {
	Token string `json:"token"`
}

// BulkURL derives the hub's bulk WebSocket URL from a worker's configured ControllerURL
// (e.g. "wss://hub.example/ws/worker" -> "wss://hub.example/ws/worker/bulk").
func BulkURL(controllerURL string) string {
	u, err := url.Parse(strings.TrimSpace(controllerURL))
	if err != nil {
		return strings.TrimRight(controllerURL, "/") + "/bulk"
	}
	p := strings.TrimRight(u.Path, "/")
	if strings.HasSuffix(p, "/bulk") {
		u.Path = p
		return u.String()
	}
	u.Path = p + "/bulk"
	return u.String()
}

// IsBulkFrame reports whether raw is a bulk binary chunk frame that belongs on the
// uncompressed bulk channel rather than the compressed control/PTY link.
func IsBulkFrame(raw []byte) bool {
	if len(raw) == 0 {
		return false
	}
	switch raw[0] {
	case FrameTransferChunk, FrameBlobChunk, FrameBlobData, FrameStreamData:
		return true
	}
	return false
}
