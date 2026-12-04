package protocol

import (
	"encoding/binary"
	"errors"
	"time"
)

// Transfer execution (SYR-M32P9, docs/design/transfer-channel.md). The hub moves repo
// state from machine A to machine B (controller Hub.MoveRepoState):
//
//  1. transfer.prepare (hub → A): A writes the bundle or worktree tarball into its own
//     outbox and answers with its size, SHA-256 and the repo's remote.
//  2. Shared remote, when B has a checkout of the same remote (bundles only):
//     transfer.remote.push (hub → A) pushes the refs under refs/syre/transfer/<id>/,
//     transfer.remote.fetch (hub → B) fetches them into B's checkout, and
//     transfer.remote.cleanup (hub → A) deletes them from the remote again.
//  3. Otherwise, with a grant: transfer.expect (hub → B), then transfer.send (hub → A).
//     A runs ssh to B (direct; `syred receive` is the forced command) and, when that
//     fails before B accepts the grant, relays through the hub: transfer.relay.open
//     (A → hub → B), binary chunk frames of encoded bytes (A → hub → B; the hub never
//     decodes them), transfer.relay.ack (B → hub → A) for flow control,
//     transfer.relay.close (A → hub → B) and transfer.relay.done (B → hub).
//  4. transfer.commit (hub → B) moves the staged data into place once A's checksum
//     matches B's receipt; transfer.discard drops it otherwise.
//
// transfer.probe (hub → A) checks that A can ssh to B with its transfer key, without
// a grant; the hub caches the answer.
const (
	MsgTransferPrepare        = "transfer.prepare"
	MsgTransferPrepareResult  = "transfer.prepare.result"
	MsgTransferExpect         = "transfer.expect"
	MsgTransferExpectResult   = "transfer.expect.result"
	MsgTransferSend           = "transfer.send"
	MsgTransferSendResult     = "transfer.send.result"
	MsgTransferProbe          = "transfer.probe"
	MsgTransferProbeResult    = "transfer.probe.result"
	MsgTransferCommit         = "transfer.commit"
	MsgTransferCommitResult   = "transfer.commit.result"
	MsgTransferDiscard        = "transfer.discard"
	MsgTransferRemotePush     = "transfer.remote.push"
	MsgTransferRemotePushRes  = "transfer.remote.push.result"
	MsgTransferRemoteFetch    = "transfer.remote.fetch"
	MsgTransferRemoteFetchRes = "transfer.remote.fetch.result"
	MsgTransferRemoteCleanup  = "transfer.remote.cleanup"

	MsgTransferRelayOpen   = "transfer.relay.open"
	MsgTransferRelayOpened = "transfer.relay.opened"
	MsgTransferRelayAck    = "transfer.relay.ack"
	MsgTransferRelayClose  = "transfer.relay.close"
	MsgTransferRelayAbort  = "transfer.relay.abort"
	MsgTransferRelayDone   = "transfer.relay.done"
)

// Transfer paths, in the order the hub tries them.
const (
	TransferPathRemote = "remote"
	TransferPathDirect = "direct"
	TransferPathRelay  = "relay"
)

// TransferRemoteRefPrefix is where a transfer's refs go on a shared remote and in B's
// checkout: refs/syre/transfer/<transfer id>/<ref without refs/>.
const TransferRemoteRefPrefix = "refs/syre/transfer/"

// TransferPreparePayload asks A to write a bundle (Repo and Refs; no Refs means the
// checked-out branch), a worktree tarball (Dir: the work tree's tracked and
// untracked, non-ignored files), or an explicit set of files (Dir + Paths) into its
// outbox under TransferID.
type TransferPreparePayload struct {
	TransferID string   `json:"transfer_id"`
	Kind       string   `json:"kind"`
	Repo       string   `json:"repo,omitempty"`
	Refs       []string `json:"refs,omitempty"`
	Dir        string   `json:"dir,omitempty"`
	Paths      []string `json:"paths,omitempty"`
}

