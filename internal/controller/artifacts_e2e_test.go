package controller

import (
	"bytes"
	"context"
	"encoding/json/v2"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/BryanSant/syre/internal/blob"
	"github.com/BryanSant/syre/internal/config"
	"github.com/BryanSant/syre/internal/ids"
	"github.com/BryanSant/syre/internal/pipeline"
	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/store"
	"github.com/BryanSant/syre/internal/tokenbudget"
	"github.com/BryanSant/syre/internal/tokenbudget/tokenbudgettest"
	"github.com/BryanSant/syre/internal/worker/drivers"
)

// linkUpload puts data into the hub's blob store over fw's link as syred does (blob.put,
// chunk frames, blob.put.close) and returns the hub's answers. It stops after ready when
// the hub has the blob or refused it.
func linkUpload(t *testing.T, fw *fakeWorker, runID string, data []byte, chunk int, digest blob.Digest) (protocol.BlobPutReady, protocol.BlobPutDone) {
	t.Helper()
	id := ids.UUID()
	fw.send(protocol.MsgBlobPut, protocol.BlobPut{ID: id, Scope: runID, Digest: string(digest), Size: int64(len(data))})
	ready, err := protocol.DecodePayload[protocol.BlobPutReady](fw.expect(protocol.MsgBlobPutReady, 5*time.Second))
	if err != nil || ready.ID != id {
		t.Fatalf("ready %+v %v", ready, err)
	}
	if ready.Have || ready.Error != "" {
		return ready, protocol.BlobPutDone{}
	}
	var seq uint64
	for off := 0; off < len(data); off += chunk {
		seq++
		frame, err := protocol.EncodeBlobChunk(id, seq, data[off:min(off+chunk, len(data))])
		if err != nil {
			t.Fatal(err)
		}
		if err := fw.conn.Write(fw.ctx, websocket.MessageBinary, frame); err != nil {
			t.Fatal(err)
		}
		ack, _ := protocol.DecodePayload[protocol.BlobPutAck](fw.expect(protocol.MsgBlobPutAck, 5*time.Second))
		if ack.ID != id || ack.Seq != seq {
			t.Fatalf("ack %+v, want seq %d", ack, seq)
		}
	}
	fw.send(protocol.MsgBlobPutClose, protocol.BlobPutClose{ID: id, Chunks: seq, Bytes: int64(len(data))})
	done, err := protocol.DecodePayload[protocol.BlobPutDone](fw.expect(protocol.MsgBlobPutDone, 5*time.Second))
	if err != nil || done.ID != id {
		t.Fatalf("done %+v %v", done, err)
	}
	return ready, done
}

