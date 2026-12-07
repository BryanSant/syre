package registry_test

import (
	"context"
	"errors"
	"os"
	"slices"
	"testing"
	"time"

	"github.com/BryanSant/syre/internal/blob"
	"github.com/BryanSant/syre/internal/oci"
	"github.com/BryanSant/syre/internal/registry"
)

// A pipeline run's image arrives in the blob store blob by blob (over syred's link) and
// is recorded with PushImage: it is then the project's repository exactly as a push over
// /v2/ would have left it, tagged with the commit, and pulls over /v2/ like any image. A
// blob missing from the store is refused. Untagging by an old run removes the tag only
// while it names that run's image. A release that still pins the image keeps every blob
// through the collector once the tag is gone; without it the image goes.
func TestPushImageFromTheBlobStore(t *testing.T) {
	ctx := context.Background()
	w := newWorld(t)
	src := newLayout(t)
	root := image(t, src, "amd64", random(t, 3000), random(t, 70<<10))
	all := digests(t, src, root)
	for _, d := range all {
		b, err := os.ReadFile(src.BlobPath(oci.Digest(d)))
		if err != nil {
			t.Fatal(err)
		}
		w.stored(b)
	}
	const sha = "0123456789abcdef0123456789abcdef01234567"
	root.Platform = nil
	got, err := w.svc.PushImage(ctx, "proj-1", "web", sha, root)
	if err != nil {
		t.Fatal(err)
	}
	if got.Reference != "factory/web:"+sha || len(got.Blobs) != 3 || slices.Contains(got.Blobs, blob.Digest(root.Digest)) {
		t.Fatalf("pushed %+v", got)
	}
	var total int64
	for _, d := range all {
		info, _ := w.disk.Stat(ctx, d)
		total += info.Size
	}
	if got.Size != total {
		t.Fatalf("size %d, want %d", got.Size, total)
	}
	// It pulls over the Distribution API by its tag, every blob the same.
	dst := newLayout(t)
	pulled, err := w.client(machineToken).Pull(ctx, w.ref("factory/web:"+sha), dst, oci.PullOptions{})
	if err != nil || pulled.Digest != root.Digest {
		t.Fatalf("pull %+v %v", pulled, err)
	}
	if n := sameBlobs(t, src, dst, root); n != 4 {
		t.Fatalf("%d blobs pulled", n)
	}
	// Recording it again is harmless.
	if _, err := w.svc.PushImage(ctx, "proj-1", "web", sha, root); err != nil {
		t.Fatal(err)
	}

	// A blob that never reached the store: refused, nothing tagged.
	other := newLayout(t)
	missing := image(t, other, "arm64", random(t, 100))
	missing.Platform = nil
	_, err = w.svc.PushImage(ctx, "proj-1", "web", "beta", missing)
	var rerr *registry.Error
	if !errors.As(err, &rerr) {
		t.Fatalf("a missing blob: %v", err)
	}
	if tags, _, _ := w.svc.Tags(ctx, "factory/web", "", -1); !slices.Equal(tags, []string{sha}) {
		t.Fatalf("tags %v", tags)
	}
	if _, err := w.svc.PushImage(ctx, "proj-9", "web", sha, root); !errors.Is(err, registry.ErrNotFound) {
		t.Fatalf("an unknown project: %v", err)
	}

	// An old run whose image the tag no longer names leaves the tag alone.
	if err := w.svc.UntagImage(ctx, "proj-1", "web", sha, blob.DigestOf([]byte("another image"))); err != nil {
		t.Fatal(err)
	}
	if tags, _, _ := w.svc.Tags(ctx, "factory/web", "", -1); len(tags) != 1 {
		t.Fatalf("tags after a stale untag %v", tags)
	}
	// Its own run's retention removes the tag; a release pins the image: it survives the
	// registry's compaction and the collector a day later.
	if err := w.svc.UntagImage(ctx, "proj-1", "web", sha, blob.Digest(root.Digest)); err != nil {
		t.Fatal(err)
	}
	if tags, _, _ := w.svc.Tags(ctx, "factory/web", "", -1); len(tags) != 0 {
		t.Fatalf("tags after untag %v", tags)
	}
	release := &liveRelease{pins: all}
	w.pins.Add("releases", release)
	w.clock.advance(2 * 24 * time.Hour)
	if _, err := w.svc.Compact(ctx, 1000); err != nil {
		t.Fatal(err)
	}
	if _, err := w.blobs.Collect(ctx, w.clock.now()); err != nil {
		t.Fatal(err)
	}
	for _, d := range all {
		if !w.has(d) {
			t.Fatalf("%s of a released image was collected", d)
		}
	}
	// Unpinned, the untagged image goes.
	release.pins = nil
	if _, err := w.blobs.Collect(ctx, w.clock.now()); err != nil {
		t.Fatal(err)
	}
	for _, d := range all {
		if w.has(d) {
			t.Fatalf("%s of an image nothing names was kept", d)
		}
	}
}

// liveRelease is a release that pins blobs while pins holds them.
type liveRelease struct{ pins []blob.Digest }

func (r *liveRelease) ReferencedDigests(context.Context) ([]blob.Digest, error) { return r.pins, nil }