// TransferPrepareResult answers transfer.prepare.
type TransferPrepareResult struct {
	OK    bool   `json:"ok"`
	Error string `json:"error,omitempty"`
	// Bytes and SHA256 describe the prepared data before encoding.
	Bytes  int64  `json:"bytes"`
	SHA256 string `json:"sha256,omitempty"`
	Files  int    `json:"files,omitzero"`
	// Refs maps each bundled ref to its commit. RemoteURL is the repo's primary remote
	// (normalized), "" when it has none; Repo is the repository root.
	Refs      map[string]string `json:"refs,omitempty"`
	RemoteURL string            `json:"remote_url,omitempty"`
	Repo      string            `json:"repo,omitempty"`
}

// TransferDirect is how A reaches B over ssh: B's SSH target and the host key lines the
// hub knows for it (trusted on top of A's own known_hosts).
type TransferDirect struct {
	Target     string   `json:"target"`
	KnownHosts []string `json:"known_hosts,omitempty"`
}

// TransferExpectPayload tells B a transfer is coming: the signed grant and the sender's
// daemon key the hub has on record (the relay sink checks the grant against it).
type TransferExpectPayload struct {
	Grant        SignedTransferGrant `json:"grant"`
	SenderPubKey string              `json:"sender_pubkey"`
}

// TransferExpectResult answers transfer.expect.
type TransferExpectResult struct {
	OK        bool   `json:"ok"`
	Error     string `json:"error,omitempty"`
	FreeBytes uint64 `json:"free_bytes,omitzero"`
}

// TransferSendPayload asks A to send its prepared transfer: directly when Direct is
// set, and through the hub when Relay is set and the direct connection failed before
// B accepted the grant (or Direct is nil).
type TransferSendPayload struct {
	PrepareID string              `json:"prepare_id"` // the transfer.prepare outbox entry
	Grant     SignedTransferGrant `json:"grant"`
	Direct    *TransferDirect     `json:"direct,omitzero"`
	Relay     bool                `json:"relay"`
}

// TransferReceipt is what B staged: encoded and decoded byte counts and the SHA-256 of
// the decoded data.
type TransferReceipt struct {
	TransferID   string    `json:"transfer_id"`
	OK           bool      `json:"ok"`
	Error        string    `json:"error,omitempty"`
	Kind         string    `json:"kind,omitempty"`
	Encoding     string    `json:"encoding,omitempty"`
	Dest         string    `json:"dest,omitempty"`
	Path         string    `json:"path,omitempty"` // TransferPath*
	EncodedBytes int64     `json:"encoded_bytes"`
	DecodedBytes int64     `json:"decoded_bytes"`
	SHA256       string    `json:"sha256,omitempty"`
	StagedAt     time.Time `json:"staged_at,omitzero"`
}

// TransferSendResult answers transfer.send.
type TransferSendResult struct {
	OK    bool   `json:"ok"`
	Error string `json:"error,omitempty"`
	Path  string `json:"path,omitempty"` // the path that carried the data
	// DirectError is why the direct path was not used ("" when it was, or not tried).
	DirectError string `json:"direct_error,omitempty"`
	// Accepted: B accepted (spent) the grant on the direct path, so no relay follows.
	Accepted     bool   `json:"accepted,omitzero"`
	EncodedBytes int64  `json:"encoded_bytes"`
	DecodedBytes int64  `json:"decoded_bytes"`
	SHA256       string `json:"sha256,omitempty"`
	// Receipt is B's answer on the direct path (the relay's is transfer.relay.done).
	Receipt *TransferReceipt `json:"receipt,omitzero"`
}

// TransferProbePayload asks A whether it can reach To's syred receive over ssh.
type TransferProbePayload struct {
	To     string         `json:"to"`
	Direct TransferDirect `json:"direct"`
}

// TransferProbeResult answers transfer.probe.
type TransferProbeResult struct {
	OK     bool   `json:"ok"`
	Error  string `json:"error,omitempty"`
	Millis int64  `json:"millis"`
}

// TransferCommitPayload asks B to move Dest into place when its receipt's SHA-256 is
// SHA256 (a mismatch discards it).
type TransferCommitPayload struct {
	TransferID string `json:"transfer_id"`
	Dest       string `json:"dest"`
	SHA256     string `json:"sha256"`
}

// TransferCommitResult answers transfer.commit.
type TransferCommitResult struct {
	OK    bool   `json:"ok"`
	Error string `json:"error,omitempty"`
	Path  string `json:"path,omitempty"` // where the data is now, on B
}

