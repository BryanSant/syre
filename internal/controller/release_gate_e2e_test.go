package controller

import (
	"bytes"
	"context"
	"encoding/json/v2"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/BryanSant/syre/internal/deploy"
	"github.com/BryanSant/syre/internal/forge"
	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/worker/digest"
)

// The release gate on external CI (docs/design/factory.md, "External CI"): a repo whose
// gate requires its commit's external checks is released only once the forge says they
// passed, alongside the passed pipeline run that built its artifact. Running and failed
// checks hold the head, with why (and the failed job's digest), over REST; the gate asks
// again and the release then reaches staging by itself.
func TestReleaseGateOnExternalChecksEndToEnd(t *testing.T) {
	t.Parallel()
	cs := newChatServer(t)
	ctx := context.Background()
	devInfo := testWorkerInfo("w-dev", "dev")
	devInfo.Facts = &protocol.MachineFacts{OSName: "linux", CPUCores: 16, RAMTotalMB: 65536,
		Checkouts: []protocol.ReportedCheckout{{Path: "/src/api", RemoteURL: "example.com/acme/api"}}}
	dev := cs.connectWorker(t, devInfo, nil, "w-dev")
	build := cs.connectWorker(t, testWorkerInfo("w-build", "builder"), nil, "w-build")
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
	const sha = "7777aaaa2222bbbb3333cccc4444dddd5555eeee"
	var devRuns atomic.Int32
	stop := answerMerges(dev, sha, &devRuns)
	defer stop()
	ff := &fakeForge{}
	cs.h.SetForge(ff)

	api := func(method, path string, body any, want int) []byte {
		t.Helper()
		code, raw := cs.api(t, method, path, body)
		if code != want {
			t.Fatalf("%s %s: %d %s", method, path, code, raw)
		}
		return raw
	}
	var staging deploy.EnvironmentView
	_ = json.Unmarshal(api(http.MethodPost, "/api/projects/"+f.proj.SID+"/environments", map[string]any{"name": "staging", "kind": "staging"}, http.StatusCreated), &staging)
	api(http.MethodPost, "/api/environments/"+staging.SID+"/targets", map[string]any{"machine": "stage"}, http.StatusOK)
	api(http.MethodPut, "/api/environments/"+staging.SID+"/secret-sets/api", map[string]any{"values": map[string]string{"DB_PASSWORD": "pw"}}, http.StatusOK)
	api(http.MethodPut, "/api/projects/"+f.proj.SID+"/repos/api/release-gate", map[string]any{}, http.StatusBadRequest)
	var gate deploy.ReleaseGate
	_ = json.Unmarshal(api(http.MethodPut, "/api/projects/"+f.proj.SID+"/repos/api/release-gate", map[string]any{"external_checks": true}, http.StatusOK), &gate)
	if !gate.ExternalChecks || gate.RepoID != f.repo.ID || gate.UpdatedBy == "" {
		t.Fatalf("gate %+v", gate)
	}

	// The merge's run passes while the external CI still runs: no release.
	ff.setChecks(sha, forge.CommitStatus{State: forge.ChecksPending, Checks: []forge.Check{
		{Name: "ci/test", State: forge.ChecksPending, URL: "https://ci.example/runs/1"}, {Name: "lint", State: forge.ChecksPassed}}})
	if code, raw := cs.api(t, http.MethodPost, "/api/tasks/"+f.task.ID+"/review", map[string]any{"decision": "approved"}); code != http.StatusOK {
		t.Fatalf("approve review: %d %s", code, raw)
	}
	passRun(t, cs, build, sha, bytes.Repeat([]byte("\x7fELF api "), 1000))
	flushEvents(t, cs.testHub)
	gates := func() (out struct {
		Gates []deploy.ReleaseGate `json:"gates"`
		Heads []deploy.Head        `json:"heads"`
	}) {
		t.Helper()
		if err := json.Unmarshal(api(http.MethodGet, "/api/projects/"+f.proj.SID+"/release-gates", nil, http.StatusOK), &out); err != nil {
			t.Fatal(err)
		}
		return out
	}
	g := gates()
	if len(g.Gates) != 1 || g.Gates[0].Repo != "api" || len(g.Heads) != 1 || g.Heads[0].External.State != deploy.ExternalPending ||
		g.Heads[0].Problem != "waiting for external checks on 7777aaaa2222: 1 of 2 checks running: ci/test" {
		t.Fatalf("gated head: %+v", g)
	}
	if rels, _ := cs.h.mods.deploys.Releases(ctx, f.proj.ID, 0); len(rels) != 0 {
		t.Fatalf("released while the external CI ran: %+v", rels)
	}

	// It fails: the head says so, with the failed job's digest; so does the commit's
	// checks route.
	failure := &forge.CheckFailure{Job: "ci/test", URL: "https://ci.example/runs/1", Digest: digest.Build(digest.Input{
		TaskStatus: protocol.TaskStatusFailed, FailureCategory: protocol.ErrKindVerify, Summary: "GitHub Actions job ci/test failed on 7777aaaa2222.",
		Output: []byte("--- FAIL: TestRefresh (0.1s)\nFAIL\n")})}
	ff.setChecks(sha, forge.CommitStatus{State: forge.ChecksFailed, Checks: []forge.Check{{Name: "ci/test", State: forge.ChecksFailed}}, Failure: failure})
	if err := cs.h.mods.deploys.RecheckExternal(ctx); err != nil {
		t.Fatal(err)
	}
	if h := gates().Heads[0]; h.External.State != deploy.ExternalFailed || !strings.Contains(h.External.Digest, "TestRefresh") ||
		h.Problem != "external checks failed on 7777aaaa2222: failed: ci/test" {
		t.Fatalf("failed head: %+v", h)
	}
	var view commitChecksView
	if err := json.Unmarshal(api(http.MethodGet, "/api/projects/"+f.proj.SID+"/repos/api/commits/"+sha+"/checks", nil, http.StatusOK), &view); err != nil {
		t.Fatal(err)
	}
	if view.State != forge.ChecksFailed || !strings.Contains(view.DigestText, "TestRefresh") || view.Failure == nil {
		t.Fatalf("commit checks view %+v", view)
	}
	api(http.MethodGet, "/api/projects/"+f.proj.SID+"/repos/api/commits/not-a-sha/checks", nil, http.StatusBadRequest)

	// A re-run passes: the gate asks again, the release is built and reaches staging.
	ff.setChecks(sha, forge.CommitStatus{State: forge.ChecksPassed, Checks: []forge.Check{{Name: "ci/test", State: forge.ChecksPassed}, {Name: "lint", State: forge.ChecksPassed}}})
	if err := cs.h.mods.deploys.RecheckExternal(ctx); err != nil {
		t.Fatal(err)
	}
	d := waitDeploy(t, cs, staging.ID, protocol.DeploySucceeded)
	rels, _ := cs.h.mods.deploys.Releases(ctx, f.proj.ID, 0)
	if len(rels) != 1 || rels[0].Repos[0].External != deploy.ExternalPassed || d.ReleaseID != rels[0].ID || len(stageD.applied()) != 1 {
		t.Fatalf("release %+v, deploy %+v", rels, d)
	}
	if h := gates().Heads[0]; h.Problem != "" || h.External.State != deploy.ExternalPassed || h.External.Summary != "2 checks passed" {
		t.Fatalf("released head %+v", h)
	}
}
