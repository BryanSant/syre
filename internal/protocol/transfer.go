package protocol

import "time"

// Fleet transfer channel keys and grants (SYR-DRQAZ, docs/design/transfer-channel.md).
// The daemon's public key rides worker.hello (WorkerInfo.TransferPubKey); its private
// key never leaves the machine and is in no message.
const (
	// MsgTransferPeers (hub → worker) carries the hub's grant key and the current
	// daemon key of every machine in the fleet. syred stores the grant key, re-keys the
	// peer lines it has and drops lines for peers no longer listed; it adds none. Sent
	// after hello and whenever a machine's key changes or a machine is removed.
	MsgTransferPeers = "transfer.peers"
	// MsgTransferPeerAdd (hub → worker, request) asks syred to allow one peer daemon's
	// key to run `syred receive --from=<peer>` here; answered with
	// MsgTransferPeerAddResult (same envelope id).
	MsgTransferPeerAdd       = "transfer.peer.add"
	MsgTransferPeerAddResult = "transfer.peer.add.result"
)

// TransferPeer is one machine's daemon key.
type TransferPeer struct {
	WorkerID  string `json:"worker_id"`
	PublicKey string `json:"public_key"` // "ssh-ed25519 AAAA..."
}

// TransferPeersPayload is MsgTransferPeers.
type TransferPeersPayload struct {
	HubID string `json:"hub_id"`
	// GrantKey is the hub's ed25519 grant verification key (base64, raw 32 bytes).
	GrantKey string         `json:"grant_key"`
	Peers    []TransferPeer `json:"peers"`
}

// TransferPeerAddPayload is MsgTransferPeerAdd.
type TransferPeerAddPayload struct {
	HubID    string       `json:"hub_id"`
	GrantKey string       `json:"grant_key"`
	Peer     TransferPeer `json:"peer"`
}

// TransferPeerAddResult answers MsgTransferPeerAdd.
type TransferPeerAddResult struct {
	OK      bool   `json:"ok"`
	Changed bool   `json:"changed,omitzero"`
	Error   string `json:"error,omitempty"`
}

// TransferKind is what a transfer carries (TransferGrant.Kind).
type TransferKind string

// TransferKindFiles is the one transfer kind: a tarball of named files that are not
// git's business (binaries, screenshots, logs; SYR-ZDB03). Git state moves through the
// hub's shadow repos (docs/design/snapshots.md), never this channel.
const TransferKindFiles TransferKind = "files"

// TransferEncoding is how the bytes after the grant are encoded on the wire, on the
// direct path and the relay alike (SYR-H41JX, internal/transfer/encoding).
type TransferEncoding string

const (
	TransferEncodingNone TransferEncoding = "none" // content known to be compressed already (tests)
	TransferEncodingZstd TransferEncoding = "zstd" // file tarballs
)

// TransferGrant is the hub's authorization of one transfer: one sender key, one
// receiver, one staging name, a byte cap and an expiry.
type TransferGrant struct {
	TransferID string `json:"transfer_id"`
	HubID      string `json:"hub_id"`
	From       string `json:"from"` // sending worker id
	To         string `json:"to"`   // receiving worker id
	// SenderKey is the SHA256 fingerprint of the one daemon key that may use the grant.
	SenderKey string       `json:"sender_key"`
	Kind      TransferKind `json:"kind"`
	Dest      string       `json:"dest"` // a staging name the receiver resolves, never a path
	// Encoding is signed, so the receiver decodes what the hub chose, never what the
	// sender claims.
	Encoding TransferEncoding `json:"encoding"`
	// MaxBytes caps the decoded bytes the receiver stages (the encoded stream is capped
	// at encoding.MaxEncoded(MaxBytes)).
	MaxBytes int64     `json:"max_bytes"`
	IssuedAt time.Time `json:"issued_at"`
	NotAfter time.Time `json:"not_after"`
}

// SignedTransferGrant is a grant as it travels: the exact JSON bytes the hub signed
// (base64) and its ed25519 signature (base64).
type SignedTransferGrant struct {
	Payload   string `json:"payload"`
	Signature string `json:"signature"`
}
