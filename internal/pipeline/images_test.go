package pipeline_test

import (
	"context"
	"errors"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/BryanSant/syre/internal/blob"
	"github.com/BryanSant/syre/internal/events"
	"github.com/BryanSant/syre/internal/pipeline"
	"github.com/BryanSant/syre/internal/protocol"
)

// fakeRegistry records the images the domain pushes and untags.
type fakeRegistry struct {
	mu       sync.Mutex
	pushed   []string // "<project>/<name>:<tag> <digest>"
	untagged []string
	refuse   error
}

func (r *fakeRegistry) PushImage(_ context.Context, projectID, name, tag string, root pipeline.ImageRoot) (pipeline.PushedImage, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.refuse != nil {
		return pipeline.PushedImage{}, r.refuse
	}
	r.pushed = append(r.pushed, projectID+"/"+name+":"+tag+" "+root.Digest)
	return pipeline.PushedImage{Reference: "factory/" + name + ":" + tag, Size: root.Size + 300,
		Blobs: []string{string(blob.DigestOf([]byte("config of " + name))), string(blob.DigestOf([]byte("layer of " + name)))}}, nil
}

func (r *fakeRegistry) UntagImage(_ context.Context, projectID, name, tag, digest string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.untagged = append(r.untagged, projectID+"/"+name+":"+tag+" "+digest)
	return nil
}

// A passed result's images go into the registry tagged with the run's commit and are
// recorded with the run's end, like its artifacts: RunFinished carries them (and the
// compose files the deploy file names), FindImage finds them, and the blob collector
// keeps every blob they reach. A registry that refuses one ends the run in error.
// Retention drops an old run's image with its tag.
func TestPassedRunRecordsItsImages(t *testing.T) {
	w := newWorld(t)
	ctx := context.Background()
	reg := &fakeRegistry{}
	svc := pipeline.New(pipeline.Deps{Store: w.store, Repos: fakeRepos{w.repo}, Fleet: w.fleet, Events: w.bus, Registry: reg})
	var got []pipeline.RunFinished
	events.On(w.bus, "test", func(_ context.Context, _ events.Meta, ev pipeline.RunFinished) error {
		got = append(got, ev)
		return nil
	})
	finish := func(sha string, refuse error) pipeline.Run {
		t.Helper()
		reg.refuse = refuse
		run, err := svc.Queue(ctx, pipeline.Request{RepoID: "repo-1", Ref: "main", SHA: sha})
		if err != nil {
			t.Fatal(err)
		}
		svc.Schedule(ctx, &placer{machine: "m1"})
		manifest := string(blob.DigestOf([]byte("manifest " + sha)))
		w.fleet.deliver(t, "m1", protocol.MsgPipelineResult, protocol.PipelineResult{RunID: run.ID, SHA: sha, State: protocol.PipelinePassed,
			Steps:        []protocol.PipelineStepReport{{RunID: run.ID, Index: 0, Name: "image:web", Release: true, State: protocol.StepPassed}},
			Images:       []protocol.PipelineImage{{Name: "web", Digest: manifest, MediaType: "application/vnd.oci.image.manifest.v1+json", Size: 500, Platform: "linux/amd64"}},
			DeployFile:   "[service.shop]\n",
			ComposeFiles: map[string]string{"deploy/compose.yaml": "services: {}\n"},
			FinishedAt:   time.Now()})
		if err := w.bus.Flush(ctx); err != nil {
			t.Fatal(err)
		}
		r, _ := svc.Get(ctx, run.ID)
		return r
	}
	const sha1 = "1111111111111111111111111111111111111111"
	run := finish(sha1, nil)
	if run.State != protocol.PipelinePassed {
		t.Fatalf("run %+v", run)
	}
	if !slices.Equal(reg.pushed, []string{"proj-1/web:" + sha1 + " " + string(blob.DigestOf([]byte("manifest "+sha1)))}) {
		t.Fatalf("pushed %v", reg.pushed)
	}
	if len(got) != 1 || len(got[0].Images) != 1 || got[0].Images[0].Reference != "factory/web:"+sha1 || got[0].Images[0].Size != 800 ||
		len(got[0].Images[0].Blobs) != 2 || got[0].ComposeFiles["deploy/compose.yaml"] != "services: {}\n" {
		t.Fatalf("events %+v", got)
	}
	img, err := svc.FindImage(ctx, "repo-1", sha1, "web")
	if err != nil || img.RunID != run.ID || img.Platform != "linux/amd64" || img.MediaType != "application/vnd.oci.image.manifest.v1+json" ||
		img.ManifestSize != 500 || img.Size != 800 {
		t.Fatalf("FindImage %+v %v", img, err)
	}
	if v := svc.View(ctx, run, false); len(v.Images) != 1 || v.Images[0].Reference != "factory/web:"+sha1 || v.Images[0].Blobs != nil {
		t.Fatalf("view %+v", v.Images)
	}
	ds, _ := svc.ReferencedDigests(ctx)
	for _, d := range img.Digests() {
		if !slices.Contains(ds, blob.Digest(d)) {
			t.Fatalf("%s not kept: %v", d, ds)
		}
	}

	// The registry refuses: the run ends in error and records no image.
	refused := finish("2222222222222222222222222222222222222222", errors.New("MANIFEST_BLOB_UNKNOWN: blob is gone"))
	if refused.State != protocol.PipelineError || !strings.Contains(refused.Error, "the registry refused it") {
		t.Fatalf("refused %+v", refused)
	}
	if _, err := svc.FindImage(ctx, "repo-1", "2222222222222222222222222222222222222222", "web"); !errors.Is(err, pipeline.ErrNotFound) {
		t.Fatalf("an errored run's image: %v", err)
	}

	// A newer passed run: retention keeping one passed run drops the old image and its tag.
	finish("3333333333333333333333333333333333333333", nil)
	if _, err := svc.Compact(ctx, time.Now(), pipeline.Retention{KeepPassed: 1, EndedFor: time.Hour}, 100); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(reg.untagged, []string{"proj-1/web:" + sha1 + " " + string(blob.DigestOf([]byte("manifest "+sha1)))}) {
		t.Fatalf("untagged %v", reg.untagged)
	}
	if _, err := svc.FindImage(ctx, "repo-1", sha1, "web"); !errors.Is(err, pipeline.ErrNotFound) {
		t.Fatalf("the old image is still recorded: %v", err)
	}
}
