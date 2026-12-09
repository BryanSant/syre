package oci

import (
	"archive/tar"
	"bytes"
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/BryanSant/syre/internal/atomicfile"
	"github.com/BryanSant/syre/internal/blob"
)

// Source is content a push reads: an image layout or an archive a runtime saved.
type Source interface {
	// Index lists the manifests the source holds (its index.json), each named by its
	// AnnotationRefName when it has one.
	Index(ctx context.Context) (Index, error)
	// Open reads content by digest: a manifest, a config or a layer (ErrNotFound when
	// the source lacks it). The caller closes it.
	Open(ctx context.Context, d Descriptor) (io.ReadCloser, error)
}

// Target is where a pull writes.
type Target interface {
	// Exists reports whether the target holds d already (a pull skips it).
	Exists(ctx context.Context, d Descriptor) (bool, error)
	// Write stores r's bytes as d, checking them against d first (ErrDigestMismatch
	// leaves nothing).
	Write(ctx context.Context, d Descriptor, r io.Reader) error
}

// Layout is an OCI image layout directory (the image-spec's "image-layout"): an
// oci-layout marker, index.json, and every blob at blobs/sha256/<hex>. A pull writes
// into one (a layout kept between pulls skips what it holds); a push reads from one.
type Layout struct {
	dir string
	mu  sync.Mutex // index.json
}

var (
	_ Source = (*Layout)(nil)
	_ Target = (*Layout)(nil)
)

const (
	layoutFile    = "oci-layout"
	layoutVersion = `{"imageLayoutVersion":"1.0.0"}`
	indexFile     = "index.json"
)

// OpenLayout opens an image layout directory.
func OpenLayout(dir string) (*Layout, error) {
	if _, err := os.Stat(filepath.Join(dir, layoutFile)); err != nil {
		return nil, fmt.Errorf("%s is not an OCI image layout: %w", dir, err)
	}
	return &Layout{dir: dir}, nil
}

// CreateLayout opens the image layout in dir, making an empty one first when dir has
// none.
func CreateLayout(dir string) (*Layout, error) {
	if l, err := OpenLayout(dir); err == nil {
		return l, nil
	}
	if err := os.MkdirAll(filepath.Join(dir, "blobs", "sha256"), 0o755); err != nil {
		return nil, err
	}
	if err := os.WriteFile(filepath.Join(dir, indexFile), []byte(`{"schemaVersion":2,"mediaType":"`+MediaTypeImageIndex+`","manifests":[]}`), 0o644); err != nil {
		return nil, err
	}
	if err := os.WriteFile(filepath.Join(dir, layoutFile), []byte(layoutVersion), 0o644); err != nil {
		return nil, err
	}
	return &Layout{dir: dir}, nil
}

// Dir is the layout's directory.
func (l *Layout) Dir() string { return l.dir }

func (l *Layout) blobPath(d blob.Digest) string {
	return filepath.Join(l.dir, "blobs", "sha256", d.Hex())
}

// BlobPath is the file that holds blob d in the layout (it may not exist).
func (l *Layout) BlobPath(d blob.Digest) string { return l.blobPath(d) }

// Index reads index.json.
func (l *Layout) Index(context.Context) (Index, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.readIndex()
}

func (l *Layout) readIndex() (Index, error) {
	b, err := os.ReadFile(filepath.Join(l.dir, indexFile))
	if err != nil {
		return Index{}, err
	}
	var x Index
	if err := json.Unmarshal(b, &x); err != nil {
		return Index{}, fmt.Errorf("%s: %w", indexFile, err)
	}
	return x, nil
}

// Open reads a blob of the layout.
func (l *Layout) Open(_ context.Context, d Descriptor) (io.ReadCloser, error) {
	if _, err := blob.ParseDigest(string(d.Digest)); err != nil {
		return nil, err
	}
	f, err := os.Open(l.blobPath(d.Digest))
	if errors.Is(err, fs.ErrNotExist) {
		return nil, fmt.Errorf("%w: %s in %s", ErrNotFound, d.Digest, l.dir)
	}
	return f, err
}

