package controller

import (
	"bytes"
	"context"
	"encoding/json/v2"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/BryanSant/syre/internal/blob"
	"github.com/BryanSant/syre/internal/config"
	"github.com/BryanSant/syre/internal/deploy"
	"github.com/BryanSant/syre/internal/fleetapi"
	"github.com/BryanSant/syre/internal/pipeline"
	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/store"
	"github.com/BryanSant/syre/internal/store/sqlite/sqlitetest"
	"github.com/BryanSant/syre/internal/tokenbudget"
	"github.com/BryanSant/syre/internal/tokenbudget/tokenbudgettest"
)

// lockedBuffer is a log sink tests read while the hub writes.
type lockedBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (l *lockedBuffer) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}

func (l *lockedBuffer) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.String()
}

// newChatServerLogging is newChatServer with the hub logging everything, debug included,
// to w.
func newChatServerLogging(t *testing.T, w io.Writer) *chatServer {
	t.Helper()
	dbPath := filepath.Join(t.TempDir(), "hub.db")
	st, err := sqlitetest.Open(context.Background(), dbPath)
	if err != nil {
		t.Fatal(err)
	}
	cfg := config.DefaultControllerConfig()
	cfg.NoAuth = true
	srv := mustNewServer(t, cfg, st, slog.New(slog.NewTextHandler(w, &slog.HandlerOptions{Level: slog.LevelDebug})), "test")
	th := &testHub{h: srv.hub, st: st, svc: srv.service, ts: httptest.NewServer(srv), dbPath: dbPath}
	t.Cleanup(th.stop)
	return &chatServer{testHub: th, srv: srv}
}

const deployTestFile = `[service.api]
kind = "binary"
artifact = "api-linux-amd64"
run = "{bin} serve --port 8080"
secrets = "api"

[service.api.health]
http = "http://127.0.0.1:8080/healthz"
interval = "10s"
start_grace = "5s"

[[service.api.log]]
match = "panic:"
`

// secret values of the test's secret sets: none may reach an agent.
const (
	stagingSecret    = "stg-pw-6fd1c0a9e4"
	productionSecret = "prod-pw-b37e29d5c8"
)

// passRun answers a pipeline.run on build like syred: the release step's binary goes
// into the blob store over the link, and the passed result carries it and the commit's
// deploy file.
func passRun(t *testing.T, cs *chatServer, build *fakeWorker, sha string, binary []byte) pipeline.Run {
	t.Helper()
	return passRunWith(t, cs, build, sha, binary, deployTestFile)
}

// passRunWith is passRun with the commit's deploy file.
func passRunWith(t *testing.T, cs *chatServer, build *fakeWorker, sha string, binary []byte, deployFile string) pipeline.Run {
	t.Helper()
	sent, err := protocol.DecodePayload[protocol.PipelineRun](build.expect(protocol.MsgPipelineRun, 5*time.Second))
	if err != nil || sent.SHA != sha {
		t.Fatalf("pipeline.run %+v %v", sent, err)
	}
	dg := blob.DigestOf(binary)
	if ready, done := linkUpload(t, build, sent.RunID, binary, protocol.MaxBlobChunk, dg); !ready.Have && !done.OK {
		t.Fatalf("upload: %+v %+v", ready, done)
	}
	now := time.Now().UTC()
	build.send(protocol.MsgPipelineResult, protocol.PipelineResult{
		RunID: sent.RunID, SHA: sha, State: protocol.PipelinePassed,
		Steps:      []protocol.PipelineStepReport{{RunID: sent.RunID, SHA: sha, Name: "build", Run: "make dist", Release: true, State: protocol.StepPassed}},
		Artifacts:  []protocol.PipelineArtifact{{Step: "build", Name: "api-linux-amd64", Path: "dist/api-linux-amd64", Digest: string(dg), Size: int64(len(binary))}},
		DeployFile: deployFile, StartedAt: now, FinishedAt: now,
	})
	var run pipeline.Run
	waitFor(t, 5*time.Second, "the run passed", func() bool {
		run, _ = cs.h.mods.pipelines.Get(context.Background(), sent.RunID)
		return run.State == protocol.PipelinePassed
	})
	return run
}