// The exit criterion of F2 (docs/design/factory.md, "Blobs and artifacts"): a merge runs
// the repo's pipeline, the machine uploads the release step's binary into the hub's blob
// store over its link (a second upload of it is skipped: the hub has it), the passed
// result records the artifact, it is found by (repo, commit, name), the run's detail
// lists it, inspect names it, and GET /api/blobs/{digest} returns the same bytes.
func TestPipelineArtifactsEndToEnd(t *testing.T) {
	t.Parallel()
	cs := newChatServer(t)
	ctx := context.Background()
	devInfo := testWorkerInfo("w-dev", "dev")
	devInfo.Facts = &protocol.MachineFacts{OSName: "linux", CPUCores: 16, RAMTotalMB: 65536,
		Checkouts: []protocol.ReportedCheckout{{Path: "/src/api", RemoteURL: "example.com/acme/api"}}}
	dev := cs.connectWorker(t, devInfo, nil, "w-dev")
	if err := cs.st.SetWorkerPolicy(ctx, "w-dev", `{"role":"interactive","allowed_work":["chat","task","issue"]}`); err != nil {
		t.Fatal(err)
	}
	build := cs.connectWorker(t, testWorkerInfo("w-build", "builder"), nil, "w-build")
	f := newPipelineFixture(t, cs.st, "w-dev")
	const mergeSHA = "4f2a9c1d7e3b5a6c8d9e0f1a2b3c4d5e6f7a8b9c"
	var devRuns atomic.Int32
	stop := answerMerges(dev, mergeSHA, &devRuns)
	defer stop()

	if code, raw := cs.api(t, http.MethodPost, "/api/tasks/"+f.task.ID+"/review", map[string]any{"decision": "approved"}); code != http.StatusOK {
		t.Fatalf("approve: %d %s", code, raw)
	}
	sent, err := protocol.DecodePayload[protocol.PipelineRun](build.expect(protocol.MsgPipelineRun, 5*time.Second))
	if err != nil || sent.SHA != mergeSHA {
		t.Fatalf("pipeline.run %+v %v", sent, err)
	}

	// The release step built a 600 KiB binary; the machine uploads it in 256 KiB chunks.
	binary := bytes.Repeat([]byte("\x7fELF api-linux-amd64 "), 30000)
	dg := blob.DigestOf(binary)
	if ready, done := linkUpload(t, build, sent.RunID, binary, protocol.MaxBlobChunk, dg); ready.Have || !done.OK {
		t.Fatalf("upload: %+v %+v", ready, done)
	}
	// Uploading it again is skipped: the hub has it.
	if ready, _ := linkUpload(t, build, sent.RunID, binary, protocol.MaxBlobChunk, dg); !ready.Have {
		t.Fatalf("second upload not skipped: %+v", ready)
	}
	// Another machine cannot upload for a run that is not running there.
	other := cs.connectWorker(t, testWorkerInfo("w-other", "other"), nil, "w-other")
	if ready, _ := linkUpload(t, other, sent.RunID, []byte("x"), 1, blob.DigestOf([]byte("x"))); ready.Error == "" || !strings.Contains(ready.Error, "has no work") {
		t.Fatalf("upload from another machine: %+v", ready)
	}

	start := time.Now().UTC()
	steps := []protocol.PipelineStepReport{
		{RunID: sent.RunID, SHA: mergeSHA, Index: 0, Name: "test", Run: "go test ./...", State: protocol.StepPassed, StartedAt: start, FinishedAt: start.Add(time.Second), DurationMS: 1000},
		{RunID: sent.RunID, SHA: mergeSHA, Index: 1, Name: "build", Run: "make dist", Release: true, State: protocol.StepPassed, StartedAt: start, FinishedAt: start.Add(2 * time.Second), DurationMS: 2000},
	}
	build.send(protocol.MsgPipelineResult, protocol.PipelineResult{
		RunID: sent.RunID, SHA: mergeSHA, State: protocol.PipelinePassed, Steps: steps,
		Artifacts: []protocol.PipelineArtifact{{Step: "build", Name: "api-linux-amd64", Path: "dist/api-linux-amd64", Digest: string(dg), Size: int64(len(binary))}},
		StartedAt: start, FinishedAt: start.Add(3 * time.Second),
	})
	waitFor(t, 5*time.Second, "run passed", func() bool {
		r, _ := cs.h.mods.pipelines.Get(ctx, sent.RunID)
		return r.State == protocol.PipelinePassed
	})
	run, _ := cs.h.mods.pipelines.Get(ctx, sent.RunID)

	// The row: found by (repo, commit, name), as a deploy file names it.
	art, err := cs.h.mods.pipelines.FindArtifact(ctx, f.repo.ID, mergeSHA, "api-linux-amd64")
	if err != nil || art.RunID != run.ID || art.Digest != string(dg) || art.Size != int64(len(binary)) || art.Step != "build" ||
		art.Path != "dist/api-linux-amd64" || art.ProjectID != f.proj.ID {
		t.Fatalf("artifact %+v %v", art, err)
	}

	// The run's detail lists it.
	code, raw := cs.api(t, http.MethodGet, "/api/pipeline-runs/"+run.SID, nil)
	var view pipeline.RunView
	if code != http.StatusOK || json.Unmarshal(raw, &view) != nil || len(view.Artifacts) != 1 || view.Artifacts[0].Digest != string(dg) {
		t.Fatalf("run detail: %d %s", code, raw)
	}

	// inspect names it, well within the digest budget.
	res, err := cs.srv.service.Inspect(ctx, InspectRequest{Kind: protocol.InspectKindPipeline, Target: run.SID})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(res.Text, "artifacts: api-linux-amd64 ") || !strings.Contains(res.Text, string(dg)[:len("sha256:")+12]+" (build)") {
		t.Fatalf("inspect:\n%s", res.Text)
	}
	tokenbudgettest.Assert(t, "passed_pipeline_run_with_artifacts", res.Text, tokenbudget.Digest)

	// Downloadable by digest: the same bytes.
	resp, err := http.Get(cs.ts.URL + "/api/blobs/" + string(dg) + "?name=api-linux-amd64")
	if err != nil {
		t.Fatal(err)
	}
	got, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK || !bytes.Equal(got, binary) || resp.Header.Get("Content-Length") != strconv.Itoa(len(binary)) {
		t.Fatalf("GET blob: %d, %d bytes", resp.StatusCode, len(got))
	}
}

