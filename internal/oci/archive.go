package oci

import (
	"archive/tar"
	"bytes"
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"strings"

	"github.com/BryanSant/syre/internal/blob"
)

// Archive is a tar a container runtime saved, read in place (it is not unpacked):
//
//   - an oci-archive (`podman save --format oci-archive`, `buildah push oci-archive:`):
//     an image layout in a tar;
//   - a docker-archive (`docker save`, `podman save --format docker-archive`): a
//     manifest.json naming each image's config file and layer tars. Docker 25 and later
//     write an image layout beside it, which is read instead. Otherwise each image is
//     given an OCI image manifest made here: its config as an OCI config, each layer as
//     it is in the tar (uncompressed, or gzip when the file is), digests computed when
//     the archive is opened.
//
// The tar must be uncompressed (seekable): decompress a .tar.gz first.
type Archive struct {
	f       *os.File
	entries map[string]tarEntry // cleaned path → its bytes in f
	index   Index
	// blobs are the archive's content by digest; made holds what was made here (a
	// docker-archive's manifests).
	blobs map[blob.Digest]tarEntry
	made  map[blob.Digest][]byte
}

var _ Source = (*Archive)(nil)

type tarEntry struct {
	offset, size int64
}

// OpenArchive opens an oci-archive or docker-archive tar. Close it when done.
func OpenArchive(name string) (*Archive, error) {
	f, err := os.Open(name)
	if err != nil {
		return nil, err
	}
	a := &Archive{f: f, entries: map[string]tarEntry{}, blobs: map[blob.Digest]tarEntry{}, made: map[blob.Digest][]byte{}}
	if err := a.scan(); err != nil {
		_ = f.Close() // the scan's error is the one to report
		return nil, fmt.Errorf("%s: %w", name, err)
	}
	return a, nil
}

// Close closes the archive's file.
func (a *Archive) Close() error { return a.f.Close() }

func cleanName(n string) string { return strings.TrimPrefix(path.Clean("/"+n), "/") }

// scan indexes the tar's files, then reads its layout or its docker manifest.json.
func (a *Archive) scan() error {
	var magic [2]byte
	if _, err := io.ReadFull(a.f, magic[:]); err == nil && magic == [2]byte{0x1f, 0x8b} {
		return errors.New("the archive is gzip-compressed: decompress it first")
	}
	if _, err := a.f.Seek(0, io.SeekStart); err != nil {
		return err
	}
	links := map[string]string{}
	tr := tar.NewReader(a.f)
	for {
		h, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return fmt.Errorf("not a tar: %w", err)
		}
		name := cleanName(h.Name)
		switch h.Typeflag {
		case tar.TypeReg:
			off, err := a.f.Seek(0, io.SeekCurrent)
			if err != nil {
				return err
			}
			a.entries[name] = tarEntry{offset: off, size: h.Size}
		case tar.TypeSymlink:
			links[name] = cleanName(path.Join(path.Dir(name), h.Linkname))
		case tar.TypeLink:
			links[name] = cleanName(h.Linkname)
		}
	}
	for name, target := range links {
		for range 8 { // a chain of links, bounded
			if next, ok := links[target]; ok {
				target = next
			}
		}
		if e, ok := a.entries[target]; ok {
			a.entries[name] = e
		}
	}
	if _, ok := a.entries[layoutFile]; ok {
		return a.readLayout()
	}
	if _, ok := a.entries["manifest.json"]; ok {
		return a.readDocker()
	}
	return errors.New("neither an oci-archive (no oci-layout) nor a docker-archive (no manifest.json)")
}

func (a *Archive) section(e tarEntry) *io.SectionReader {
	return io.NewSectionReader(a.f, e.offset, e.size)
}

func (a *Archive) file(name string, max int64) ([]byte, error) {
	e, ok := a.entries[name]
	if !ok {
		return nil, fmt.Errorf("%w: %s in the archive", ErrNotFound, name)
	}
	return readAllMax(a.section(e), max)
}

func (a *Archive) readLayout() error {
	b, err := a.file(indexFile, MaxManifestSize)
	if err != nil {
		return err
	}
	if err := json.Unmarshal(b, &a.index); err != nil {
		return fmt.Errorf("%s: %w", indexFile, err)
	}
	for name, e := range a.entries {
		if hex, ok := strings.CutPrefix(name, "blobs/sha256/"); ok {
			if d, err := blob.ParseDigest("sha256:" + hex); err == nil {
				a.blobs[d] = e
			}
		}
	}
	return nil
}

// dockerImage is one entry of a docker-archive's manifest.json.
type dockerImage struct {
	Config   string   `json:"Config"`
	RepoTags []string `json:"RepoTags"`
	Layers   []string `json:"Layers"`
}

func (a *Archive) readDocker() error {
	b, err := a.file("manifest.json", MaxManifestSize)
	if err != nil {
		return err
	}
	var images []dockerImage
	if err := json.Unmarshal(b, &images); err != nil {
		return fmt.Errorf("manifest.json: %w", err)
	}
	a.index = Index{SchemaVersion: 2, MediaType: MediaTypeImageIndex}
	for _, img := range images {
		cfg, err := a.blobOf(img.Config)
		if err != nil {
			return err
		}
		cfg.MediaType = MediaTypeImageConfig
		m := Manifest{SchemaVersion: 2, MediaType: MediaTypeImageManifest, Config: cfg, Layers: []Descriptor{}}
		for _, l := range img.Layers {
			d, err := a.blobOf(l)
			if err != nil {
				return err
			}
			m.Layers = append(m.Layers, d)
		}
		body, err := json.Marshal(m)
		if err != nil {
			return err
		}
		desc := Descriptor{MediaType: MediaTypeImageManifest, Digest: blob.DigestOf(body), Size: int64(len(body))}
		a.made[desc.Digest] = body
		for _, tag := range img.RepoTags {
			named := desc
			named.Annotations = map[string]string{AnnotationRefName: tag}
			a.index.Manifests = append(a.index.Manifests, named)
		}
		if len(img.RepoTags) == 0 {
			a.index.Manifests = append(a.index.Manifests, desc)
		}
	}
	return nil
}

// blobOf hashes a file of the archive into a descriptor (a layer: tar, or tar+gzip by
// its first bytes).
func (a *Archive) blobOf(name string) (Descriptor, error) {
	e, ok := a.entries[cleanName(name)]
	if !ok {
		return Descriptor{}, fmt.Errorf("%w: %s in the archive", ErrNotFound, name)
	}
	v := blob.NewHasher()
	if _, err := io.Copy(v, a.section(e)); err != nil {
		return Descriptor{}, err
	}
	d := Descriptor{MediaType: MediaTypeImageLayer, Digest: v.Digest(), Size: e.size}
	var magic [2]byte
	if _, err := a.section(e).ReadAt(magic[:], 0); err == nil && magic == [2]byte{0x1f, 0x8b} {
		d.MediaType = MediaTypeImageLayerGz
	}
	a.blobs[d.Digest] = e
	return d, nil
}

// Index is the archive's index.json (a docker-archive's: one manifest per tag).
func (a *Archive) Index(context.Context) (Index, error) { return a.index, nil }

// Open reads content of the archive by digest.
func (a *Archive) Open(_ context.Context, d Descriptor) (io.ReadCloser, error) {
	if b, ok := a.made[d.Digest]; ok {
		return io.NopCloser(bytes.NewReader(b)), nil
	}
	e, ok := a.blobs[d.Digest]
	if !ok {
		return nil, fmt.Errorf("%w: %s in the archive", ErrNotFound, d.Digest)
	}
	return io.NopCloser(a.section(e)), nil
}
