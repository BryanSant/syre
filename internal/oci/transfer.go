package oci

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"sync"

	"github.com/BryanSant/syre/internal/blob"
)

// PushOptions tune a push.
type PushOptions struct {
	// MountFrom is a repository of the destination registry that may hold the blobs
	// already: they are mounted from it instead of uploaded ("": none).
	MountFrom string
}

// Push uploads root (a manifest or an index) and everything it reaches from src to dst:
// blobs first (skipping those dst holds, mounting from opts.MountFrom, a few at once),
// then manifests, children before their index, the root last under dst's tag (by
// digest when dst has no tag). It returns root's descriptor.
func (c *Client) Push(ctx context.Context, src Source, root Descriptor, dst Reference, opts PushOptions) (Descriptor, error) {
	if dst.Digest != "" && dst.Digest != root.Digest {
		return Descriptor{}, fmt.Errorf("%w: pushing %s as %s", blob.ErrDigestMismatch, root.Digest, dst.Digest)
	}
	var blobs, manifests []Descriptor
	if err := Walk(ctx, src, root, func(d Descriptor, kind WalkKind) error {
		switch kind {
		case WalkBlob:
			blobs = append(blobs, d)
		case WalkManifest:
			manifests = append(manifests, d)
		}
		return nil
	}); err != nil {
		return Descriptor{}, err
	}
	repo := dst
	repo.Tag, repo.Digest = "", ""
	if err := c.each(ctx, blobs, func(ctx context.Context, d Descriptor) error {
		return c.PushBlob(ctx, repo, d, func(ctx context.Context) (io.ReadCloser, error) { return src.Open(ctx, d) }, opts.MountFrom)
	}); err != nil {
		return Descriptor{}, err
	}
	for _, m := range manifests {
		body, err := readContent(ctx, src, m, MaxManifestSize)
		if err != nil {
			return Descriptor{}, err
		}
		ref := repo.WithDigest(m.Digest)
		if m.Digest == root.Digest && dst.Tag != "" {
			ref = repo
			ref.Tag = dst.Tag
		}
		if _, err := c.PutManifest(ctx, ref, m.MediaType, body); err != nil {
			return Descriptor{}, fmt.Errorf("manifest %s: %w", m.Digest, err)
		}
	}
	out := root
	out.Annotations = nil
	return out, nil
}

// PullOptions tune a pull.
type PullOptions struct {
	// Platform picks one image of an index (and pulls only it); nil pulls the whole
	// index.
	Platform *Platform
}

// Pull fetches the manifest src names and everything it reaches into dst, checking
// every manifest and blob against its digest and skipping what dst holds. With
// opts.Platform and an index, only the matching image is pulled and its descriptor
// returned; otherwise the root's. Name it in a layout with Layout.Tag, or write an
// archive a runtime loads with WriteArchive.
func (c *Client) Pull(ctx context.Context, src Reference, dst Target, opts PullOptions) (Descriptor, error) {
	root, body, err := c.GetManifest(ctx, src)
	if err != nil {
		return Descriptor{}, err
	}
	if opts.Platform != nil {
		if kind, _ := KindOf(root.MediaType); kind == KindIndex {
			p, err := ParseManifest(root.MediaType, body)
			if err != nil {
				return Descriptor{}, err
			}
			child, ok := matchPlatform(p.Manifests, *opts.Platform)
			if !ok {
				return Descriptor{}, fmt.Errorf("%w: %s has no image for %s", ErrNotFound, src, opts.Platform)
			}
			child.Annotations = nil
			return c.pull(ctx, src, child, dst)
		}
	}
	return c.pullFrom(ctx, src, root, body, dst)
}

// matchPlatform finds the image of an index for p (a variant only when p names one).
func matchPlatform(ms []Descriptor, p Platform) (Descriptor, bool) {
	for _, m := range ms {
		if m.Platform != nil && m.Platform.OS == p.OS && m.Platform.Architecture == p.Architecture && (p.Variant == "" || m.Platform.Variant == p.Variant) {
			return m, true
		}
	}
	return Descriptor{}, false
}

// pull fetches the manifest d of src's repository and what it reaches.
func (c *Client) pull(ctx context.Context, src Reference, d Descriptor, dst Target) (Descriptor, error) {
	ref := src
	ref.Tag = ""
	got, body, err := c.GetManifest(ctx, ref.WithDigest(d.Digest))
	if err != nil {
		return Descriptor{}, err
	}
	got.MediaType = d.MediaType
	return c.pullFrom(ctx, src, got, body, dst)
}

// pullFrom fetches what the manifest d (its body in hand) reaches, then d itself.
func (c *Client) pullFrom(ctx context.Context, src Reference, d Descriptor, body []byte, dst Target) (Descriptor, error) {
	repo := src
	repo.Tag, repo.Digest = "", ""
	p, err := ParseManifest(d.MediaType, body)
	if err != nil {
		return Descriptor{}, err
	}
	for _, m := range p.Manifests {
		if _, err := c.pull(ctx, repo, m, dst); err != nil {
			return Descriptor{}, err
		}
	}
	if err := c.each(ctx, p.Blobs, func(ctx context.Context, b Descriptor) error {
		if ok, err := dst.Exists(ctx, b); err != nil || ok {
			return err
		}
		pr, pw := io.Pipe()
		done := make(chan error, 1)
		go func() {
			err := dst.Write(ctx, b, pr)
			// A Write that stops early (a mismatch, a cancelled ctx) leaves the fetch
			// blocked in a pipe write, which no ctx unblocks: closing the read side does.
			pr.CloseWithError(cmp.Or(err, io.ErrClosedPipe))
			done <- err
		}()
		err := c.FetchBlob(ctx, repo, b, nonSeeking{pw})
		pw.CloseWithError(err) // nil: the writer sees the end
		werr := <-done
		return errors.Join(err, werr)
	}); err != nil {
		return Descriptor{}, err
	}
	if ok, err := dst.Exists(ctx, d); err != nil {
		return Descriptor{}, err
	} else if !ok {
		if err := dst.Write(ctx, d, bytes.NewReader(body)); err != nil {
			return Descriptor{}, err
		}
	}
	return d, nil
}

