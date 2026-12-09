package controller

import (
	"bytes"
	"context"
	"encoding/json/v2"
	"net/http"
	"net/url"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/BryanSant/syre/internal/blob"
	"github.com/BryanSant/syre/internal/deploy"
	"github.com/BryanSant/syre/internal/events"
	"github.com/BryanSant/syre/internal/fleetapi"
	"github.com/BryanSant/syre/internal/oci"
	"github.com/BryanSant/syre/internal/oci/ocitest"
	"github.com/BryanSant/syre/internal/pipeline"
	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/tokenbudget"
	"github.com/BryanSant/syre/internal/tokenbudget/tokenbudgettest"
)

// imageTestDeployFile is a compose service whose compose service web runs the image web.
const imageTestDeployFile = `[service.shop]
kind = "compose"
compose = "deploy/compose.yaml"
images = { web = "web" }
secrets = "api"

[service.shop.health]
http = "http://127.0.0.1:8081/healthz"
start_grace = "5s"
`

const imageTestCompose = `services:
  web:
    image: web:dev
    environment:
      DB_PASSWORD: ${DB_PASSWORD}
    ports: ["8081:8080"]
`

// builtImage is an image a fake build made: its blobs (manifest last) by digest.
type builtImage struct {
	root  oci.Descriptor
	blobs map[string][]byte
	order []string
}

// buildImage makes an OCI image whose layer holds content.
func buildImage(t *testing.T, content string) builtImage {
	t.Helper()
	im := builtImage{blobs: map[string][]byte{}}
	add := func(b []byte, mediaType string) oci.Descriptor {
		d := oci.Descriptor{MediaType: mediaType, Digest: blob.DigestOf(b), Size: int64(len(b))}
		im.blobs[string(d.Digest)] = b
		im.order = append(im.order, string(d.Digest))
		return d
	}
	cfg := add([]byte(`{"architecture":"amd64","os":"linux","config":{"Cmd":["/web"]}}`), oci.MediaTypeImageConfig)
	layer := add(bytes.Repeat([]byte(content), 30000), oci.MediaTypeImageLayer) // several data frames
	m, err := json.Marshal(oci.Manifest{SchemaVersion: 2, MediaType: oci.MediaTypeImageManifest, Config: cfg, Layers: []oci.Descriptor{layer}})
	if err != nil {
		t.Fatal(err)
	}
	im.root = add(m, oci.MediaTypeImageManifest)
	return im
}

// passImageRun answers a pipeline.run on build like syred with an [[image]]: every blob
// of the image goes into the blob store over the link, and the passed result names the
// image, the commit's deploy file and its compose file.
func passImageRun(t *testing.T, cs *chatServer, build *fakeWorker, sha string, im builtImage) pipeline.Run {
	t.Helper()
	sent, err := protocol.DecodePayload[protocol.PipelineRun](build.expect(protocol.MsgPipelineRun, 5*time.Second))
	if err != nil || sent.SHA != sha {
		t.Fatalf("pipeline.run %+v %v", sent, err)
	}
	for _, dg := range im.order {
		data := im.blobs[dg]
		if ready, done := linkUpload(t, build, sent.RunID, data, protocol.MaxBlobChunk, blob.Digest(dg)); !ready.Have && !done.OK {
			t.Fatalf("upload %s: %+v %+v", dg, ready, done)
		}
	}
	now := time.Now().UTC()
	build.send(protocol.MsgPipelineResult, protocol.PipelineResult{
		RunID: sent.RunID, SHA: sha, State: protocol.PipelinePassed, Requires: &protocol.PipelineRequires{Container: true},
		Steps: []protocol.PipelineStepReport{{RunID: sent.RunID, SHA: sha, Name: "image:web", Run: "podman build -f Containerfile .", Release: true, State: protocol.StepPassed}},
		Images: []protocol.PipelineImage{{Name: "web", Digest: string(im.root.Digest), MediaType: im.root.MediaType, Size: im.root.Size,
			Platform: "linux/amd64"}},
		DeployFile: imageTestDeployFile, ComposeFiles: map[string]string{"deploy/compose.yaml": imageTestCompose},
		StartedAt: now, FinishedAt: now,
	})
	var run pipeline.Run
	waitFor(t, 5*time.Second, "the run passed", func() bool {
		run, _ = cs.h.mods.pipelines.Get(context.Background(), sent.RunID)
		return run.State == protocol.PipelinePassed || run.State == protocol.PipelineError
	})
	if run.State != protocol.PipelinePassed {
		t.Fatalf("run %+v", run)
	}
	return run
}

