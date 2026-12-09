// Package blob is the hub's content-addressed blob store (docs/design/factory.md, "Blobs
// and artifacts"): bytes named by their SHA-256 digest, "sha256:<64 lower-case hex>".
// Pipeline runs put their artifacts here; the OCI registry (F6) serves its blobs and
// manifests from the same store. The store knows nothing about what a blob is for: the
// domains' tables (artifacts, releases, mirrors, registry manifests) name blobs by
// digest, and the collector (Service.Collect, a mark and sweep over every domain's
// Referrer) deletes the blobs nothing names.
//
// Store is an interface because a second backend is planned (S3-compatible, F8); Disk
// is the one built now.
package blob

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"hash"
	"io"
	"strings"
	"time"
)

// Algorithm is the one digest algorithm the store accepts.
const Algorithm = "sha256"

const prefix = Algorithm + ":"

var (
	// ErrNotFound: no blob has that digest.
	ErrNotFound = errors.New("blob not found")
	// ErrInvalidDigest: the digest is not "sha256:" and 64 lower-case hex characters.
	ErrInvalidDigest = errors.New("a blob digest is sha256: and 64 lower-case hex characters")
	// ErrDigestMismatch: the bytes put do not hash to the digest they were put under (or
	// are not the size the caller said). Nothing is stored.
	ErrDigestMismatch = errors.New("the bytes do not match the digest")
	// ErrTooLarge: the blob is larger than the store accepts. Nothing is stored.
	ErrTooLarge = errors.New("the blob is larger than the store accepts")
)

// Digest names a blob: "sha256:<64 lower-case hex>".
type Digest string

// ParseDigest checks s is a valid digest.
func ParseDigest(s string) (Digest, error) {
	h, ok := strings.CutPrefix(s, prefix)
	if !ok || len(h) != sha256.Size*2 {
		return "", fmt.Errorf("%w: %q", ErrInvalidDigest, s)
	}
	for i := 0; i < len(h); i++ {
		if c := h[i]; !(c >= '0' && c <= '9' || c >= 'a' && c <= 'f') {
			return "", fmt.Errorf("%w: %q", ErrInvalidDigest, s)
		}
	}
	return Digest(s), nil
}

// Hex is the digest's hex part.
func (d Digest) Hex() string { return strings.TrimPrefix(string(d), prefix) }

func (d Digest) String() string { return string(d) }

// Hasher computes a digest as bytes are written to it.
type Hasher struct {
	h hash.Hash
	n int64
}

// NewHasher returns an empty Hasher.
func NewHasher() *Hasher { return &Hasher{h: sha256.New()} }

func (x *Hasher) Write(p []byte) (int, error) {
	n, err := x.h.Write(p)
	x.n += int64(n)
	return n, err
}

// Digest is the digest of everything written so far.
func (x *Hasher) Digest() Digest { return Digest(prefix + hex.EncodeToString(x.h.Sum(nil))) }

// Size is how many bytes were written.
func (x *Hasher) Size() int64 { return x.n }

// Check reports ErrDigestMismatch unless what was written is d's content (size < 0: any
// size).
func (x *Hasher) Check(d Digest, size int64) error {
	if size >= 0 && x.n != size {
		return fmt.Errorf("%w: %s is %d bytes, not %d", ErrDigestMismatch, d, x.n, size)
	}
	if got := x.Digest(); got != d {
		return fmt.Errorf("%w: expected %s, got %s", ErrDigestMismatch, d, got)
	}
	return nil
}

// DigestOf is the digest of b.
func DigestOf(b []byte) Digest {
	sum := sha256.Sum256(b)
	return Digest(prefix + hex.EncodeToString(sum[:]))
}

// DigestReader reads r to its end and returns its digest and size.
func DigestReader(r io.Reader) (Digest, int64, error) {
	h := NewHasher()
	n, err := io.Copy(h, r)
	return h.Digest(), n, err
}

// hashFile reads the file f to its end and returns its digest and size, failing with
// ErrDigestMismatch when want is set and is not its digest, and ErrTooLarge when it is
// larger than maxSize (0: no limit).
func hashFile(ctx context.Context, f io.Reader, want Digest, maxSize int64) (Digest, int64, error) {
	if want != "" {
		if _, err := ParseDigest(string(want)); err != nil {
			return "", 0, err
		}
	}
	h := NewHasher()
	n, err := io.Copy(h, ctxReader{ctx: ctx, r: f})
	switch {
	case err != nil:
		return "", 0, err
	case maxSize > 0 && n > maxSize:
		return "", 0, fmt.Errorf("%w: %d bytes, at most %d", ErrTooLarge, n, maxSize)
	case want != "" && h.Digest() != want:
		return "", 0, fmt.Errorf("%w: the bytes are %s, not %s", ErrDigestMismatch, h.Digest(), want)
	}
	return h.Digest(), n, nil
}

// Info describes a stored blob.
type Info struct {
	Digest Digest `json:"digest"`
	Size   int64  `json:"size"`
	// ModTime is when the blob was stored.
	ModTime time.Time `json:"mod_time"`
}

// Store holds blobs by digest. Every method is safe for concurrent use, including puts
// of the same digest.
type Store interface {
	// Put stores r's bytes as d. size is their length when known (-1 when not). The bytes
	// are checked against d (and size) before the blob becomes visible; a mismatch is
	// ErrDigestMismatch, more bytes than the store accepts ErrTooLarge, and either leaves
	// nothing behind. A blob already stored is not written again: r is not read and the
	// stored blob's Info is returned.
	Put(ctx context.Context, d Digest, size int64, r io.Reader) (Info, error)
	// PutFile stores the file at path as a blob, finding its digest as it reads it, and
	// removes the file. want, when set, is the digest the bytes must have: a mismatch is
	// ErrDigestMismatch and, like ErrTooLarge, stores nothing and leaves the file. A disk
	// store moves the file into place (one read, no copy) when it is on the same
	// filesystem; an object store, which names a blob by its digest, reads it twice when
	// want is unset.
	PutFile(ctx context.Context, path string, want Digest) (Info, error)
	// Get opens a blob for reading (ErrNotFound when there is none). The caller closes it.
	Get(ctx context.Context, d Digest) (io.ReadSeekCloser, Info, error)
	// Stat describes a blob (ErrNotFound when there is none).
	Stat(ctx context.Context, d Digest) (Info, error)
	// Delete removes a blob (ErrNotFound when there is none). A reader that has it open
	// may finish reading it.
	Delete(ctx context.Context, d Digest) error
	// Walk calls fn for every stored blob, in no particular order, until fn returns an
	// error (which Walk returns). Blobs put or deleted during the walk may or may not be
	// seen.
	Walk(ctx context.Context, fn func(Info) error) error
}

// ctxReader stops a copy when ctx ends.
type ctxReader struct {
	ctx context.Context
	r   io.Reader
}

func (c ctxReader) Read(p []byte) (int, error) {
	if err := c.ctx.Err(); err != nil {
		return 0, err
	}
	return c.r.Read(p)
}
