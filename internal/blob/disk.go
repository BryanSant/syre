package blob

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/BryanSant/syre/internal/atomicfile"
)

// Disk is a Store in a directory (the hub's <home>/blobs):
//
//	<dir>/sha256/<first two hex characters>/<64 hex characters>
//
// A put writes a temporary file next to its final name (".<hex>.tmp-*"), hashes the
// bytes as they are written, fsyncs, checks the digest and renames the file into place,
// so a blob is visible only once it is complete and correct. Concurrent puts of one
// digest each write their own temporary file; the first rename wins and the others find
// the blob there. Temporary files a crash left behind are removed when the store opens.
type Disk struct {
	root    string // <dir>/sha256
	maxSize int64
}

var _ Store = (*Disk)(nil)

// staleTemp is how old a temporary file must be before opening the store removes it.
const staleTemp = time.Hour

// NewDisk opens (creating) a disk store in dir that accepts blobs of at most maxSize
// bytes (0: no limit).
func NewDisk(dir string, maxSize int64) (*Disk, error) {
	if !filepath.IsAbs(dir) {
		return nil, fmt.Errorf("the blob directory %q is not absolute", dir)
	}
	root := filepath.Join(dir, Algorithm)
	if err := os.MkdirAll(root, 0o700); err != nil {
		return nil, err
	}
	d := &Disk{root: root, maxSize: maxSize}
	d.sweepTemp(time.Now().Add(-staleTemp))
	return d, nil
}

// Dir is the store's directory (the one NewDisk was given).
func (d *Disk) Dir() string { return filepath.Dir(d.root) }

// MaxSize is the largest blob the store accepts (0: no limit).
func (d *Disk) MaxSize() int64 { return d.maxSize }

// Location is where the blobs are: the store's directory.
func (d *Disk) Location() string { return d.Dir() }

func (d *Disk) path(dg Digest) string {
	h := dg.Hex()
	return filepath.Join(d.root, h[:2], h)
}

func (d *Disk) Put(ctx context.Context, dg Digest, size int64, r io.Reader) (Info, error) {
	if _, err := ParseDigest(string(dg)); err != nil {
		return Info{}, err
	}
	if d.maxSize > 0 && size > d.maxSize {
		return Info{}, fmt.Errorf("%w: %d bytes, at most %d", ErrTooLarge, size, d.maxSize)
	}
	if info, err := d.Stat(ctx, dg); err == nil {
		return info, nil
	}
	final := d.path(dg)
	if err := os.MkdirAll(filepath.Dir(final), 0o700); err != nil {
		return Info{}, err
	}
	f, err := os.CreateTemp(filepath.Dir(final), "."+dg.Hex()+".tmp-*")
	if err != nil {
		return Info{}, err
	}
	tmp := f.Name()
	// The put's own error is what matters; a temp file left behind is swept (sweepTemp).
	fail := func(err error) (Info, error) {
		_ = f.Close()      // the bytes are thrown away
		_ = os.Remove(tmp) // see above
		return Info{}, err
	}
	src := io.Reader(ctxReader{ctx: ctx, r: r})
	if d.maxSize > 0 {
		src = io.LimitReader(src, d.maxSize+1)
	}
	h := NewHasher()
	n, err := io.Copy(io.MultiWriter(f, h), src)
	if err != nil {
		return fail(err)
	}
	switch {
	case d.maxSize > 0 && n > d.maxSize:
		return fail(fmt.Errorf("%w: more than %d bytes", ErrTooLarge, d.maxSize))
	case size >= 0 && n != size:
		return fail(fmt.Errorf("%w: %d bytes, not the %d announced", ErrDigestMismatch, n, size))
	case h.Digest() != dg:
		return fail(fmt.Errorf("%w: the bytes are %s", ErrDigestMismatch, h.Digest()))
	}
	if err := f.Sync(); err != nil {
		return fail(err)
	}
	if err := f.Close(); err != nil {
		_ = os.Remove(tmp) // a temp file left behind is swept (sweepTemp)
		return Info{}, err
	}
	// Another put of the same digest may have finished first: its blob is the same bytes.
	if info, err := d.Stat(ctx, dg); err == nil {
		_ = os.Remove(tmp) // a temp file left behind is swept (sweepTemp)
		return info, nil
	}
	if err := atomicfile.Replace(tmp, final); err != nil {
		_ = os.Remove(tmp) // a temp file left behind is swept (sweepTemp)
		if info, serr := d.Stat(ctx, dg); serr == nil {
			return info, nil
		}
		return Info{}, err
	}
	return d.Stat(ctx, dg)
}