// waitDeploy waits for the deploy of env in state and returns it.
func waitDeploy(t *testing.T, cs *chatServer, envID string, state protocol.DeployState) deploy.Deploy {
	t.Helper()
	return waitDeployWithin(t, cs, envID, state, 5*time.Second)
}

// waitDeployWithin is waitDeploy with its own timeout.
func waitDeployWithin(t *testing.T, cs *chatServer, envID string, state protocol.DeployState, within time.Duration) deploy.Deploy {
	t.Helper()
	var d deploy.Deploy
	waitFor(t, within, "a deploy "+string(state), func() bool {
		flushEvents(t, cs.testHub)
		ds, _ := cs.h.mods.deploys.Deploys(context.Background(), deploy.DeployFilter{EnvironmentID: envID, Limit: 1})
		if len(ds) == 1 && ds[0].State == state {
			d, _ = cs.h.mods.deploys.Deploy(context.Background(), ds[0].ID)
			return true
		}
		return false
	})
	return d
}

func pulseTriggers(t *testing.T, cs *chatServer, kind protocol.PulseTriggerKind) []store.FleetEvent {
	t.Helper()
	evs, _ := cs.st.ListFleetEvents(context.Background(), store.FleetEventFilter{Limit: 500})
	var out []store.FleetEvent
	for _, e := range evs {
		if e.Kind == store.EventKindPulse && e.Action == string(kind) {
			out = append(out, e)
		}
	}
	return out
}

