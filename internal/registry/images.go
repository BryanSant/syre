package registry

import (
	"context"
	"errors"
	"fmt"
	"io"

	"github.com/BryanSant/syre/internal/blob"
	"github.com/BryanSant/syre/internal/oci"
)

// Images a pipeline run built (docs/design/factory.md, "Images"). syred uploads every
// blob of an image (its manifest, config and layers) to the hub's blob store over its
// link, as it uploads artifacts: machines the hub attaches to may have no route to its
// HTTP port, so no machine needs /v2/ or a registry credential to push. The pipeline
// domain then asks the registry to record the image here, exactly as a push over /v2/
// would have left it: the repository <project key>/<name>, holding every blob, every
// manifest checked as PUT checks it, the root tagged.

// PushedImage is an image PushImage recorded.
type PushedImage struct {
	// Reference is where it is: "<project key>/<path>:<tag>" (the hub's address before it
	// makes a pullable reference).
	Reference string
	// Size is the bytes of its root manifest and everything it reaches.
	Size int64
	// Blobs are every digest it reaches besides its root (configs, layers, an index's
	// manifests).
	Blobs []blob.Digest
}

// PushImage records the image whose root manifest is root, all of whose content is in
// the blob store already, as repository path of project projectID, tagged tag (the
// repository is made when it is new). A blob missing from the store is BLOB_UNKNOWN; a
// manifest is checked as PutManifest checks one.
func (s *Service) PushImage(ctx context.Context, projectID, path, tag string, root oci.Descriptor) (PushedImage, error) {
	all, err := s.projects.Projects(ctx)
	if err != nil {
		return PushedImage{}, err
	}
	key := ""
	for _, p := range all {
		if p.ID == projectID {
			key = ProjectKey(p, all)
		}
	}
	if key == "" {
		return PushedImage{}, notFound(CodeNameUnknown, "no project %s", projectID)
	}
	name := Name(key, path)
	if _, _, err := splitName(name); err != nil {
		return PushedImage{}, err
	}
	if err := oci.ValidTag(tag); err != nil {
		return PushedImage{}, errorf(CodeManifestInvalid, "%v", err)
	}
	r, err := s.store.EnsureRepo(ctx, projectID, path, s.now().UTC())
	if err != nil {
		return PushedImage{}, err
	}
	out := PushedImage{Reference: name + ":" + tag}
	src := storeSource{blobs: s.blobs, keeper: s.keeper}
	err = oci.Walk(ctx, src, root, func(d oci.Descriptor, kind oci.WalkKind) error {
		out.Size += d.Size
		bd := blob.Digest(d.Digest)
		switch kind {
		case oci.WalkBlob:
			s.keeper.Keep(bd)
			info, err := s.blobs.Stat(ctx, bd)
			if err != nil {
				return notFound(CodeBlobUnknown, "blob %s is not in the store: upload it first", bd)
			}
			if err := s.store.LinkBlob(ctx, r.ID, bd, info.Size, s.now().UTC()); err != nil {
				return err
			}
			out.Blobs = append(out.Blobs, bd)
		case oci.WalkManifest:
			body, err := s.readBlob(ctx, bd)
			if err != nil {
				return err
			}
			p, err := oci.ParseManifest(d.MediaType, body)
			if err != nil {
				return errorf(CodeManifestInvalid, "%v", err)
			}
			t := ""
			if d.Digest == root.Digest {
				t = tag
			} else {
				out.Blobs = append(out.Blobs, bd)
			}
			if _, err := s.putManifest(ctx, r, name, t, p, body); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return PushedImage{}, fmt.Errorf("image %s: %w", name, err)
	}
	return out, nil
}

// UntagImage deletes tag of repository path of project projectID when it still names
// digest. A tag moved to another image since, a tag or repository that is gone: nothing
// to do.
func (s *Service) UntagImage(ctx context.Context, projectID, path, tag string, digest blob.Digest) error {
	r, err := s.store.GetRepo(ctx, projectID, path)
	if errors.Is(err, ErrNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	t, err := s.store.GetTag(ctx, r.ID, tag)
	if errors.Is(err, ErrNotFound) || (err == nil && t.Digest != digest) {
		return nil
	}
	if err != nil {
		return err
	}
	if err := s.store.DeleteTag(ctx, r.ID, tag); err != nil && !errors.Is(err, ErrNotFound) {
		return err
	}
	return nil
}

// readBlob reads a manifest from the blob store (at most oci.MaxManifestSize).
func (s *Service) readBlob(ctx context.Context, d blob.Digest) ([]byte, error) {
	s.keeper.Keep(d)
	rc, _, err := s.blobs.Get(ctx, d)
	if errors.Is(err, blob.ErrNotFound) {
		return nil, notFound(CodeManifestBlobUnknown, "manifest %s is not in the store: upload it first", d)
	}
	if err != nil {
		return nil, err
	}
	defer rc.Close()
	b, err := io.ReadAll(io.LimitReader(rc, oci.MaxManifestSize+1))
	if err != nil {
		return nil, err
	}
	if len(b) > oci.MaxManifestSize {
		return nil, errorf(CodeManifestInvalid, "manifest %s is larger than %d bytes", d, oci.MaxManifestSize)
	}
	return b, nil
}

// storeSource reads image content from the blob store (an oci.Source for Walk).
type storeSource struct {
	blobs  blob.Store
	keeper Keeper
}

func (storeSource) Index(context.Context) (oci.Index, error) { return oci.Index{}, nil }

func (s storeSource) Open(ctx context.Context, d oci.Descriptor) (io.ReadCloser, error) {
	bd := blob.Digest(d.Digest)
	s.keeper.Keep(bd)
	rc, _, err := s.blobs.Get(ctx, bd)
	if errors.Is(err, blob.ErrNotFound) {
		return nil, notFound(CodeManifestBlobUnknown, "%s is not in the store: upload it first", bd)
	}
	return rc, err
}