func (d *Disk) PutFile(ctx context.Context, path string, want Digest) (Info, error) {
	// Opened for writing so its bytes can be synced before the file is moved into place.
	f, err := os.OpenFile(path, os.O_RDWR, 0)
	if err != nil {
		return Info{}, err
	}
	dg, n, err := hashFile(ctx, f, want, d.maxSize)
	if err == nil {
		err = f.Sync()
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return Info{}, err
	}
	if info, err := d.Stat(ctx, dg); err == nil {
		return info, os.Remove(path)
	}
	final := d.path(dg)
	if err := os.MkdirAll(filepath.Dir(final), 0o700); err != nil {
		return Info{}, err
	}
	if err := atomicfile.Replace(path, final); err == nil {
		return d.Stat(ctx, dg)
	}
	// Not movable (another filesystem): copy the bytes in.
	rf, err := os.Open(path)
	if err != nil {
		return Info{}, err
	}
	info, err := d.Put(ctx, dg, n, rf)
	_ = rf.Close() // read-only
	if err != nil {
		return Info{}, err
	}
	return info, os.Remove(path)
}

func (d *Disk) Get(_ context.Context, dg Digest) (io.ReadSeekCloser, Info, error) {
	if _, err := ParseDigest(string(dg)); err != nil {
		return nil, Info{}, err
	}
	f, err := os.Open(d.path(dg))
	if err != nil {
		return nil, Info{}, notFound(err)
	}
	fi, err := f.Stat()
	if err != nil {
		_ = f.Close() // opened for reading only: closing it cannot lose data
		return nil, Info{}, err
	}
	return f, Info{Digest: dg, Size: fi.Size(), ModTime: fi.ModTime().UTC()}, nil
}

func (d *Disk) Stat(_ context.Context, dg Digest) (Info, error) {
	if _, err := ParseDigest(string(dg)); err != nil {
		return Info{}, err
	}
	fi, err := os.Stat(d.path(dg))
	if err != nil {
		return Info{}, notFound(err)
	}
	return Info{Digest: dg, Size: fi.Size(), ModTime: fi.ModTime().UTC()}, nil
}

func (d *Disk) Delete(_ context.Context, dg Digest) error {
	if _, err := ParseDigest(string(dg)); err != nil {
		return err
	}
	return notFound(os.Remove(d.path(dg)))
}

func (d *Disk) Walk(ctx context.Context, fn func(Info) error) error {
	shards, err := os.ReadDir(d.root)
	if err != nil {
		return err
	}
	for _, shard := range shards {
		if !shard.IsDir() || len(shard.Name()) != 2 {
			continue
		}
		entries, err := os.ReadDir(filepath.Join(d.root, shard.Name()))
		if err != nil {
			if errors.Is(err, fs.ErrNotExist) {
				continue
			}
			return err
		}
		for _, e := range entries {
			if err := ctx.Err(); err != nil {
				return err
			}
			dg, err := ParseDigest(prefix + e.Name())
			if err != nil || !e.Type().IsRegular() || !strings.HasPrefix(e.Name(), shard.Name()) {
				continue // a temporary file, or something that is not a blob
			}
			fi, err := e.Info()
			if err != nil {
				continue // deleted since the listing
			}
			if err := fn(Info{Digest: dg, Size: fi.Size(), ModTime: fi.ModTime().UTC()}); err != nil {
				return err
			}
		}
	}
	return nil
}

// sweepTemp removes temporary files last written before cutoff (a crash mid-put).
func (d *Disk) sweepTemp(cutoff time.Time) {
	// The walk itself never fails (the callback returns nil): an unreadable root is
	// swept on the next pass.
	_ = filepath.WalkDir(d.root, func(p string, e fs.DirEntry, err error) error {
		// An unreadable entry is left alone.
		if err == nil && !e.IsDir() && strings.HasPrefix(e.Name(), ".") && strings.Contains(e.Name(), ".tmp-") {
			if fi, err := e.Info(); err == nil && fi.ModTime().Before(cutoff) {
				_ = os.Remove(p) // one that stays is tried again on the next sweep
			}
		}
		return nil
	})
}

func notFound(err error) error {
	if errors.Is(err, fs.ErrNotExist) {
		return ErrNotFound
	}
	return err
}