// The exit criterion of F3 on the hub (docs/design/factory.md, "Deploys"): a merge's
// pipeline run passes with its artifact; a release is built from it; it reaches staging
// by itself (the target fetches the artifact over its link, with staging's secret
// values); production waits for an approval card, which a person approves over REST; it
// applies there. A second release fails its health gate in production and is rolled
// back, a pulse trigger each time. Through all of it, no secret value reaches anything an
// agent reads.
func TestDeployEndToEnd(t *testing.T) {
	t.Parallel()
	logs := &lockedBuffer{}
	cs := newChatServerLogging(t, logs)
	ctx := context.Background()
	browser := cs.dialBrowser(t)

	devInfo := testWorkerInfo("w-dev", "dev")
	devInfo.Facts = &protocol.MachineFacts{OSName: "linux", CPUCores: 16, RAMTotalMB: 65536,
		Checkouts: []protocol.ReportedCheckout{{Path: "/src/api", RemoteURL: "example.com/acme/api"}}}
	dev := cs.connectWorker(t, devInfo, nil, "w-dev")
	build := cs.connectWorker(t, testWorkerInfo("w-build", "builder"), nil, "w-build")
	stage := cs.connectWorker(t, testWorkerInfo("w-stage", "stage"), nil, "w-stage")
	prod := cs.connectWorker(t, testWorkerInfo("w-prod", "prod"), nil, "w-prod")
	for id, pol := range map[string]string{
		"w-dev":   `{"role":"interactive","allowed_work":["chat","task","issue"]}`,
		"w-stage": `{"role":"dedicated","allowed_work":["deploy"]}`,
		"w-prod":  `{"role":"serving"}`,
	} {
		if err := cs.st.SetWorkerPolicy(ctx, id, pol); err != nil {
			t.Fatal(err)
		}
	}
	stageD, prodD := newFakeDeployer(t, stage), newFakeDeployer(t, prod)
	f := newPipelineFixture(t, cs.st, "w-dev")
	const sha1 = "1111aaaa2222bbbb3333cccc4444dddd5555eeee"
	var devRuns atomic.Int32
	stop := answerMerges(dev, sha1, &devRuns)
	defer stop()

	// Environments, targets and secret sets, as Settings → Environments makes them.
	envAPI := func(method, path string, body any, want int) []byte {
		t.Helper()
		code, raw := cs.api(t, method, path, body)
		if code != want {
			t.Fatalf("%s %s: %d %s", method, path, code, raw)
		}
		return raw
	}
	var staging, production deploy.EnvironmentView
	_ = json.Unmarshal(envAPI(http.MethodPost, "/api/projects/"+f.proj.SID+"/environments", map[string]any{"name": "staging", "kind": "staging"}, http.StatusCreated), &staging)
	_ = json.Unmarshal(envAPI(http.MethodPost, "/api/projects/"+f.proj.SID+"/environments", map[string]any{"name": "production", "kind": "production"}, http.StatusCreated), &production)
	if staging.RequiresApproval || !production.RequiresApproval {
		t.Fatalf("approval defaults %+v %+v", staging.Environment, production.Environment)
	}
	refusal := envAPI(http.MethodPost, "/api/environments/"+production.SID+"/targets", map[string]any{"machine": "stage"}, http.StatusBadRequest)
	if !strings.Contains(string(refusal), "accepts only serving machines") {
		t.Fatalf("a dedicated production target: %s", refusal)
	}
	envAPI(http.MethodPost, "/api/environments/"+production.SID+"/targets", map[string]any{"machine": "prod"}, http.StatusOK)
	envAPI(http.MethodPost, "/api/environments/"+staging.SID+"/targets", map[string]any{"machine": "stage"}, http.StatusOK)
	envAPI(http.MethodPut, "/api/environments/"+staging.SID+"/secret-sets/api", map[string]any{"values": map[string]string{"DB_PASSWORD": stagingSecret}}, http.StatusOK)
	envAPI(http.MethodPut, "/api/environments/"+production.SID+"/secret-sets/api", map[string]any{"values": map[string]string{"DB_PASSWORD": productionSecret}}, http.StatusOK)
	envList := envAPI(http.MethodGet, "/api/projects/"+f.proj.SID+"/environments", nil, http.StatusOK)
	if !strings.Contains(string(envList), `"DB_PASSWORD"`) || !strings.Contains(string(envList), `"prod"`) {
		t.Fatalf("environments: %s", envList)
	}

	// Review → Approve: the merge runs the pipeline, which passes with the binary.
	if code, raw := cs.api(t, http.MethodPost, "/api/tasks/"+f.task.ID+"/review", map[string]any{"decision": "approved"}); code != http.StatusOK {
		t.Fatalf("approve review: %d %s", code, raw)
	}
	binary1 := bytes.Repeat([]byte("\x7fELF api v1 "), 40000) // two data frames
	passRun(t, cs, build, sha1, binary1)

	// The release reaches staging by itself.
	d := waitDeploy(t, cs, staging.ID, protocol.DeploySucceeded)
	rels, _ := cs.h.mods.deploys.Releases(ctx, f.proj.ID, 0)
	if len(rels) != 1 || rels[0].Repos[0].SHA != sha1 || d.ReleaseID != rels[0].ID {
		t.Fatalf("release %+v, staging deploy %+v", rels, d)
	}
	rel1 := rels[0]
	applies := stageD.applied()
	if len(applies) != 1 || applies[0].Services[0].Secrets["DB_PASSWORD"] != stagingSecret || applies[0].ReleaseSID != rel1.SID {
		t.Fatalf("staging applies %+v", applies)
	}
	if got := stageD.bytesOf(string(blob.DigestOf(binary1))); !bytes.Equal(got, binary1) {
		t.Fatalf("staging fetched %d bytes over its link, want %d", len(got), len(binary1))
	}
	if cs.h.mods.blobs.OpenDownloads() != 0 {
		t.Fatal("a download is still open")
	}
	// Another machine cannot fetch the release's blob: the deploy is not applying there.
	getID := "0193f0aa-0000-7000-8000-00000000beef"
	build.send(protocol.MsgBlobGet, protocol.BlobGet{ID: getID, Scope: d.ID, Digest: string(blob.DigestOf(binary1))})
	if r, _ := protocol.DecodePayload[protocol.BlobGetReady](build.expect(protocol.MsgBlobGetReady, 5*time.Second)); r.ID != getID || !strings.Contains(r.Error, "is not a blob that work") {
		t.Fatalf("a download for another machine's deploy: %+v", r)
	}
	if prodD.applied() != nil {
		t.Fatal("production applied before approval")
	}

	// Production waits for a person: the approval card's data.
	pd := waitDeploy(t, cs, production.ID, protocol.DeployAwaitingApproval)
	var cards []deploy.DeployView
	if err := json.Unmarshal(envAPI(http.MethodGet, "/api/deploys?state=awaiting_approval", nil, http.StatusOK), &cards); err != nil || len(cards) != 1 {
		t.Fatalf("cards %+v %v", cards, err)
	}
	card := cards[0]
	if card.SID != pd.SID || card.Environment != "production" || card.EnvironmentKind != deploy.KindProduction || card.Project != "Factory" ||
		len(card.Commits) != 1 || card.Commits[0].To != sha1 || card.Commits[0].RunSID == "" || len(card.Services) != 1 ||
		card.Services[0].Change != deploy.ChangeAdded || len(card.Targets) != 0 {
		t.Fatalf("approval card %+v", card)
	}
	if n := len(pulseTriggers(t, cs, protocol.PulseTriggerDeployAwaitingApproval)); n != 1 {
		t.Fatalf("awaiting-approval pulse triggers: %d", n)
	}
	pulseText := cs.h.buildBoardPulse(ctx, pulseTriggers(t, cs, protocol.PulseTriggerDeployAwaitingApproval)).Text()
	if !strings.Contains(pulseText, "Trigger: deploy awaiting approval: "+rel1.SID+" → production ("+pd.SID+")") {
		t.Fatalf("pulse:\n%s", pulseText)
	}
	tokenbudgettest.Assert(t, "pulse_with_deploy_awaiting_approval", pulseText, tokenbudget.Pulse)

	// The Orchestrator has no way to approve: manage_work has no such action, and its
	// promote asks for a deploy that waits like this one.
	direct, remote := schedSessions(t, cs)
	if _, _, dErr, rErr := callBoth(t, direct, remote, "manage_work", map[string]any{"action": "approve", "items": []any{map[string]any{"id": pd.SID}}}); !dErr || !rErr {
		t.Fatal("manage_work approved a deploy")
	}
	insp, _, _, _ := callBoth(t, direct, remote, "inspect", map[string]any{"kind": "deploy", "target": "Factory"})
	for _, want := range []string{"env staging (staging, auto) on stage: runs " + rel1.SID, "env production (production, approval) on prod: runs nothing",
		pd.SID + " " + rel1.SID + " → production awaiting_approval"} {
		if !strings.Contains(insp, want) {
			t.Fatalf("inspect deploy lacks %q:\n%s", want, insp)
		}
	}
	tokenbudgettest.Assert(t, "inspect_deploy_project", insp, tokenbudget.Digest)

	// A person approves the card: it applies in production.
	var approved deploy.DeployView
	_ = json.Unmarshal(envAPI(http.MethodPost, "/api/deploys/"+pd.SID+"/approve", map[string]any{}, http.StatusOK), &approved)
	if approved.Approver != "local" || approved.State != protocol.DeployQueued {
		t.Fatalf("approved %+v", approved.Deploy)
	}
	envAPI(http.MethodPost, "/api/deploys/"+pd.SID+"/approve", map[string]any{}, http.StatusConflict)
	waitDeploy(t, cs, production.ID, protocol.DeploySucceeded)
	if a := prodD.applied(); len(a) != 1 || a[0].Services[0].Secrets["DB_PASSWORD"] != productionSecret || a[0].Previous != nil {
		t.Fatalf("production applies %+v", a)
	}
	if cur, _ := cs.h.mods.deploys.CurrentRelease(ctx, production.ID); cur != rel1.ID {
		t.Fatalf("production runs %q", cur)
	}

	// A second release fails its health gate in production: rolled back by the target,
	// with no approval, and the deploy says so.
	const sha2 = "9999aaaa8888bbbb7777cccc6666dddd5555eeee"
	if _, err := cs.h.mods.pipelines.Queue(ctx, pipeline.Request{ProjectID: f.proj.ID, RepoID: f.repo.ID, Ref: "main", SHA: sha2, Trigger: pipeline.TriggerMerge}); err != nil {
		t.Fatal(err)
	}
	passRun(t, cs, build, sha2, bytes.Repeat([]byte("\x7fELF api v2 "), 1000))
	waitDeploy(t, cs, staging.ID, protocol.DeploySucceeded)
	rels, _ = cs.h.mods.deploys.Releases(ctx, f.proj.ID, 1)
	rel2 := rels[0]
	prodD.mu.Lock()
	prodD.failHealth[rel2.SID] = true
	prodD.logLine = "panic: dial db: password " + productionSecret + " rejected"
	prodD.mu.Unlock()
	pd2 := waitDeploy(t, cs, production.ID, protocol.DeployAwaitingApproval)
	envAPI(http.MethodPost, "/api/deploys/"+pd2.SID+"/approve", nil, http.StatusOK)
	rb := waitDeploy(t, cs, production.ID, protocol.DeployRolledBack)
	if rb.ID != pd2.ID || !rb.Targets[0].RolledBack || rb.Targets[0].Health != protocol.HealthFailed || rb.PreviousReleaseID != rel1.ID ||
		!strings.Contains(rb.Targets[0].LogTail, deploy.Redacted) {
		t.Fatalf("rolled back %+v", rb)
	}
	if a := prodD.applied(); len(a) != 2 || a[1].Previous == nil || a[1].Previous.ReleaseSID != rel1.SID {
		t.Fatalf("second production apply %+v", a)
	}
	if cur, _ := cs.h.mods.deploys.CurrentRelease(ctx, production.ID); cur != rel1.ID {
		t.Fatalf("production runs %q after the rollback", cur)
	}
	waitFor(t, 5*time.Second, "deploy_rolled_back pulse trigger", func() bool {
		flushEvents(t, cs.testHub)
		return len(pulseTriggers(t, cs, protocol.PulseTriggerDeployRolledBack)) == 1
	})
	rbPulse := cs.h.buildBoardPulse(ctx, pulseTriggers(t, cs, protocol.PulseTriggerDeployRolledBack)).Text()
	if !strings.Contains(rbPulse, "Trigger: deploy rolled back: "+rel2.SID+" in production ("+pd2.SID+")") {
		t.Fatalf("pulse:\n%s", rbPulse)
	}
	tokenbudgettest.Assert(t, "pulse_with_deploy_rolled_back", rbPulse, tokenbudget.Pulse)
	one, _, _, _ := callBoth(t, direct, remote, "inspect", map[string]any{"kind": "deploy", "target": pd2.SID})
	for _, want := range []string{"deploy: " + pd2.SID + " " + rel2.SID + " → production", "state: rolled_back, approved by local; from " + rel1.SID,
		"prod rolled_back health failed", "commits: api " + sha1[:12] + ".." + sha2[:12], "services: api changed", "log tail:", deploy.Redacted} {
		if !strings.Contains(one, want) {
			t.Fatalf("inspect deploy lacks %q:\n%s", want, one)
		}
	}
	tokenbudgettest.Assert(t, "inspect_deploy_rolled_back", one, tokenbudget.Digest)
	// The Orchestrator asks to promote production (staging's release, again; over both
	// surfaces, the second request superseding the first) and to roll staging back: the
	// promotion waits for a person; the rollback applies, as staging needs no approval.
	promoted, promotedRemote, _, _ := callBoth(t, direct, remote, "manage_work", map[string]any{"action": "promote", "items": []any{map[string]any{"project": "Factory", "id": "production"}}})
	for _, text := range []string{promoted, promotedRemote} {
		if !strings.Contains(text, "awaiting_approval") || !strings.Contains(text, "you cannot approve it") || !strings.Contains(text, rel2.SID) {
			t.Fatalf("promote: %s", text)
		}
	}
	rbRes := callTool(t, direct, "manage_work", map[string]any{"action": "rollback", "items": []any{map[string]any{"project": "Factory", "id": "staging"}}})
	rbText := toolText(rbRes)
	if !strings.Contains(rbText, `"environment":"staging"`) || !strings.Contains(rbText, rel1.SID) {
		t.Fatalf("rollback: %s", rbText)
	}
	waitFor(t, 5*time.Second, "staging back on the first release", func() bool {
		cur, _ := cs.h.mods.deploys.CurrentRelease(ctx, staging.ID)
		return cur == rel1.ID
	})

	// No secret value reached anything an agent reads.
	var seen []string
	add := func(what, text string) { seen = append(seen, what+":\n"+text) }
	pkt, err := cs.h.CompileDispatchPacket(ctx, f.issue.ID, PacketOptions{})
	if err != nil {
		t.Fatal(err)
	}
	add("packet", pkt.Text())
	for _, target := range []string{"Factory", pd.SID, pd2.SID, rel1.SID, rel2.SID} {
		res, err := cs.srv.service.Inspect(ctx, fleetapi.InspectRequest{Kind: protocol.InspectKindDeploy, Target: target})
		if err != nil {
			t.Fatal(err)
		}
		add("inspect deploy "+target, res.Text)
	}
	for _, run := range []string{f.proj.Name} {
		res, _ := cs.srv.service.Inspect(ctx, fleetapi.InspectRequest{Kind: protocol.InspectKindPipeline, Target: run})
		add("inspect pipeline", res.Text)
	}
	runs, _ := cs.h.mods.pipelines.List(ctx, pipeline.RunFilter{ProjectID: f.proj.ID})
	for _, r := range runs {
		add("digest "+r.SID, r.DigestJSON)
	}
	allPulse, _ := cs.st.ListFleetEvents(ctx, store.FleetEventFilter{Limit: 500})
	add("pulse", cs.h.buildBoardPulse(ctx, allPulse).Text())
	for _, e := range allPulse {
		add("fleet event", e.Summary+" "+e.MetaJSON)
	}
	for _, tool := range []struct {
		name string
		args map[string]any
	}{
		{"inspect", map[string]any{"kind": "deploy", "target": "Factory"}},
		{"inspect", map[string]any{"kind": "deploy", "target": pd2.SID}},
		{"fleet_status", map[string]any{"detail": "machines"}},
		{"backlog", map[string]any{}},
	} {
		d, r, _, _ := callBoth(t, direct, remote, tool.name, tool.args)
		add("mcp "+tool.name, d+"\n"+r)
	}
	add("mcp promote", promoted)
	add("mcp rollback", rbText)
	for _, path := range []string{"/api/projects/" + f.proj.SID + "/environments", "/api/deploys", "/api/projects/" + f.proj.SID + "/releases",
		"/api/releases/" + rel2.SID, "/api/deploys/" + pd2.SID, "/api/projects/" + f.proj.SID + "/pipeline-runs"} {
		add("GET "+path, string(envAPI(http.MethodGet, path, nil, http.StatusOK)))
	}
	add("browser updates", drainText(browser))
	add("hub log", logs.String())
	for _, text := range seen {
		for _, secret := range []string{stagingSecret, productionSecret} {
			if strings.Contains(text, secret) {
				t.Errorf("a secret value reached %s", text[:min(len(text), 2000)])
			}
		}
	}
	if !strings.Contains(logs.String(), "deploy sent") {
		t.Fatal("the hub log was not captured")
	}
}

