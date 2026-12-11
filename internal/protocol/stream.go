package protocol

import (
	"encoding/binary"
	"errors"
)

// Unified binary streams over the uncompressed bulk channel (JSON control messages on the
// control link + FrameStreamData binary frames on the bulk WebSocket).
//
// Two directions share the same framing:
//   - Pull (opener reads bytes from responder: fs.read, worker.update):
//     1. stream.open (opener -> responder): names kind and target.
//     2. stream.ready (responder -> opener): OK, total decoded size, chosen encoding
//     ("none" or "zstd"), or Error.
//     3. FrameStreamData (responder -> opener, bulk WS): numbered from 1, at most
//     MaxStreamChunk bytes each; final frame carries StreamFlagEOF in-band on the bulk
//     socket so EOF never races ahead of data chunks. Opener acks with stream.ack.
//   - Push (opener writes bytes to responder: file.upload):
//     1. stream.open (opener -> responder): names kind, target, total decoded size, and
//     chosen encoding ("none" or "zstd").
//     2. stream.ready (responder -> opener): OK or Error.
//     3. FrameStreamData (opener -> responder, bulk WS): numbered from 1, final frame
//     carries StreamFlagEOF. Responder acks with stream.ack.
//     4. stream.done (responder -> opener): OK + outcome metadata (e.g. remote_path) or
//     Error once the stream is persisted.
//
// stream.abort (either direction) ends a stream early.
const (
	MsgStreamOpen  = "stream.open"
	MsgStreamReady = "stream.ready"
	MsgStreamAck   = "stream.ack"
	MsgStreamDone  = "stream.done"
	MsgStreamAbort = "stream.abort"
)

// StreamKind names what a binary stream carries.
type StreamKind string

const (
	// StreamKindFSRead streams original bytes of a file on a worker to the hub (file
	// viewer, browser downloads, remote editor copy, video range playback).
	StreamKindFSRead StreamKind = "fs.read"
	// StreamKindFileUpload streams an uploaded attachment from the hub into a worker's
	// session scratch folder.
	StreamKindFileUpload StreamKind = "file.upload"
	// StreamKindWorkerUpdate streams a staged release archive from the hub to a worker
	// updating itself.
	StreamKindWorkerUpdate StreamKind = "worker.update"
	// StreamKindGuestBinary streams a guest syred binary from the hub to a host daemon
	// bootstrapping a guest machine.
	StreamKindGuestBinary StreamKind = "guest.binary"
)

// StreamOpen starts a binary stream.
type StreamOpen struct {
	ID          string           `json:"id"`
	Kind        StreamKind       `json:"kind"`
	Encoding    TransferEncoding `json:"encoding,omitempty"` // sender's encoding on push streams
	Size        int64            `json:"size,omitzero"`      // decoded size when known by opener
	Path        string           `json:"path,omitempty"`     // fs.read
	Version     string           `json:"version,omitempty"`  // fs.read version or worker.update release version
	Offset      int64            `json:"offset,omitzero"`    // fs.read byte range start
	Length      int64            `json:"length,omitzero"`    // fs.read byte range length (0 = to EOF)
	SessionID   string           `json:"session_id,omitempty"`
	Filename    string           `json:"filename,omitempty"`
	Archive     string           `json:"archive,omitempty"`      // worker.update archive filename
	BootstrapID string           `json:"bootstrap_id,omitempty"` // guest.binary
	OS          string           `json:"os,omitempty"`           // guest.binary
	Arch        string           `json:"arch,omitempty"`         // guest.binary
}

// StreamReady answers stream.open.
type StreamReady struct {
	ID       string           `json:"id"`
	OK       bool             `json:"ok"`
	Encoding TransferEncoding `json:"encoding,omitempty"` // sender's encoding on pull streams
	Size     int64            `json:"size,omitzero"`      // decoded bytes to expect on pull streams
	Version  string           `json:"version,omitempty"`  // confirmed version on fs.read
	SHA256   string           `json:"sha256,omitempty"`   // expected hex SHA-256 on guest.binary
	Code     string           `json:"code,omitempty"`     // FSRead* code on fs.read failure
	Error    string           `json:"error,omitempty"`
}

// StreamAck acknowledges stream data frames up to Seq.
type StreamAck struct {
	ID  string `json:"id"`
	Seq uint64 `json:"seq"`
}

// StreamDone reports the final outcome of a push stream (or a responder error).
type StreamDone struct {
	ID         string `json:"id"`
	OK         bool   `json:"ok"`
	RemotePath string `json:"remote_path,omitempty"`
	Filename   string `json:"filename,omitempty"`
	Size       int64  `json:"size,omitzero"`
	Error      string `json:"error,omitempty"`
}

// StreamAbort ends a stream early.
type StreamAbort struct {
	ID    string `json:"id"`
	Error string `json:"error,omitempty"`
}

const (
	// FrameStreamData is the binary frame of one stream chunk:
	// [0x13][flags: 1 byte][stream id: 36 bytes][seq: 8 bytes big-endian][bytes].
	FrameStreamData byte = 0x13

	// StreamFlagEOF marks the final frame of a stream (may carry 0 payload bytes).
	StreamFlagEOF byte = 0x01

	// StreamHeaderSize is the header length of FrameStreamData.
	StreamHeaderSize = 1 + 1 + FrameTaskIDSize + 8

	// MaxStreamChunk is the most encoded bytes one stream frame carries.
	MaxStreamChunk = 256 << 10
)

// ErrBadStreamFrame is a malformed stream data frame.
var ErrBadStreamFrame = errors.New("malformed stream data frame")

// EncodeStreamData builds a FrameStreamData binary frame.
func EncodeStreamData(streamID string, seq uint64, flags byte, data []byte) ([]byte, error) {
	if len(streamID) != FrameTaskIDSize || len(data) > MaxStreamChunk {
		return nil, ErrBadStreamFrame
	}
	buf := make([]byte, StreamHeaderSize+len(data))
	buf[0] = FrameStreamData
	buf[1] = flags
	copy(buf[2:2+FrameTaskIDSize], streamID)
	binary.BigEndian.PutUint64(buf[2+FrameTaskIDSize:], seq)
	copy(buf[StreamHeaderSize:], data)
	return buf, nil
}

// IsStreamData reports whether raw is a FrameStreamData binary frame.
func IsStreamData(raw []byte) bool { return len(raw) > 0 && raw[0] == FrameStreamData }

// DecodeStreamData parses a FrameStreamData binary frame; data aliases raw.
func DecodeStreamData(raw []byte) (streamID string, seq uint64, flags byte, data []byte, err error) {
	if !IsStreamData(raw) || len(raw) < StreamHeaderSize || len(raw)-StreamHeaderSize > MaxStreamChunk {
		return "", 0, 0, nil, ErrBadStreamFrame
	}
	flags = raw[1]
	streamID = string(raw[2 : 2+FrameTaskIDSize])
	seq = binary.BigEndian.Uint64(raw[2+FrameTaskIDSize:])
	data = raw[StreamHeaderSize:]
	return streamID, seq, flags, data, nil
}