// TransferDiscardPayload drops a transfer's outbox entry (A) or staged data (B, Dest).
type TransferDiscardPayload struct {
	TransferID string `json:"transfer_id"`
	Dest       string `json:"dest,omitempty"`
}

// TransferRemotePushPayload asks A to push the prepared transfer's refs to the remote
// of Repo whose URL is RemoteURL, under refs/syre/transfer/<id>/. The cleanup message
// carries the same payload and deletes them.
type TransferRemotePushPayload struct {
	TransferID string `json:"transfer_id"`
	Repo       string `json:"repo"`
	RemoteURL  string `json:"remote_url"`
}

// TransferRemoteResult answers transfer.remote.push and transfer.remote.fetch: the
// refs pushed (or fetched) and their commits.
type TransferRemoteResult struct {
	OK    bool              `json:"ok"`
	Error string            `json:"error,omitempty"`
	Refs  map[string]string `json:"refs,omitempty"`
}

// TransferRemoteFetchPayload asks B to fetch the pushed refs into its checkout Repo of
// RemoteURL. B checks Grant (against SenderPubKey) and spends it; the fetched commits
// must be exactly Refs.
type TransferRemoteFetchPayload struct {
	Grant        SignedTransferGrant `json:"grant"`
	SenderPubKey string              `json:"sender_pubkey"`
	Repo         string              `json:"repo"`
	RemoteURL    string              `json:"remote_url"`
	Refs         map[string]string   `json:"refs"`
}

// TransferRelayPayload names one relayed transfer (open, opened, abort).
type TransferRelayPayload struct {
	TransferID string `json:"transfer_id"`
	OK         bool   `json:"ok,omitzero"`
	Error      string `json:"error,omitempty"`
}

// TransferRelayAck is B's flow control: it has consumed every chunk up to Seq.
type TransferRelayAck struct {
	TransferID string `json:"transfer_id"`
	Seq        uint64 `json:"seq"`
}

// TransferRelayClose ends a relayed stream after Chunks chunks of EncodedBytes in all.
type TransferRelayClose struct {
	TransferID   string `json:"transfer_id"`
	Chunks       uint64 `json:"chunks"`
	EncodedBytes int64  `json:"encoded_bytes"`
}

// FrameTransferChunk is the binary frame of one relayed chunk:
// [0x10][transfer id: 36 bytes][seq: 8 bytes big-endian][encoded bytes].
// Its first byte never collides with a PTY frame's.
const FrameTransferChunk byte = 0x10

// TransferChunkHeaderSize is the chunk frame's header length.
const TransferChunkHeaderSize = 1 + FrameTaskIDSize + 8

// MaxTransferChunk is the most encoded bytes one chunk frame carries.
const MaxTransferChunk = 256 << 10

// ErrBadTransferChunk is a malformed chunk frame.
var ErrBadTransferChunk = errors.New("malformed transfer chunk frame")

// EncodeTransferChunk builds a chunk frame.
func EncodeTransferChunk(transferID string, seq uint64, data []byte) ([]byte, error) {
	if len(transferID) != FrameTaskIDSize || len(data) > MaxTransferChunk {
		return nil, ErrBadTransferChunk
	}
	buf := make([]byte, TransferChunkHeaderSize+len(data))
	buf[0] = FrameTransferChunk
	copy(buf[1:], transferID)
	binary.BigEndian.PutUint64(buf[1+FrameTaskIDSize:], seq)
	copy(buf[TransferChunkHeaderSize:], data)
	return buf, nil
}

// IsTransferChunk reports whether raw is a chunk frame (by its first byte).
func IsTransferChunk(raw []byte) bool { return len(raw) > 0 && raw[0] == FrameTransferChunk }

// DecodeTransferChunk parses a chunk frame; data aliases raw.
func DecodeTransferChunk(raw []byte) (transferID string, seq uint64, data []byte, err error) {
	if len(raw) < TransferChunkHeaderSize || raw[0] != FrameTransferChunk || len(raw)-TransferChunkHeaderSize > MaxTransferChunk {
		return "", 0, nil, ErrBadTransferChunk
	}
	return string(raw[1 : 1+FrameTaskIDSize]), binary.BigEndian.Uint64(raw[1+FrameTaskIDSize:]), raw[TransferChunkHeaderSize:], nil
}