// Copy copies the manifest src names, and everything it reaches, to dst in the same
// registry, mounting every blob from src's repository (uploading through the client
// only what the registry will not mount). It returns the manifest's descriptor.
func (c *Client) Copy(ctx context.Context, src, dst Reference) (Descriptor, error) {
	if src.Registry != dst.Registry {
		return Descriptor{}, fmt.Errorf("copy %s to %s: not the same registry (pull, then push)", src, dst)
	}
	root, err := c.Resolve(ctx, src)
	if err != nil {
		return Descriptor{}, err
	}
	return c.Push(ctx, registrySource{c: c, repo: src}, root, dst, PushOptions{MountFrom: src.Repository})
}

// registrySource reads content from a repository of a registry, for Copy.
type registrySource struct {
	c    *Client
	repo Reference
}

func (r registrySource) Index(context.Context) (Index, error) { return Index{}, nil }

func (r registrySource) Open(ctx context.Context, d Descriptor) (io.ReadCloser, error) {
	repo := r.repo
	repo.Tag, repo.Digest = "", ""
	if _, ok := KindOf(d.MediaType); ok {
		_, body, err := r.c.GetManifest(ctx, repo.WithDigest(d.Digest))
		if err != nil {
			return nil, err
		}
		return io.NopCloser(bytes.NewReader(body)), nil
	}
	pr, pw := io.Pipe()
	go func() { pw.CloseWithError(r.c.FetchBlob(ctx, repo, d, nonSeeking{pw})) }()
	return pr, nil
}

// Transfer copies root (a manifest or an index) and everything it reaches from src into
// dst, with no registry between them: an archive a runtime saved into a layout, content
// fetched over another channel into a layout a runtime loads. Content dst holds is not
// read from src again (a manifest it holds is read from dst); everything written is
// checked against its digest first. Children are written before their parent.
func Transfer(ctx context.Context, src Source, root Descriptor, dst Target) error {
	// dst read back: a Target that is also a Source (a Layout) gives what it holds.
	held, _ := dst.(Source)
	seen := map[blob.Digest]bool{}
	var visit func(d Descriptor) error
	visit = func(d Descriptor) error {
		if seen[d.Digest] {
			return nil
		}
		seen[d.Digest] = true
		have, err := dst.Exists(ctx, d)
		if err != nil {
			return err
		}
		if _, ok := KindOf(d.MediaType); !ok {
			if have || !d.Distributable() {
				return nil
			}
			return copyContent(ctx, src, d, dst)
		}
		from := src
		if have && held != nil {
			from = held
		}
		body, err := readContent(ctx, from, d, MaxManifestSize)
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
			if err := visit(b); err != nil {
				return err
			}
		}
		if have {
			return nil
		}
		return dst.Write(ctx, d, bytes.NewReader(body))
	}
	return visit(root)
}

// copyContent writes d from src into dst.
func copyContent(ctx context.Context, src Source, d Descriptor, dst Target) error {
	rc, err := src.Open(ctx, d)
	if err != nil {
		return err
	}
	defer rc.Close()
	return dst.Write(ctx, d, io.LimitReader(rc, d.Size+1))
}

// ImagePlatform is the platform of an image manifest's config (its os and architecture,
// as the runtime that built it wrote them).
func ImagePlatform(ctx context.Context, src Source, manifest Descriptor) (Platform, error) {
	body, err := readContent(ctx, src, manifest, MaxManifestSize)
	if err != nil {
		return Platform{}, err
	}
	var m Manifest
	if err := json.Unmarshal(body, &m); err != nil {
		return Platform{}, fmt.Errorf("%w: %w", ErrInvalidManifest, err)
	}
	cfg, err := readContent(ctx, src, m.Config, MaxManifestSize)
	if err != nil {
		return Platform{}, err
	}
	var p Platform
	if err := json.Unmarshal(cfg, &p); err != nil {
		return Platform{}, fmt.Errorf("the image's config: %w", err)
	}
	return p, nil
}

// each runs fn for every descriptor, Parallel at a time, stopping at the first error.
func (c *Client) each(ctx context.Context, ds []Descriptor, fn func(context.Context, Descriptor) error) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	sem := make(chan struct{}, c.parallel())
	var wg sync.WaitGroup
	var mu sync.Mutex
	var first error
	for _, d := range ds {
		select {
		case sem <- struct{}{}:
		case <-ctx.Done():
		}
		if ctx.Err() != nil {
			break
		}
		wg.Go(func() {
			defer func() { <-sem }()
			if err := fn(ctx, d); err != nil {
				mu.Lock()
				if first == nil {
					first = fmt.Errorf("%s: %w", d.Digest, err)
				}
				mu.Unlock()
				cancel()
			}
		})
	}
	wg.Wait()
	if first != nil {
		return first
	}
	return context.Cause(ctx)
}

// nonSeeking hides a writer's Seek (a pipe never resumes from its start).
type nonSeeking struct{ io.Writer }
