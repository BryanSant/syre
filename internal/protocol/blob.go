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
// frames' header); Scope the work on this machine the blob belongs to (a pipeline run
// running there, a turn snapshot the hub asked it for): the hub accepts uploads for such
// work only.
type BlobPut struct {
	ID       string           `json:"id"`
	Scope    string           `json:"scope"`
	Digest   string           `json:"digest"`
	Size     int64            `json:"size"`
	Encoding TransferEncoding `json:"encoding,omitempty"` // "" or "none" = raw, "zstd" = zstd-compressed chunks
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

// Blob downloads over the machine link: a deploy's target fetches each service's artifact
// from the hub's blob store on its link, whatever the transport (an attached machine has
// no route to the hub's HTTP port, so the link is the one path every machine has).
//
//  1. blob.get (syred → hub): a download id, the scope it is for (a deploy applying on
//     this machine: the hub serves only the blobs that deploy's release pins) and the
//     digest.
//  2. blob.get.ready (hub → syred): the blob's size, or Error (and nothing follows).
//  3. blob data frames (hub → syred): FrameBlobData, numbered from 1, at most
//     MaxBlobChunk bytes each; syred acks each with blob.get.ack (the hub keeps a few
//     frames in flight).
//  4. blob.get.done (hub → syred): the number of frames and bytes sent, or Error. syred
//     checks the bytes against the digest before it uses them.
//
// blob.get.abort (syred → hub) ends a download early; a link that drops ends its
// downloads. None of these messages is spooled: syred asks again on the next link.
const (
	MsgBlobGet      = "blob.get"
	MsgBlobGetReady = "blob.get.ready"
	MsgBlobGetAck   = "blob.get.ack"
	MsgBlobGetDone  = "blob.get.done"
	MsgBlobGetAbort = "blob.get.abort"
)

// BlobGet starts a download. ID is syred's download id (a 36-character UUID, the data
// frames' header); Scope the work it is for (a deploy's id).
type BlobGet struct {
	ID     string `json:"id"`
	Scope  string `json:"scope"`
	Digest string `json:"digest"`
}

// BlobGetReady answers blob.get: the blob's decoded size and wire encoding, or why the
// hub will not send it.
type BlobGetReady struct {
	ID       string           `json:"id"`
	Size     int64            `json:"size"`
	Encoding TransferEncoding `json:"encoding,omitempty"` // "" or "none" = raw, "zstd" = zstd-compressed frames
	Error    string           `json:"error,omitempty"`
}

// BlobGetAck acknowledges the data frames up to Seq.
type BlobGetAck struct {
	ID  string `json:"id"`
	Seq uint64 `json:"seq"`
}

// BlobGetDone ends a download: Chunks frames of Bytes bytes were sent, or Error.
type BlobGetDone struct {
	ID     string `json:"id"`
	Chunks uint64 `json:"chunks"`
	Bytes  int64  `json:"bytes"`
	Error  string `json:"error,omitempty"`
}

// BlobGetAbort ends a download early.
type BlobGetAbort struct {
	ID    string `json:"id"`
	Error string `json:"error,omitempty"`
}

// FrameBlobData is the binary frame of one download chunk, laid out like an upload
// chunk: [0x12][download id: 36 bytes][seq: 8 bytes big-endian][bytes].
const FrameBlobData byte = 0x12

// EncodeBlobData builds a blob data frame.
func EncodeBlobData(downloadID string, seq uint64, data []byte) ([]byte, error) {
	frame, err := EncodeBlobChunk(downloadID, seq, data)
	if err != nil {
		return nil, err
	}
	frame[0] = FrameBlobData
	return frame, nil
}

// IsBlobData reports whether raw is a blob data frame (by its first byte).
func IsBlobData(raw []byte) bool { return len(raw) > 0 && raw[0] == FrameBlobData }

// DecodeBlobData parses a blob data frame; data aliases raw.
func DecodeBlobData(raw []byte) (downloadID string, seq uint64, data []byte, err error) {
	if !IsBlobData(raw) || len(raw) < TransferChunkHeaderSize || len(raw)-TransferChunkHeaderSize > MaxBlobChunk {
		return "", 0, nil, ErrBadBlobChunk
	}
	return string(raw[1 : 1+FrameTaskIDSize]), binary.BigEndian.Uint64(raw[1+FrameTaskIDSize:]), raw[TransferChunkHeaderSize:], nil
}
