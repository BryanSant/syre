package registry_test

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"testing"
	"time"

	"github.com/BryanSant/syre/internal/blob"
	"github.com/BryanSant/syre/internal/events"
	"github.com/BryanSant/syre/internal/oci"
)

// fixedRefs is another domain's Referrer (pipeline artifacts, live releases, mirror
// bundles) naming fixed digests.
type fixedRefs []blob.Digest

func (f fixedRefs) ReferencedDigests(context.Context) ([]blob.Digest, error) { return f, nil }

// failingRefs is a Referrer that cannot say what it needs.
type failingRefs struct{}

func (failingRefs) ReferencedDigests(context.Context) ([]blob.Digest, error) {
	return nil, errors.New("database is locked")
}

// digests are every digest root reaches in src.
func digests(t *testing.T, src *oci.Layout, root oci.Descriptor) []blob.Digest {
	t.Helper()
	var out []blob.Digest
	if err := oci.Walk(context.Background(), src, root, func(d oci.Descriptor, _ oci.WalkKind) error {
		out = append(out, blob.Digest(d.Digest))
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	return out
}

// stored puts bytes straight into the blob store (as another domain would).
func (w *world) stored(b []byte) blob.Digest {
	w.t.Helper()
	d := blob.DigestOf(b)
	if _, err := w.disk.Put(context.Background(), d, int64(len(b)), bytes.NewReader(b)); err != nil {
		w.t.Fatal(err)
	}
	return d
}

func (w *world) has(d blob.Digest) bool {
	_, err := w.disk.Stat(context.Background(), d)
	return err == nil
}

func TestGarbageCollection(t *testing.T) {
	ctx := context.Background()
	w := newWorld(t)
	src := newLayout(t)
	c := w.client(machineToken)
	push := func(ref string, d oci.Descriptor) {
		t.Helper()
		if _, err := c.Push(ctx, src, d, w.ref(ref), oci.PushOptions{}); err != nil {
			t.Fatalf("push %s: %v", ref, err)
		}
	}
	byDigest := func(d oci.Descriptor) string { return "factory/api@" + string(d.Digest) }

	// Live: a tagged image; an index tagged, whose image was pushed by digest; a
	// referrer (untagged) of the tagged image.
	tagged := image(t, src, "tagged", random(t, 3000))
	push("factory/api:v1", tagged)
	child := image(t, src, "child", random(t, 3000))
	push(byDigest(child), child)
	index := put(t, src, oci.MediaTypeImageIndex, marshal(t, oci.Index{SchemaVersion: 2, MediaType: oci.MediaTypeImageIndex,
		Manifests: []oci.Descriptor{child}}))
	push("factory/api:multi", index)
	subject := tagged
	subject.Platform = nil
	referrer := put(t, src, oci.MediaTypeImageManifest, marshal(t, oci.Manifest{SchemaVersion: 2, MediaType: oci.MediaTypeImageManifest,
		ArtifactType: "application/vnd.example.sbom", Config: put(t, src, oci.MediaTypeEmptyJSON, []byte("{}")),
		Layers: []oci.Descriptor{put(t, src, "text/plain", []byte("sbom of tagged"))}, Subject: &subject}))
	push(byDigest(referrer), referrer)
	// Dead after the grace period: an untagged image, a tag moved off an image, and a
	// blob uploaded that no manifest names.
	untagged := image(t, src, "untagged", random(t, 3000))
	push(byDigest(untagged), untagged)
	moved := image(t, src, "moved", random(t, 3000))
	push("factory/api:latest", moved)
	orphan := random(t, 777)
	if r := w.do(http.MethodPost, "/v2/factory/api/blobs/uploads/?digest="+string(oci.DigestOf(orphan)), machineToken, orphan, nil); r.StatusCode != http.StatusCreated {
		t.Fatalf("orphan upload: %d", r.StatusCode)
	}
	// Other domains' blobs: an artifact, a live release's pin, a mirror's bundle; and a
	// blob nothing names.
	artifact, pinned, bundle := w.stored([]byte("artifact")), w.stored([]byte("release pin")), w.stored([]byte("bundle"))
	w.pins.Add("artifacts", fixedRefs{artifact})
	w.pins.Add("releases", fixedRefs{pinned})
	w.pins.Add("mirrors", fixedRefs{bundle})
	nobody := w.stored([]byte("nobody names me"))
	kept := w.stored([]byte("a domain is about to name me"))
	reused := []byte("an old blob pushed again")
	w.stored(reused)
	// An upload that will sit past its expiry, and the tag moved.
	r := w.do(http.MethodPost, "/v2/factory/api/blobs/uploads/", machineToken, nil, nil)
	stale := r.Header.Get("Location")
	moved2 := image(t, src, "moved2", random(t, 3000))
	push("factory/api:latest", moved2)

	// Two days later: what the registry made then is past its grace.
	w.clock.advance(48 * time.Hour)
	later := time.Now().Add(48 * time.Hour)
	// Young: an untagged image pushed now, an upload in progress, an old blob pushed
	// again (its file is old, its link new), a blob a domain keeps.
	young := image(t, src, "young", random(t, 3000))
	push(byDigest(young), young)
	r = w.do(http.MethodPost, "/v2/factory/api/blobs/uploads/", machineToken, nil, nil)
	inflight := r.Header.Get("Location")
	half := random(t, 1000)
	if r := w.do(http.MethodPatch, inflight, machineToken, half[:500], nil); r.StatusCode != http.StatusAccepted {
		t.Fatalf("in-flight chunk: %d", r.StatusCode)
	}
	if r := w.do(http.MethodPost, "/v2/factory/api/blobs/uploads/?digest="+string(oci.DigestOf(reused)), machineToken, reused, nil); r.StatusCode != http.StatusCreated {
		t.Fatalf("re-push: %d", r.StatusCode)
	}
	w.blobs.Keep(kept)

	// A Referrer that fails stops the collector: nothing is deleted.
	failing := blob.New(blob.Deps{Store: w.disk, Referrers: []blob.Referrer{w.pins, failingRefs{}}})
	if _, err := failing.Collect(ctx, later); !errors.Is(err, blob.ErrReferrersUnavailable) {
		t.Fatalf("a failing referrer: %v", err)
	}
	if !w.has(nobody) {
		t.Fatal("the collector deleted with a referrer failing")
	}

	// The registry's retention step, then the collector: one pass.
	res, err := w.svc.Compact(ctx, 0)
	if err != nil || !res.Done {
		t.Fatalf("compact: %+v %v", res, err)
	}
	col, err := w.blobs.Collect(ctx, later)
	if err != nil {
		t.Fatal(err)
	}

	for name, ds := range map[string][]blob.Digest{
		"tagged": digests(t, src, tagged), "index": digests(t, src, index), "referrer": digests(t, src, referrer),
		"young": digests(t, src, young), "the latest tag": digests(t, src, moved2),
		"artifact": {artifact}, "release pin": {pinned}, "mirror bundle": {bundle}, "kept": {kept}, "re-pushed": {blob.DigestOf(reused)},
	} {
		for _, d := range ds {
			if !w.has(d) {
				t.Errorf("%s: %s was swept", name, d)
			}
		}
	}
	gone := []blob.Digest{blob.DigestOf(orphan), nobody}
	for _, root := range []oci.Descriptor{untagged, moved} {
		gone = append(gone, digests(t, src, root)...)
	}
	for _, d := range gone {
		if w.has(d) {
			t.Errorf("%s survived", d)
		}
	}
	if col.Swept != int64(len(gone)) || col.Marked == 0 || col.FreedBytes == 0 {
		t.Fatalf("collection: %+v, want %d swept", col, len(gone))
	}
	if last := w.blobs.LastCollection(); last == nil || last.Swept != col.Swept {
		t.Fatalf("last collection: %+v", last)
	}

	// The registry agrees: what it forgot is unknown, what it kept is served.
	if _, err := c.Resolve(ctx, w.ref(byDigest(untagged))); !errors.Is(err, oci.ErrNotFound) {
		t.Fatalf("the untagged image: %v", err)
	}
	for _, ref := range []string{"factory/api:v1", "factory/api:multi", "factory/api:latest", byDigest(referrer), byDigest(young), byDigest(child)} {
		if _, err := w.client(personToken).Pull(ctx, w.ref(ref), newLayout(t), oci.PullOptions{}); err != nil {
			t.Fatalf("pull %s after collection: %v", ref, err)
		}
	}
	// The expired upload is gone; the one in flight finishes.
	if r := w.do(http.MethodGet, stale, machineToken, nil, nil); r.StatusCode != http.StatusNotFound {
		t.Fatalf("an expired upload: %d", r.StatusCode)
	}
	if r := w.do(http.MethodPut, inflight+"?digest="+string(oci.DigestOf(half)), machineToken, half[500:], nil); r.StatusCode != http.StatusCreated {
		t.Fatalf("finishing the upload in flight: %d", r.StatusCode)
	}

	// A second pass finds nothing more.
	if _, err := w.svc.Compact(ctx, 0); err != nil {
		t.Fatal(err)
	}
	if col, err := w.blobs.Collect(ctx, later); err != nil || col.Swept != 0 {
		t.Fatalf("second collection: %+v %v", col, err)
	}
	st, err := w.svc.Stats(ctx)
	if err != nil || st.Repositories != 1 || st.Tags != 3 || st.Bytes == 0 {
		t.Fatalf("stats: %+v %v", st, err)
	}
}

// A deleted project's repositories go with it, and their blobs with the next pass.
func TestProjectDeletedForgetsRepositories(t *testing.T) {
	ctx := context.Background()
	w := newWorld(t)
	src := newLayout(t)
	m := image(t, src, "amd64", random(t, 100))
	if _, err := w.client(personToken).Push(ctx, src, m, w.ref("factory/api:v1"), oci.PushOptions{}); err != nil {
		t.Fatal(err)
	}
	ev := events.ProjectDeleted{ProjectID: "proj-1"}
	if err := w.svc.OnProjectDeleted(ctx, events.Meta{}, ev); err != nil {
		t.Fatal(err)
	}
	if err := w.svc.OnProjectDeleted(ctx, events.Meta{}, ev); err != nil {
		t.Fatal("not idempotent:", err)
	}
	w.clock.advance(48 * time.Hour) // past what the push kept
	if col, err := w.blobs.Collect(ctx, time.Now().Add(48*time.Hour)); err != nil || col.Swept != 3 {
		t.Fatalf("collection after the project went: %+v %v", col, err)
	}
}