// Over the link, bytes that do not match the digest are refused at close and nothing is
// kept; a link that drops mid-upload leaves nothing; a passed result naming a blob the
// hub does not have ends the run in error.
func TestBlobLinkUploadRefusals(t *testing.T) {
	t.Parallel()
	cs := newChatServer(t)
	ctx := context.Background()
	build := cs.connectWorker(t, testWorkerInfo("w-build", "builder"), nil, "w-build")
	f := newPipelineFixture(t, cs.st, "w-build")
	run, err := cs.h.mods.pipelines.Queue(ctx, pipeline.Request{ProjectID: f.proj.ID, RepoID: f.repo.ID, SHA: "1111111111"})
	if err != nil {
		t.Fatal(err)
	}
	build.expect(protocol.MsgPipelineRun, 5*time.Second)
	st := cs.h.mods.blobs.Store()

	want := []byte("the real bytes")
	_, done := linkUpload(t, build, run.ID, []byte("other bytes!!!"), 4, blob.DigestOf(want))
	if done.OK || !strings.Contains(done.Error, "do not match") {
		t.Fatalf("mismatch: %+v", done)
	}
	if _, err := st.Stat(ctx, blob.DigestOf(want)); err == nil {
		t.Fatal("a mismatched upload was kept")
	}
	// A chunk out of order ends the upload.
	id := ids.UUID()
	build.send(protocol.MsgBlobPut, protocol.BlobPut{ID: id, Scope: run.ID, Digest: string(blob.DigestOf(want)), Size: int64(len(want))})
	build.expect(protocol.MsgBlobPutReady, 5*time.Second)
	frame, _ := protocol.EncodeBlobChunk(id, 2, want)
	_ = build.conn.Write(build.ctx, websocket.MessageBinary, frame)
	if d, _ := protocol.DecodePayload[protocol.BlobPutDone](build.expect(protocol.MsgBlobPutDone, 5*time.Second)); d.OK || !strings.Contains(d.Error, "chunk 2") {
		t.Fatalf("out of order: %+v", d)
	}

	// A link that drops mid-upload leaves no blob and no upload behind.
	id = ids.UUID()
	build.send(protocol.MsgBlobPut, protocol.BlobPut{ID: id, Scope: run.ID, Digest: string(blob.DigestOf(want)), Size: int64(len(want))})
	build.expect(protocol.MsgBlobPutReady, 5*time.Second)
	frame, _ = protocol.EncodeBlobChunk(id, 1, want[:4])
	_ = build.conn.Write(build.ctx, websocket.MessageBinary, frame)
	build.expect(protocol.MsgBlobPutAck, 5*time.Second)
	build.close()
	waitFor(t, 5*time.Second, "the upload dropped", func() bool {
		return cs.h.mods.blobs.OpenUploads() == 0
	})
	if _, err := st.Stat(ctx, blob.DigestOf(want)); err == nil {
		t.Fatal("a partial upload was kept")
	}

	// A passed result whose artifact is not in the store: the run ends in error.
	build = cs.dialWorkerHello(t, protocol.WorkerHelloPayload{Worker: testWorkerInfo("w-build", "builder"), Active: map[string][]string{pipeline.ActiveKind: {run.ID}}})
	build.send(protocol.MsgPipelineResult, protocol.PipelineResult{RunID: run.ID, SHA: "1111111111", State: protocol.PipelinePassed,
		Artifacts: []protocol.PipelineArtifact{{Step: "build", Name: "api", Path: "dist/api", Digest: string(blob.DigestOf(want)), Size: int64(len(want))}}})
	waitFor(t, 5*time.Second, "run ended", func() bool {
		r, _ := cs.h.mods.pipelines.Get(ctx, run.ID)
		return r.State != protocol.PipelineRunning
	})
	r, _ := cs.h.mods.pipelines.Get(ctx, run.ID)
	if r.State != protocol.PipelineError || !strings.Contains(r.Error, "not in the hub's blob store") {
		t.Fatalf("run %s: %s", r.State, r.Error)
	}
	if arts, _ := cs.h.mods.pipelines.Artifacts(ctx, pipeline.ArtifactFilter{RunID: run.ID}); len(arts) != 0 {
		t.Fatalf("artifacts recorded for an errored run: %+v", arts)
	}
}

