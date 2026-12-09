package controller

import (
	"context"
	"encoding/json/v2"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/BryanSant/syre/internal/deploy"
	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/runbook"
	"github.com/BryanSant/syre/internal/runbook/spec"
	"github.com/BryanSant/syre/internal/tokenbudget"
	"github.com/BryanSant/syre/internal/tokenbudget/tokenbudgettest"
	wrunbook "github.com/BryanSant/syre/internal/worker/runbook"
)

// memHost is a host the runbook applier changes in memory: a check is "test -f <path>",
// a script's lines "touch <path>" make one. Privileged commands record that they ran as
// root.
type memHost struct {
	mu      sync.Mutex
	files   map[string]bool
	scripts map[string]string
	root    []string
}

func newMemHost() *memHost { return &memHost{files: map[string]bool{}, scripts: map[string]string{}} }

func (m *memHost) Host(context.Context) (spec.Host, error) {
	return spec.Host{OS: "linux", Arch: "amd64", Distro: "ubuntu", Like: []string{"debian"}, Version: "24.04"}, nil
}
func (m *memHost) Elevate(context.Context) error { return nil }
func (m *memHost) Prepare(_ context.Context, scripts []protocol.RunbookScript) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, s := range scripts {
		m.scripts[s.Path] = s.Content
	}
	return nil
}
func (m *memHost) Run(_ context.Context, c wrunbook.Cmd) wrunbook.Output {
	m.mu.Lock()
	defer m.mu.Unlock()
	if c.Shell != "" {
		if m.files[strings.TrimPrefix(c.Shell, "test -f ")] {
			return wrunbook.Output{}
		}
		return wrunbook.Output{Exit: 1}
	}
	if c.Privileged {
		m.root = append(m.root, c.Script)
	}
	for _, line := range strings.Split(m.scripts[c.Script], "\n") {
		if p, ok := strings.CutPrefix(strings.TrimSpace(line), "touch "); ok {
			m.files[p] = true
		}
	}
	return wrunbook.Output{Output: []byte("ran " + c.Script + "\n")}
}

const e2eHostFile = `[[step]]
name = "caddy"
check = "test -f /etc/caddy/Caddyfile"
apply = ".syre/host/caddy.sh"

[[step]]
name = "firewall"
check = "test -f /etc/ufw/enabled"
apply = ".syre/host/firewall.sh"
privileged = true
`

var e2eHostScripts = map[string]string{
	".syre/host/caddy.sh":    "touch /etc/caddy/Caddyfile\n",
	".syre/host/firewall.sh": "touch /etc/ufw/enabled\n",
}

// answerRunbook answers w's runbook.apply with the real applier over host, reporting
// steps and the result like syred.
func answerRunbook(t *testing.T, w *fakeWorker, host *memHost) protocol.RunbookApply {
	t.Helper()
	ap, err := protocol.DecodePayload[protocol.RunbookApply](w.expect(protocol.MsgRunbookApply, 5*time.Second))
	if err != nil {
		t.Fatal(err)
	}
	res := wrunbook.Apply(context.Background(), host, ap.Steps, ap.Scripts, func(s protocol.RunbookStepReport) {
		s.ApplicationID = ap.ApplicationID
		w.send(protocol.MsgRunbookStep, s)
	})
	res.ApplicationID = ap.ApplicationID
	w.send(protocol.MsgRunbookResult, res)
	return ap
}

func waitApplication(t *testing.T, cs *chatServer, sid string, state runbook.State) runbook.Application {
	t.Helper()
	var a runbook.Application
	waitFor(t, 5*time.Second, "application "+sid+" "+string(state), func() bool {
		flushEvents(t, cs.testHub)
		a, _ = cs.h.mods.runbooks.Application(context.Background(), sid)
		return a.State == state
	})
	return a
}