// drainText is every text frame fw received so far.
func drainText(fw *fakeWorker) string {
	var b strings.Builder
	for {
		select {
		case env := <-fw.frames:
			fmt.Fprintf(&b, "%s %s\n", env.Type, env.Payload)
		default:
			return b.String()
		}
	}
}

// Approving a deploy is a person's: an MCP credential is refused at the REST route, as
// for an override.
func TestDeployApprovalRefusesMCPCredentials(t *testing.T) {
	t.Parallel()
	_, base := newAuthTestServer(t)
	tok := mintMCPCredential(t, base, testRecoveryKey)
	for _, path := range []string{"/api/deploys/dpabcde/approve", "/api/deploys/dpabcde/deny", "/api/environments/enabcde/promote"} {
		if resp, raw := call(t, http.MethodPost, base+path, tok, nil, `{}`, nil); resp.StatusCode != http.StatusForbidden {
			t.Fatalf("MCP credential on %s: %d %s, want 403", path, resp.StatusCode, raw)
		}
	}
	// A person's credential reaches the route (and finds no such deploy).
	if resp, raw := call(t, http.MethodPost, base+"/api/deploys/dpabcde/approve", testRecoveryKey, nil, `{}`, nil); resp.StatusCode != http.StatusNotFound {
		t.Fatalf("a person approving an unknown deploy: %d %s", resp.StatusCode, raw)
	}
}