// Exists reports whether the layout holds d with its size.
func (l *Layout) Exists(_ context.Context, d Descriptor) (bool, error) {
	if _, err := blob.ParseDigest(string(d.Digest)); err != nil {
		return false, err
	}
	fi, err := os.Stat(l.blobPath(d.Digest))
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return false, nil
	case err != nil:
		return false, err
	}
	return fi.Size() == d.Size, nil
}

// Write stores a blob, checked against d before it becomes visible.
func (l *Layout) Write(ctx context.Context, d Descriptor, r io.Reader) error {
	if _, err := blob.ParseDigest(string(d.Digest)); err != nil {
		return err
	}
	final := l.blobPath(d.Digest)
	if err := os.MkdirAll(filepath.Dir(final), 0o755); err != nil {
		return err
	}
	f, err := os.CreateTemp(filepath.Dir(final), "."+d.Digest.Hex()+".tmp-*")
	if err != nil {
		return err
	}
	tmp := f.Name()
	v := blob.NewHasher()
	_, err = io.Copy(io.MultiWriter(f, v), ctxReader{ctx: ctx, r: r})
	if err == nil {
		err = v.Check(d.Digest, d.Size)
	}
	if err == nil {
		err = f.Sync()
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err == nil {
		err = atomicfile.Replace(tmp, final)
	}
	if err != nil {
		_ = os.Remove(tmp) // best effort: the temporary file is never read
		return err
	}
	return nil
}

// Tag names d in index.json as name (AnnotationRefName), replacing what had that name.
func (l *Layout) Tag(_ context.Context, d Descriptor, name string) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	x, err := l.readIndex()
	if err != nil {
		return err
	}
	x.Manifests = slices.DeleteFunc(x.Manifests, func(m Descriptor) bool { return m.Annotations[AnnotationRefName] == name })
	d.Annotations = map[string]string{AnnotationRefName: name}
	x.Manifests = append(x.Manifests, d)
	if x.MediaType == "" {
		x.MediaType = MediaTypeImageIndex
	}
	b, err := json.Marshal(x)
	if err != nil {
		return err
	}
	return atomicfile.Write(filepath.Join(l.dir, indexFile), b, 0o644)
}

// Resolve finds the manifest index.json names name (ErrNotFound when none does).
func Resolve(ctx context.Context, src Source, name string) (Descriptor, error) {
	x, err := src.Index(ctx)
	if err != nil {
		return Descriptor{}, err
	}
	for _, m := range x.Manifests {
		if m.Annotations[AnnotationRefName] == name {
			return m, nil
		}
	}
	return Descriptor{}, fmt.Errorf("%w: no manifest named %q", ErrNotFound, name)
}

// Root is the one manifest a source holds, or the one named name when it holds several
// ("" with one manifest takes it).
func Root(ctx context.Context, src Source, name string) (Descriptor, error) {
	if name != "" {
		return Resolve(ctx, src, name)
	}
	x, err := src.Index(ctx)
	if err != nil {
		return Descriptor{}, err
	}
	switch len(x.Manifests) {
	case 0:
		return Descriptor{}, fmt.Errorf("%w: the source holds no manifest", ErrNotFound)
	case 1:
		return x.Manifests[0], nil
	}
	var names []string
	for _, m := range x.Manifests {
		names = append(names, m.Annotations[AnnotationRefName])
	}
	return Descriptor{}, fmt.Errorf("%w: the source holds %d manifests (%v); name one", ErrInvalidReference, len(x.Manifests), names)
}