// TestRunbookEndToEnd: a runbook landed on the default branch is recorded from the
// pipeline run that read it at the commit, proven on a guest by a machine that can make
// one, waits for a person (privileged), applies on staging after one approval with the
// real applier over the link, then the Orchestrator asks for it in production, where it
// waits again (a grant is per environment), and a person approves.
func TestRunbookEndToEnd(t *testing.T) {
	t.Parallel()
	cs := newChatServerLogging(t, &lockedBuffer{})
	ctx := context.Background()
	browser := cs.dialBrowser(t)

	ubuntu := func(info protocol.WorkerInfo, backends ...string) protocol.WorkerInfo {
		f := testMachineFacts()
		f.OSID, f.OSVersion, f.ProofBackends = "ubuntu", "24.04", backends
		info.Facts = f
		return info
	}
	devInfo := ubuntu(testWorkerInfo("w-dev", "dev"), "podman")
	devInfo.Facts.Checkouts = []protocol.ReportedCheckout{{Path: "/src/api", RemoteURL: pipelineTestRemote}}
	dev := cs.connectWorker(t, devInfo, nil, "w-dev")
	stage := cs.connectWorker(t, ubuntu(testWorkerInfo("w-stage", "stage")), nil, "w-stage")
	prod := cs.connectWorker(t, ubuntu(testWorkerInfo("w-prod", "prod")), nil, "w-prod")
	for id, pol := range map[string]string{
		"w-stage": `{"role":"dedicated","allowed_work":["deploy"]}`,
		"w-prod":  `{"role":"serving"}`,
	} {
		if err := cs.st.SetWorkerPolicy(ctx, id, pol); err != nil {
			t.Fatal(err)
		}
	}
	f := newPipelineFixture(t, cs.st, "w-dev")
	api := func(method, path string, body any, want int) []byte {
		t.Helper()
		code, raw := cs.api(t, method, path, body)
		if code != want {
			t.Fatalf("%s %s: %d %s", method, path, code, raw)
		}
		return raw
	}
	var staging, production deploy.EnvironmentView
	_ = json.Unmarshal(api(http.MethodPost, "/api/projects/"+f.proj.SID+"/environments", map[string]any{"name": "staging", "kind": "staging"}, http.StatusCreated), &staging)
	_ = json.Unmarshal(api(http.MethodPost, "/api/projects/"+f.proj.SID+"/environments", map[string]any{"name": "production", "kind": "production"}, http.StatusCreated), &production)
	api(http.MethodPost, "/api/environments/"+staging.SID+"/targets", map[string]any{"machine": "stage"}, http.StatusOK)
	api(http.MethodPost, "/api/environments/"+production.SID+"/targets", map[string]any{"machine": "prod"}, http.StatusOK)

	// No runbook yet.
	api(http.MethodPost, "/api/projects/"+f.proj.SID+"/runbooks/api/apply", map[string]any{"environment": "staging"}, http.StatusBadRequest)

	// A pipeline run on the default branch reads the runbook at its commit and sends it
	// with its result.
	api(http.MethodPost, "/api/projects/"+f.proj.SID+"/repos/api/pipeline-runs", map[string]any{"ref": "main"}, http.StatusCreated)
	run, err := protocol.DecodePayload[protocol.PipelineRun](dev.expect(protocol.MsgPipelineRun, 5*time.Second))
	if err != nil {
		t.Fatal(err)
	}
	const sha = "7777aaaa2222bbbb3333cccc4444dddd5555eeee"
	now := time.Now().UTC()
	dev.send(protocol.MsgPipelineResult, protocol.PipelineResult{RunID: run.RunID, SHA: sha, State: protocol.PipelinePassed,
		Steps:    []protocol.PipelineStepReport{{RunID: run.RunID, SHA: sha, Name: "lint", Run: "sh -n .syre/host/*.sh", State: protocol.StepPassed}},
		HostFile: e2eHostFile, HostScripts: e2eHostScripts, StartedAt: now, FinishedAt: now})
	var books []runbook.RunbookView
	waitFor(t, 5*time.Second, "the revision", func() bool {
		flushEvents(t, cs.testHub)
		_ = json.Unmarshal(api(http.MethodGet, "/api/projects/"+f.proj.SID+"/runbooks", nil, http.StatusOK), &books)
		return len(books) == 1
	})
	if rev := books[0].Revision; rev.SHA != sha || !rev.Privileged || len(rev.Steps) != 2 || rev.Problem != "" {
		t.Fatalf("revision = %+v", rev)
	}

	// A person asks for it in staging: it is proven first, on dev (a machine with a guest
	// backend), as pipeline work.
	var app runbook.ApplicationView
	_ = json.Unmarshal(api(http.MethodPost, "/api/projects/"+f.proj.SID+"/runbooks/api/apply", map[string]any{"environment": "staging"}, http.StatusCreated), &app)
	if app.State != runbook.StateProving || app.Requester != "local" || app.Targets[0].Image != "docker.io/library/ubuntu:24.04" {
		t.Fatalf("application = %+v", app)
	}
	prove, err := protocol.DecodePayload[protocol.RunbookProve](dev.expect(protocol.MsgRunbookProve, 5*time.Second))
	if err != nil || prove.Image != "docker.io/library/ubuntu:24.04" || len(prove.Scripts) != 2 {
		t.Fatalf("prove = %+v %v", prove, err)
	}
	guest := newMemHost()
	first := wrunbook.Apply(ctx, guest, prove.Steps, prove.Scripts, nil)
	second := wrunbook.Apply(ctx, guest, prove.Steps, prove.Scripts, nil)
	dev.send(protocol.MsgRunbookProof, protocol.RunbookProof{ProofID: prove.ProofID, State: protocol.ProofPassed, Backend: "podman",
		First: first.Steps, Second: second.Steps})
	waitApplication(t, cs, app.SID, runbook.StateAwaitingApproval)
	// Browsers hear of it (fleet.update kind runbook).
	expectWhere(t, browser, protocol.MsgFleetUpdate, 3*time.Second, func(env protocol.Envelope) bool {
		p, _ := protocol.DecodePayload[protocol.FleetUpdatePayload](env)
		return p.Kind == protocol.FleetKindRunbook && strings.Contains(string(env.Payload), `"state":"awaiting_approval"`) &&
			strings.Contains(string(env.Payload), app.SID)
	})

	// The approval card: why, the proof (both passes), every script whole (a first apply).
	var card runbook.Card
	if err := json.Unmarshal(api(http.MethodGet, "/api/runbook-applications/"+app.SID+"/card", nil, http.StatusOK), &card); err != nil {
		t.Fatal(err)
	}
	if len(card.Reasons) != 1 || card.Reasons[0] != runbook.ReasonPrivileged || len(card.Files) != 3 || card.Against != nil ||
		len(card.Application.Proofs) != 1 || card.Application.Proofs[0].State != protocol.ProofPassed || len(card.Application.Proofs[0].Second) != 2 {
		t.Fatalf("card = %+v", card)
	}
	var pending []runbook.ApplicationView
	_ = json.Unmarshal(api(http.MethodGet, "/api/runbook-applications?state=awaiting_approval&project="+f.proj.SID, nil, http.StatusOK), &pending)
	if len(pending) != 1 || pending[0].SID != app.SID || pending[0].Environment != "staging" || pending[0].Repo != "api" {
		t.Fatalf("awaiting = %+v", pending)
	}

	// The Orchestrator sees it and cannot approve it.
	direct, remote := schedSessions(t, cs)
	if _, _, dErr, rErr := callBoth(t, direct, remote, "manage_work", map[string]any{"action": "approve", "items": []any{map[string]any{"id": app.SID}}}); !dErr || !rErr {
		t.Fatal("manage_work approved a runbook")
	}
	insp, _, _, _ := callBoth(t, direct, remote, "inspect", map[string]any{"kind": "runbook", "target": "Factory"})
	for _, want := range []string{"api@7777aaaa2222 2 steps (privileged)", "proofs ubuntu:24.04 passed", "staging " + app.SID + " awaiting_approval"} {
		if !strings.Contains(insp, want) {
			t.Fatalf("inspect runbook lacks %q:\n%s", want, insp)
		}
	}
	tokenbudgettest.Assert(t, "inspect_runbook_project", insp, tokenbudget.Digest)

	// A person approves: staging's syred applies it (the real applier over the link).
	stageHost := newMemHost()
	api(http.MethodPost, "/api/runbook-applications/"+app.SID+"/approve", nil, http.StatusOK)
	ap := answerRunbook(t, stage, stageHost)
	if ap.SHA != sha || ap.Repo != "api" || ap.Project != "Factory" {
		t.Fatalf("apply = %+v", ap)
	}
	done := waitApplication(t, cs, app.SID, runbook.StateSucceeded)
	if done.Approver != "local" || done.Targets[0].State != runbook.TargetSucceeded || len(done.Targets[0].Steps) != 2 ||
		done.Targets[0].Steps[1].Outcome != protocol.RunbookStepApplied {
		t.Fatalf("applied = %+v", done)
	}
	if len(stageHost.root) != 1 || stageHost.root[0] != ".syre/host/firewall.sh" {
		t.Fatalf("privileged scripts = %v", stageHost.root)
	}
	insp, _, _, _ = callBoth(t, direct, remote, "inspect", map[string]any{"kind": "runbook", "target": app.SID})
	if !strings.Contains(insp, "stage succeeded: caddy applied, firewall applied") {
		t.Fatalf("inspect application:\n%s", insp)
	}
	tokenbudgettest.Assert(t, "inspect_runbook_application", insp, tokenbudget.Digest)

	// The Orchestrator asks for it in production: the proof stands, the grant does not
	// carry over (and production requires approval anyway).
	out, _, dErr, rErr := callBoth(t, direct, remote, "manage_work", map[string]any{"action": "apply_runbook",
		"items": []any{map[string]any{"project": "Factory", "repo": "api", "id": "production"}}})
	if dErr || rErr || !strings.Contains(out, "awaiting_approval") || !strings.Contains(out, "you cannot approve it") {
		t.Fatalf("apply_runbook: %s", out)
	}
	prods, _ := cs.h.mods.runbooks.Applications(ctx, runbook.ApplicationFilter{EnvironmentID: production.ID})
	if len(prods) != 1 || prods[0].Requester != runbook.RequesterOrchestrator {
		t.Fatalf("production applications (asked twice, one live) = %+v", prods)
	}
	pa := prods[0]
	if len(pa.Reasons) != 2 {
		t.Fatalf("production reasons = %v", pa.Reasons)
	}
	if dev.drain(protocol.MsgRunbookProve, 200*time.Millisecond) != nil {
		t.Fatal("proven again")
	}
	api(http.MethodPost, "/api/runbook-applications/"+pa.SID+"/approve", nil, http.StatusOK)
	answerRunbook(t, prod, newMemHost())
	waitApplication(t, cs, pa.SID, runbook.StateSucceeded)
}

// TestRunbookApprovalRefusesMCPCredentials: MCP credentials never reach the routes that
// decide a runbook (nor ask for one, as every runbook route is a person's).
func TestRunbookApprovalRefusesMCPCredentials(t *testing.T) {
	t.Parallel()
	_, base := newAuthTestServer(t)
	tok := mintMCPCredential(t, base, testRecoveryKey)
	for _, path := range []string{"/api/runbook-applications/apabcde/approve", "/api/runbook-applications/apabcde/deny",
		"/api/projects/Factory/runbooks/api/apply"} {
		if resp, raw := call(t, http.MethodPost, base+path, tok, nil, `{}`, nil); resp.StatusCode != http.StatusForbidden {
			t.Fatalf("MCP credential on %s: %d %s, want 403", path, resp.StatusCode, raw)
		}
	}
	if resp, raw := call(t, http.MethodPost, base+"/api/runbook-applications/apabcde/approve", testRecoveryKey, nil, `{}`, nil); resp.StatusCode != http.StatusNotFound {
		t.Fatalf("a person approving an unknown application: %d %s", resp.StatusCode, raw)
	}
}