// The exit criterion of F6 on the hub (M2; docs/design/factory.md, "Images" and "Compose
// services"): a merge's pipeline run builds an image, whose blobs reach the hub's blob
// store over the builder's link; the hub records it in its own registry as
// factory/web:<commit> (pullable over /v2/ with Syre's client); a release pins it by
// digest in the compose file it carries; the staging target pulls it by digest over its
// link and passes its health gate. A second image fails its gate and is rolled back.
// Through it, no registry outside the hub and no forge: the image lives in the hub.
// A released image survives the blob collector even once the registry and the pipeline
// forgot it.
func TestContainerServiceEndToEnd(t *testing.T) {
	t.Parallel()
	logs := &lockedBuffer{}
	cs := newChatServerLogging(t, logs)
	t.Cleanup(func() {
		if t.Failed() {
			heads, _ := cs.h.mods.deploys.Heads(context.Background(), "")
			t.Logf("heads %+v", heads)
			ds, _ := cs.h.mods.deploys.Deploys(context.Background(), deploy.DeployFilter{})
			t.Logf("deploys %+v", ds)
			for _, line := range strings.Split(logs.String(), "\n") {
				if strings.Contains(line, "deploy") || strings.Contains(line, "release") || strings.Contains(line, "level=WARN") || strings.Contains(line, "level=ERROR") {
					t.Log(line)
				}
			}
		}
	})
	ctx := context.Background()
	if cs.h.mods.registry == nil {
		t.Fatal("the test hub has no registry")
	}
	devInfo := testWorkerInfo("w-dev", "dev")
	devInfo.Facts = &protocol.MachineFacts{OSName: "linux", CPUCores: 16, RAMTotalMB: 65536,
		Checkouts: []protocol.ReportedCheckout{{Path: "/src/api", RemoteURL: "example.com/acme/api"}}}
	dev := cs.connectWorker(t, devInfo, nil, "w-dev")
	buildInfo := testWorkerInfo("w-build", "builder")
	buildInfo.Facts = &protocol.MachineFacts{OSName: "linux", CPUCores: 16, RAMTotalMB: 65536,
		ContainerRuntimes: []protocol.ContainerRuntime{{Name: "podman", Path: "/usr/bin/podman", Version: "5.7.0", Rootless: true}}}
	build := cs.connectWorker(t, buildInfo, nil, "w-build")
	stage := cs.connectWorker(t, testWorkerInfo("w-stage", "stage"), nil, "w-stage")
	for id, pol := range map[string]string{
		"w-dev":   `{"role":"interactive","allowed_work":["chat","task","issue"]}`,
		"w-stage": `{"role":"dedicated","allowed_work":["deploy"]}`,
	} {
		if err := cs.st.SetWorkerPolicy(ctx, id, pol); err != nil {
			t.Fatal(err)
		}
	}
	stageD := newFakeDeployer(t, stage)
	f := newPipelineFixture(t, cs.st, "w-dev")
	const sha1 = "1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a"
	var devRuns atomic.Int32
	stop := answerMerges(dev, sha1, &devRuns)
	defer stop()
	envAPI := func(method, path string, body any, want int) []byte {
		t.Helper()
		code, raw := cs.api(t, method, path, body)
		if code != want {
			t.Fatalf("%s %s: %d %s", method, path, code, raw)
		}
		return raw
	}
	var staging deploy.EnvironmentView
	_ = json.Unmarshal(envAPI(http.MethodPost, "/api/projects/"+f.proj.SID+"/environments", map[string]any{"name": "staging", "kind": "staging"}, http.StatusCreated), &staging)
	envAPI(http.MethodPost, "/api/environments/"+staging.SID+"/targets", map[string]any{"machine": "stage"}, http.StatusOK)
	envAPI(http.MethodPut, "/api/environments/"+staging.SID+"/secret-sets/api", map[string]any{"values": map[string]string{"DB_PASSWORD": stagingSecret}}, http.StatusOK)
	// The project also publishes the image to an external registry (one that signs in with
	// the Docker token protocol, as Docker Hub does).
	ext := ocitest.New(t, ocitest.Options{Username: "acme", Password: "dckr_pat_push", TokenLife: time.Minute})
	envAPI(http.MethodPut, "/api/registries/"+ext.Host()+"/credential", map[string]any{"kind": "dockerhub", "username": "acme", "token": "dckr_pat_push"}, http.StatusOK)
	envAPI(http.MethodPost, "/api/projects/"+f.proj.SID+"/push-targets", map[string]any{"image": "web", "repository": ext.Host() + "/acme/web"}, http.StatusCreated)

	// Review → Approve: the merge runs the pipeline, which builds the image and pushes
	// it over the link.
	if code, raw := cs.api(t, http.MethodPost, "/api/tasks/"+f.task.ID+"/review", map[string]any{"decision": "approved"}); code != http.StatusOK {
		t.Fatalf("approve review: %d %s", code, raw)
	}
	img1 := buildImage(t, "web v1 ")
	run1 := passImageRun(t, cs, build, sha1, img1)

	// The image is in the hub's registry, tagged with the commit, recorded with the run.
	view := cs.h.mods.pipelines.View(ctx, run1, false)
	if len(view.Images) != 1 || view.Images[0].Reference != "factory/web:"+sha1 || view.Images[0].Digest != string(img1.root.Digest) {
		t.Fatalf("run images %+v", view.Images)
	}
	runText, err := cs.srv.service.Inspect(ctx, fleetapi.InspectRequest{Kind: protocol.InspectKindPipeline, Target: run1.SID})
	if err != nil || !strings.Contains(runText.Text, "images: web ") || !strings.Contains(runText.Text, string(img1.root.Digest)[:len("sha256:")+12]) {
		t.Fatalf("inspect run: %v\n%s", err, runText.Text)
	}
	tokenbudgettest.Assert(t, "inspect_pipeline_run_with_image", runText.Text, tokenbudget.Digest)
	if tags, _, err := cs.h.mods.registry.Tags(ctx, "factory/web", "", -1); err != nil || !slices.Equal(tags, []string{sha1}) {
		t.Fatalf("registry tags %v %v", tags, err)
	}
	u, _ := url.Parse(cs.ts.URL)
	ref, err := oci.ParseReference(u.Host + "/factory/web:" + sha1)
	if err != nil {
		t.Fatal(err)
	}
	pulled, err := oci.CreateLayout(filepath.Join(t.TempDir(), "pulled"))
	if err != nil {
		t.Fatal(err)
	}
	if d, err := (&oci.Client{}).Pull(ctx, ref, pulled, oci.PullOptions{}); err != nil || d.Digest != img1.root.Digest {
		t.Fatalf("pull over /v2/: %+v %v", d, err)
	}
	// The hub pushed it from its blob store to the external registry, tagged with the commit.
	waitFor(t, 5*time.Second, "the image in the external registry", func() bool {
		d, ok := ext.Has("acme/web", sha1)
		return ok && d == string(img1.root.Digest)
	})

	// A release pins it by digest, and staging (no approval) pulls it by digest over its
	// link: manifest, config and layer.
	d1 := waitDeploy(t, cs, staging.ID, protocol.DeploySucceeded)
	rels, _ := cs.h.mods.deploys.Releases(ctx, f.proj.ID, 0)
	if len(rels) != 1 || d1.ReleaseID != rels[0].ID {
		t.Fatalf("releases %+v, deploy %+v", rels, d1)
	}
	rel1 := rels[0]
	sv := rel1.Services[0]
	pinned := "localhost/factory/web@" + string(img1.root.Digest)
	if sv.Kind != protocol.ServiceCompose || len(sv.Images) != 1 || sv.Images[0].Digest != string(img1.root.Digest) ||
		!strings.Contains(sv.Compose, "image: "+pinned) || len(sv.Images[0].Blobs) != 2 {
		t.Fatalf("pinned %+v\n%s", sv, sv.Compose)
	}
	applies := stageD.applied()
	if len(applies) != 1 || applies[0].Services[0].Compose != sv.Compose || applies[0].Services[0].Secrets["DB_PASSWORD"] != stagingSecret {
		t.Fatalf("applies %+v", applies)
	}
	for dg, b := range img1.blobs {
		if got := stageD.bytesOf(dg); !bytes.Equal(got, b) {
			t.Fatalf("staging fetched %d bytes of %s, want %d", len(got), dg, len(b))
		}
	}
	insp, err := cs.srv.service.Inspect(ctx, fleetapi.InspectRequest{Kind: protocol.InspectKindDeploy, Target: rel1.SID})
	if err != nil || !strings.Contains(insp.Text, "shop compose web=web@"+string(img1.root.Digest)[:len("sha256:")+12]) {
		t.Fatalf("inspect release: %v\n%s", err, insp.Text)
	}

	// A second image fails its health gate in staging: rolled back by the target.
	const sha2 = "2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b"
	if _, err := cs.h.mods.pipelines.Queue(ctx, pipeline.Request{ProjectID: f.proj.ID, RepoID: f.repo.ID, Ref: "main", SHA: sha2, Trigger: pipeline.TriggerMerge}); err != nil {
		t.Fatal(err)
	}
	img2 := buildImage(t, "web v2 ")
	stageD.mu.Lock()
	stageD.healthyOnly = rel1.SID // every other release fails its health gate here
	stageD.mu.Unlock()
	passImageRun(t, cs, build, sha2, img2)
	rb := waitDeploy(t, cs, staging.ID, protocol.DeployRolledBack)
	if rb.ReleaseID == rel1.ID || !rb.Targets[0].RolledBack || rb.PreviousReleaseID != rel1.ID {
		t.Fatalf("rolled back %+v", rb)
	}
	if a := stageD.applied(); len(a) != 2 || a[1].Previous == nil || a[1].Previous.ReleaseSID != rel1.SID ||
		a[1].Services[0].Images[0].Digest != string(img2.root.Digest) || stageD.bytesOf(string(img2.root.Digest)) == nil {
		t.Fatalf("second apply %+v", a)
	}
	if cur, _ := cs.h.mods.deploys.CurrentRelease(ctx, staging.ID); cur != rel1.ID {
		t.Fatalf("staging runs %q", cur)
	}

	// Garbage collection: the registry forgets the first image (its tag, manifest and
	// blob links) and the pipeline its runs; staging still runs it, so a collection two
	// days later keeps every blob of it. A blob nothing names goes in the same pass.
	reg := cs.h.mods.registry
	if err := reg.DeleteManifest(ctx, "factory/web", string(img1.root.Digest)); err != nil {
		t.Fatal(err)
	}
	for dg := range img1.blobs {
		if dg != string(img1.root.Digest) {
			if err := reg.DeleteBlob(ctx, "factory/web", dg); err != nil {
				t.Fatal(err)
			}
		}
	}
	if err := cs.h.mods.pipelines.OnRepoDeleted(ctx, events.Meta{}, events.RepoDeleted{RepoID: f.repo.ID}); err != nil {
		t.Fatal(err)
	}
	orphan := []byte("a blob nothing names")
	if _, err := cs.h.mods.blobs.Store().Put(ctx, blob.DigestOf(orphan), int64(len(orphan)), bytes.NewReader(orphan)); err != nil {
		t.Fatal(err)
	}
	col, err := cs.h.mods.blobs.Collect(ctx, time.Now().Add(48*time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	for dg := range img1.blobs {
		if _, err := cs.h.mods.blobs.Store().Stat(ctx, blob.Digest(dg)); err != nil {
			t.Fatalf("%s of the released image was collected (%+v): %v", dg, col, err)
		}
	}
	if _, err := cs.h.mods.blobs.Store().Stat(ctx, blob.DigestOf(orphan)); err == nil {
		t.Fatalf("the collector kept a blob nothing names: %+v", col)
	}
}
