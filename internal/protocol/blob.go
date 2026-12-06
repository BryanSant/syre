package protocol

import (
	"encoding/binary"
	"errors"
)

// Blob uploads over the machine link (docs/design/factory.md, "Blobs and artifacts").
// syred puts a passing pipeline run's artifacts into the hub's blob store on its link,
// whatever the transport (outbound, ssh, local socket): machines the hub attaches to
// over SSH or the local socket have no route to the hub's HTTP port and no machine
// credential, so the link is the one path every machine has.
//
//  1. blob.put (syred → hub): an upload id, the run it is for, the digest and size.
//  2. blob.put.ready (hub → syred): Have when the store already holds the digest (the
//     upload ends there), else ready for chunks, or Error.
//  3. blob chunk frames (syred → hub): FrameBlobChunk, numbered from 1, at most
//     MaxBlobChunk bytes each; the hub writes each to the store as it arrives and answers
//     blob.put.ack with the chunk's number (syred keeps a few chunks in flight).
//  4. blob.put.close (syred → hub): the number of chunks and bytes sent. The hub checks
//     the bytes against the digest and answers blob.put.done: OK once the blob is stored,
//     else Error and nothing is kept.
//
// blob.put.abort (either way) ends an upload early; a link that drops aborts its
// uploads. None of these messages is spooled: syred retries an upload on the next link.
const (
	MsgBlobPut      = "blob.put"
	MsgBlobPutReady = "blob.put.ready"
	MsgBlobPutAck   = "blob.put.ack"
	MsgBlobPutClose = "blob.put.close"
	MsgBlobPutDone  = "blob.put.done"
	MsgBlobPutAbort = "blob.put.abort"
)

// BlobPut starts an upload. ID is syred's upload id (a 36-character UUID, the chunk
// frames' header); RunID the pipeline run running on this machine the blob belongs to
// (the hub accepts uploads for such runs only).
type BlobPut struct {
	ID     string `json:"id"`
	RunID  string `json:"run_id"`
	Digest string `json:"digest"`
	Size   int64  `json:"size"`
}

// BlobPutReady answers blob.put.
type BlobPutReady struct {
	ID string `json:"id"`
	// Have: the store already holds the digest; send nothing.
	Have  bool   `json:"have,omitzero"`
	Error string `json:"error,omitempty"`
}

// BlobPutAck acknowledges the chunks up to Seq.
type BlobPutAck struct {
	ID  string `json:"id"`
	Seq uint64 `json:"seq"`
}

// BlobPutClose ends an upload after Chunks chunks of Bytes bytes in all.
type BlobPutClose struct {
	ID     string `json:"id"`
	Chunks uint64 `json:"chunks"`
	Bytes  int64  `json:"bytes"`
}

// BlobPutDone is the outcome of an upload: OK once the blob is in the store.
type BlobPutDone struct {
	ID    string `json:"id"`
	OK    bool   `json:"ok"`
	Error string `json:"error,omitempty"`
}

// BlobPutAbort ends an upload early.
type BlobPutAbort struct {
	ID    string `json:"id"`
	Error string `json:"error,omitempty"`
}

// FrameBlobChunk is the binary frame of one upload chunk:
// [0x11][upload id: 36 bytes][seq: 8 bytes big-endian][bytes].
// Its first byte never collides with a PTY or transfer frame's.
const FrameBlobChunk byte = 0x11

// MaxBlobChunk is the most bytes one blob chunk frame carries.
const MaxBlobChunk = 256 << 10

// ErrBadBlobChunk is a malformed blob chunk frame.
var ErrBadBlobChunk = errors.New("malformed blob chunk frame")

// EncodeBlobChunk builds a blob chunk frame.
func EncodeBlobChunk(uploadID string, seq uint64, data []byte) ([]byte, error) {
	if len(uploadID) != FrameTaskIDSize || len(data) > MaxBlobChunk {
		return nil, ErrBadBlobChunk
	}
	buf := make([]byte, TransferChunkHeaderSize+len(data))
	buf[0] = FrameBlobChunk
	copy(buf[1:], uploadID)
	binary.BigEndian.PutUint64(buf[1+FrameTaskIDSize:], seq)
	copy(buf[TransferChunkHeaderSize:], data)
	return buf, nil
}

// IsBlobChunk reports whether raw is a blob chunk frame (by its first byte).
func IsBlobChunk(raw []byte) bool { return len(raw) > 0 && raw[0] == FrameBlobChunk }

// DecodeBlobChunk parses a blob chunk frame; data aliases raw.
func DecodeBlobChunk(raw []byte) (uploadID string, seq uint64, data []byte, err error) {
	if len(raw) < TransferChunkHeaderSize || raw[0] != FrameBlobChunk || len(raw)-TransferChunkHeaderSize > MaxBlobChunk {
		return "", 0, nil, ErrBadBlobChunk
	}
	return string(raw[1 : 1+FrameTaskIDSize]), binary.BigEndian.Uint64(raw[1+FrameTaskIDSize:]), raw[TransferChunkHeaderSize:], nil
}