// Retention keeps the blobs artifacts (or a pinned Referrer, F3's releases) name, and
// those a machine was just told are stored; it deletes the others once they are old.
func TestRetentionSweepsUnusedBlobs(t *testing.T) {
	t.Parallel()
	cs := newChatServer(t)
	ctx := context.Background()
	st := cs.h.mods.blobs.Store()
	put := func(s string) blob.Digest {
		d := blob.DigestOf([]byte(s))
		if _, err := st.Put(ctx, d, -1, strings.NewReader(s)); err != nil {
			t.Fatal(err)
		}
		return d
	}
	cs.connectWorker(t, testWorkerInfo("w-x", "box"), nil, "w-x")
	f := newPipelineFixture(t, cs.st, "w-x")
	named, pinned, orphan, fresh := put("named"), put("pinned"), put("orphan"), put("fresh")
	run, _ := pipeStore(cs.testHub).CreateRun(ctx, pipeline.Run{ProjectID: f.proj.ID, RepoID: f.repo.ID, SHA: "abc"})
	_, _ = pipeStore(cs.testHub).ClaimRun(ctx, run.ID, "w-x", time.Now())
	if ok, err := pipeStore(cs.testHub).FinishRun(ctx, pipeline.RunEnd{ID: run.ID, State: protocol.PipelinePassed, At: time.Now(),
		Artifacts: []pipeline.ArtifactFile{{Step: "build", Name: "named", Path: "named", Digest: string(named), Size: 5}}}); !ok || err != nil {
		t.Fatalf("finish %v %v", ok, err)
	}
	cs.h.mods.pins.Add("releases", digestsFunc(func(context.Context) ([]blob.Digest, error) { return []blob.Digest{pinned}, nil }))
	cs.h.mods.blobs.Keep(fresh)
	cs.h.retentionNow = func() time.Time { return time.Now().Add(48 * time.Hour) }
	pass, err := cs.h.runCompaction(ctx, "manual", true)
	if err != nil {
		t.Fatal(err)
	}
	for d, want := range map[blob.Digest]bool{named: true, pinned: true, orphan: false, fresh: true} {
		_, err := st.Stat(ctx, d)
		if (err == nil) != want {
			t.Errorf("%s kept = %v, want %v", d, err == nil, want)
		}
	}
	if pass.FreedBlobBytes != int64(len("orphan")) {
		t.Fatalf("freed %d", pass.FreedBlobBytes)
	}
	// A provider that fails keeps everything.
	gone := put("gone")
	cs.h.mods.pins.Add("broken", digestsFunc(func(context.Context) ([]blob.Digest, error) { return nil, context.DeadlineExceeded }))
	if _, err := cs.h.runCompaction(ctx, "manual", true); err != nil {
		t.Fatal(err)
	}
	if _, err := st.Stat(ctx, gone); err != nil {
		t.Fatal("a blob was deleted while a provider failed")
	}
	stats := cs.h.BlobStats(ctx, true)
	if !stats.Available || stats.Blobs != 4 || stats.Bytes == 0 {
		t.Fatalf("blob stats %+v", stats)
	}
}

// digestsFunc is a blob.Referrer.
type digestsFunc func(context.Context) ([]blob.Digest, error)

func (f digestsFunc) ReferencedDigests(ctx context.Context) ([]blob.Digest, error) { return f(ctx) }

