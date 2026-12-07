package store

import (
	"time"

	"github.com/BryanSant/syre/internal/protocol"
)

// TransferKey is a machine's transfer-channel daemon public key (SYR-DRQAZ).
type TransferKey struct {
	WorkerID     string     `json:"worker_id"`
	PublicKey    string     `json:"public_key"`  // "ssh-ed25519 AAAA..."
	Fingerprint  string     `json:"fingerprint"` // "SHA256:..."
	RegisteredAt time.Time  `json:"registered_at"`
	RotatedAt    *time.Time `json:"rotated_at,omitzero"`
}

// TransferGrant is the hub's record of one grant it signed.
type TransferGrant struct {
	TransferID    string                `json:"transfer_id"`
	FromWorker    string                `json:"from_worker"`
	ToWorker      string                `json:"to_worker"`
	SenderKey     string                `json:"sender_key"` // fingerprint of the one key allowed
	Kind          protocol.TransferKind `json:"kind"`
	Dest          string                `json:"dest"`
	MaxBytes      int64                 `json:"max_bytes"`
	IssuedAt      time.Time             `json:"issued_at"`
	NotAfter      time.Time             `json:"not_after"`
	UsedAt        *time.Time            `json:"used_at,omitzero"`
	RevokedAt     *time.Time            `json:"revoked_at,omitzero"`
	RevokedReason string                `json:"revoked_reason,omitempty"`
}