// Walk calls fn for root and everything it reaches (an index's manifests, a manifest's
// config and layers), children before their parent, each digest once. Non-distributable
// layers are skipped.
func Walk(ctx context.Context, src Source, root Descriptor, fn func(d Descriptor, kind WalkKind) error) error {
	seen := map[blob.Digest]bool{}
	var visit func(d Descriptor) error
	visit = func(d Descriptor) error {
		if seen[d.Digest] {
			return nil
		}
		seen[d.Digest] = true
		if _, ok := KindOf(d.MediaType); !ok {
			if !d.Distributable() {
				return nil
			}
			return fn(d, WalkBlob)
		}
		body, err := readContent(ctx, src, d, MaxManifestSize)
		if err != nil {
			return err
		}
		p, err := ParseManifest(d.MediaType, body)
		if err != nil {
			return err
		}
		for _, c := range p.Manifests {
			if err := visit(c); err != nil {
				return err
			}
		}
		for _, b := range p.Blobs {
			if seen[b.Digest] {
				continue
			}
			seen[b.Digest] = true
			if err := fn(b, WalkBlob); err != nil {
				return err
			}
		}
		return fn(d, WalkManifest)
	}
	return visit(root)
}

// WalkKind says what Walk found.
type WalkKind int

const (
	// WalkBlob: a config or a layer.
	WalkBlob WalkKind = iota
	// WalkManifest: a manifest or an index.
	WalkManifest
)

// readContent reads d from src (at most max bytes) and checks it against d.
func readContent(ctx context.Context, src Source, d Descriptor, max int64) ([]byte, error) {
	rc, err := src.Open(ctx, d)
	if err != nil {
		return nil, err
	}
	defer rc.Close()
	b, err := readAllMax(rc, max)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", d.Digest, err)
	}
	if got := blob.DigestOf(b); got != d.Digest || (d.Size > 0 && int64(len(b)) != d.Size) {
		return nil, fmt.Errorf("%w: %s read as %s (%d bytes)", blob.ErrDigestMismatch, d.Digest, got, len(b))
	}
	return b, nil
}

// WriteArchive writes an oci-archive (a tar of an image layout, what `podman save
// --format oci-archive` writes and `podman load` reads) of root and everything it
// reaches, from src, with root named name in its index.json.
func WriteArchive(ctx context.Context, w io.Writer, src Source, root Descriptor, name string) error {
	tw := tar.NewWriter(w)
	now := time.Unix(0, 0)
	put := func(path string, size int64, r io.Reader) error {
		if err := tw.WriteHeader(&tar.Header{Name: path, Mode: 0o644, Size: size, ModTime: now, Typeflag: tar.TypeReg, Format: tar.FormatPAX}); err != nil {
			return err
		}
		_, err := io.Copy(tw, r)
		return err
	}
	for _, dir := range []string{"blobs/", "blobs/sha256/"} {
		if err := tw.WriteHeader(&tar.Header{Name: dir, Mode: 0o755, ModTime: now, Typeflag: tar.TypeDir, Format: tar.FormatPAX}); err != nil {
			return err
		}
	}
	if err := put(layoutFile, int64(len(layoutVersion)), strings.NewReader(layoutVersion)); err != nil {
		return err
	}
	root.Annotations = map[string]string{AnnotationRefName: name}
	index, err := json.Marshal(Index{SchemaVersion: 2, MediaType: MediaTypeImageIndex, Manifests: []Descriptor{root}})
	if err != nil {
		return err
	}
	if err := put(indexFile, int64(len(index)), bytes.NewReader(index)); err != nil {
		return err
	}
	if err := Walk(ctx, src, root, func(d Descriptor, _ WalkKind) error {
		rc, err := src.Open(ctx, d)
		if err != nil {
			return err
		}
		defer rc.Close()
		v := blob.NewHasher()
		if err := put("blobs/sha256/"+d.Digest.Hex(), d.Size, io.TeeReader(io.LimitReader(rc, d.Size), v)); err != nil {
			return err
		}
		return v.Check(d.Digest, d.Size)
	}); err != nil {
		return err
	}
	return tw.Close()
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