// The F2 exit criterion with a real syred: a pipeline run at a commit builds a release
// binary, syred uploads it over its link before removing the checkout, the hub records
// the artifact with the passed run, and the blob is downloadable by digest.
func TestPipelineArtifactsWithRealSyred(t *testing.T) {
	t.Parallel()
	if runtime.GOOS == "windows" {
		t.Skip("uses sh pipeline steps")
	}
	cs := newChatServer(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	origin := filepath.Join(t.TempDir(), "api")
	git := func(args ...string) string {
		t.Helper()
		out, err := exec.Command("git", append([]string{"-C", origin}, args...)...).CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
		return strings.TrimSpace(string(out))
	}
	if err := os.MkdirAll(filepath.Join(origin, ".syre"), 0o755); err != nil {
		t.Fatal(err)
	}
	git("init", "-q", "-b", "main")
	git("config", "user.email", "t@example.com")
	git("config", "user.name", "T")
	pipelineTOML := `[[step]]
name = "build"
run = "mkdir -p dist && yes a | head -c 300000 > dist/api-linux-amd64 && echo $SYRE_COMMIT >> dist/api-linux-amd64"
release = true
artifacts = ["dist/api-linux-amd64"]
`
	if err := os.WriteFile(filepath.Join(origin, ".syre", "pipeline.toml"), []byte(pipelineTOML), 0o644); err != nil {
		t.Fatal(err)
	}
	git("add", "-A")
	git("commit", "-q", "-m", "init")
	sha := git("rev-parse", "HEAD")

	if err := cs.st.CreateProject(ctx, store.Project{Name: "Factory"}); err != nil {
		t.Fatal(err)
	}
	projs, _ := cs.st.ListProjects(ctx)
	var proj store.Project
	for _, p := range projs {
		if p.Name == "Factory" {
			proj = p
		}
	}
	if err := cs.st.CreateRepo(ctx, store.Repo{ProjectIDs: []string{proj.ID}, Name: "api", RemoteURL: origin, DefaultBranch: "main"}); err != nil {
		t.Fatal(err)
	}
	repos, _ := cs.st.ListRepos(ctx, proj.ID)

	root := t.TempDir()
	wCfg := config.DefaultWorkerConfig()
	wCfg.ControllerURL = cs.wsURL("/ws/worker")
	wCfg.WorkerID = "worker-build-e2e"
	wCfg.Name = "build-e2e"
	wCfg.HostGroup = "build-e2e"
	wCfg.AllowedRoots = []string{root}
	daemon := newTestDaemon(t, wCfg, drivers.DefaultRegistry, nil)
	done := make(chan struct{})
	go func() {
		defer close(done)
		_ = daemon.Run(ctx)
	}()
	defer func() {
		cancel()
		<-done
	}()
	waitFor(t, 10*time.Second, "syred to connect", func() bool { return cs.h.IsWorkerConnected("worker-build-e2e") })

	run, err := cs.h.mods.pipelines.Queue(ctx, pipeline.Request{ProjectID: proj.ID, RepoID: repos[0].ID, Ref: "main", SHA: sha})
	if err != nil {
		t.Fatal(err)
	}
	waitFor(t, 60*time.Second, "the run to end", func() bool {
		r, _ := cs.h.mods.pipelines.Get(ctx, run.ID)
		return protocol.PipelineFinal(r.State)
	})
	run, _ = cs.h.mods.pipelines.Get(ctx, run.ID)
	if run.State != protocol.PipelinePassed {
		t.Fatalf("run %s: %s (steps %+v)", run.State, run.Error, run.Steps)
	}
	art, err := cs.h.mods.pipelines.FindArtifact(ctx, repos[0].ID, sha, "api-linux-amd64")
	if err != nil {
		t.Fatal(err)
	}
	want := append(bytes.Repeat([]byte("a\n"), 150000), []byte(sha+"\n")...)
	if art.Size != int64(len(want)) || art.Digest != string(blob.DigestOf(want)) || art.Step != "build" {
		t.Fatalf("artifact %+v", art)
	}
	resp, err := http.Get(cs.ts.URL + "/api/blobs/" + art.Digest)
	if err != nil {
		t.Fatal(err)
	}
	got, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK || !bytes.Equal(got, want) {
		t.Fatalf("GET blob: %d, %d bytes", resp.StatusCode, len(got))
	}
	if _, err := os.Stat(filepath.Join(root, ".syre", "pipelines", run.SID)); !os.IsNotExist(err) {
		t.Fatalf("the run's checkout is still there: %v", err)
	}
}
