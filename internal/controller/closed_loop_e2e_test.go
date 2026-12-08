package controller

import (
	"bytes"
	"context"
	"encoding/json/v2"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/BryanSant/syre/internal/blob"
	"github.com/BryanSant/syre/internal/decision"
	"github.com/BryanSant/syre/internal/deploy"
	"github.com/BryanSant/syre/internal/incident"
	"github.com/BryanSant/syre/internal/pipeline"
	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/store"
)

// m1Pipeline is the closed loop's .syre/pipeline.toml: one release step that builds the
// service's binary (no gate step: the issue gate has nothing to run).
const m1Pipeline = `[[step]]
name = "build"
run = "make dist"
release = true
artifacts = ["dist/api-linux-amd64"]
`

// newM1Origin is a bare git repository whose main carries the pipeline and deploy
// files: the closed loop's one repo, which the real syred clones, merges into and pushes.
func newM1Origin(t *testing.T) string {
	t.Helper()
	work := filepath.Join(t.TempDir(), "api-work")
	initTestGitRepo(t, work, "main")
	if err := os.MkdirAll(filepath.Join(work, ".syre"), 0o755); err != nil {
		t.Fatal(err)
	}
	for name, text := range map[string]string{"pipeline.toml": m1Pipeline, "deploy.toml": deployTestFile} {
		if err := os.WriteFile(filepath.Join(work, ".syre", name), []byte(text), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	origin := filepath.Join(t.TempDir(), "api-origin.git")
	for _, args := range [][]string{{"-C", work, "add", ".syre"}, {"-C", work, "commit", "-q", "-m", "pipeline and deploy files"},
		{"clone", "-q", "--bare", work, origin}} {
		if out, err := exec.Command("git", args...).CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	return origin
}

// gitOut runs git in dir and returns its trimmed output.
func gitOut(t *testing.T, dir string, args ...string) string {
	t.Helper()
	out, err := exec.Command("git", append([]string{"-C", dir}, args...)...).CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

// The M1 exit criterion as a script (docs/design/factory.md, "Try the loop"; plan F4
// Exit): a real syred with the mock agent works the issues; fake machines build, run
// staging (a dedicated machine) and production (a serving machine). The loop:
//
//	issue → mock agent commits → a person approves Review (REST) → merged and pushed →
//	pipeline run passes with the artifact → release → staging by itself → production
//	approval card → a person approves → live;
//	a broken release goes out → its check fails in staging → rolled back → incident →
//	exactly one bug issue → Autopilot (which had finished) takes it → the mock agent's
//	fix → Review (a person approves) → merged → pipeline → release → staging →
//	production approval → live → checks green → the incident resolves with a note on
//	the issue.
//
// Every Review and deploy approval leaves a decision-timing row.
func TestClosedLoopM1(t *testing.T) {
	t.Parallel()
	logs := &lockedBuffer{}
	cs := newChatServerLogging(t, logs)
	ctx := context.Background()

	origin := newM1Origin(t)
	_, stopDaemon := startIssueTestDaemon(t, cs, t.TempDir())
	defer stopDaemon()
	build := cs.connectWorker(t, testWorkerInfo("w-build", "builder"), nil, "w-build")
	stage := cs.connectWorker(t, testWorkerInfo("w-stage", "stage"), nil, "w-stage")
	prod := cs.connectWorker(t, testWorkerInfo("w-prod", "prod"), nil, "w-prod")
	for id, pol := range map[string]string{
		"worker-issue-e2e": `{"role":"dedicated","allowed_work":["chat","task","issue"]}`,
		"w-build":          `{"role":"dedicated","allowed_work":["pipeline"]}`,
		"w-stage":          `{"role":"dedicated","allowed_work":["deploy"]}`,
		"w-prod":           `{"role":"serving"}`,
	} {
		if err := cs.st.SetWorkerPolicy(ctx, id, pol); err != nil {
			t.Fatal(err)
		}
	}
	stageD, prodD := newFakeDeployer(t, stage), newFakeDeployer(t, prod)
	if err := cs.st.SetSettings(ctx, map[string]string{"default_agent": "mock"}); err != nil {
		t.Fatal(err)
	}
	if err := cs.st.CreateProject(ctx, store.Project{Name: "Factory", Autopilot: true}); err != nil {
		t.Fatal(err)
	}
	proj, err := cs.h.resolveProject(ctx, "Factory")
	if err != nil {
		t.Fatal(err)
	}
	if err := cs.st.CreateRepo(ctx, store.Repo{ProjectIDs: []string{proj.ID}, Name: "api", RemoteURL: origin, DefaultBranch: "main",
		DeliveryMode: store.DeliveryModeDirect}); err != nil {
		t.Fatal(err)
	}
	repos, _ := cs.st.ListRepos(ctx, proj.ID)
	repo := repos[0]

	rest := func(method, path string, body any, want int) []byte {
		t.Helper()
		code, raw := cs.api(t, method, path, body)
		if code != want {
			t.Fatalf("%s %s: %d %s", method, path, code, raw)
		}
		return raw
	}
	var staging, production deploy.EnvironmentView
	_ = json.Unmarshal(rest(http.MethodPost, "/api/projects/"+proj.SID+"/environments", map[string]any{"name": "staging", "kind": "staging"}, http.StatusCreated), &staging)
	_ = json.Unmarshal(rest(http.MethodPost, "/api/projects/"+proj.SID+"/environments", map[string]any{"name": "production", "kind": "production"}, http.StatusCreated), &production)
	rest(http.MethodPost, "/api/environments/"+staging.SID+"/targets", map[string]any{"machine": "stage"}, http.StatusOK)
	rest(http.MethodPost, "/api/environments/"+production.SID+"/targets", map[string]any{"machine": "prod"}, http.StatusOK)
	rest(http.MethodPut, "/api/environments/"+staging.SID+"/secret-sets/api", map[string]any{"values": map[string]string{"DB_PASSWORD": stagingSecret}}, http.StatusOK)
	rest(http.MethodPut, "/api/environments/"+production.SID+"/secret-sets/api", map[string]any{"values": map[string]string{"DB_PASSWORD": productionSecret}}, http.StatusOK)

	// reviewAndMerge waits for the mock agent to bring the issue to Review, approves it as
	// a person over REST, and waits for the merge to land on origin's main. It returns
	// the merge commit.
	reviewAndMerge := func(issueID string) string {
		t.Helper()
		cs.h.kickScheduler()
		waitFor(t, 60*time.Second, "issue "+issueID+" in review", func() bool {
			tk, err := cs.st.GetIssue(ctx, issueID)
			return err == nil && tk.Status == store.IssueStatusReview
		})
		tasks, err := cs.st.ListTasksByIssue(ctx, issueID)
		if err != nil || len(tasks) == 0 {
			t.Fatalf("tasks of %s: %+v %v", issueID, tasks, err)
		}
		var res ReviewResult
		if err := json.Unmarshal(rest(http.MethodPost, "/api/tasks/"+tasks[0].ID+"/review", map[string]any{"decision": "approved"}, http.StatusOK), &res); err != nil {
			t.Fatal(err)
		}
		if res.Review.DeliveryStatus != store.DeliveryStatusDelivered || res.Review.MergeSHA == "" {
			t.Fatalf("delivery of %s: %+v; task: dir %q workdir %q branch %q checkouts %+v", issueID, res.Review, tasks[0].EffectiveDir, tasks[0].Workdir, tasks[0].Branch, tasks[0].Checkouts)
		}
		head := gitOut(t, origin, "rev-parse", "main")
		if !strings.HasPrefix(head, res.Review.MergeSHA) && head != res.Review.MergeSHA {
			t.Fatalf("origin main is %s, the merge %s", head, res.Review.MergeSHA)
		}
		return head
	}
	// passMergedRun answers the pipeline run of sha on the builder like syred: the
	// release step's binary over the link, and the commit's own deploy file.
	passMergedRun := func(sha string, binary []byte) pipeline.Run {
		t.Helper()
		return passRunWith(t, cs, build, sha, binary, gitOut(t, origin, "show", sha+":.syre/deploy.toml")+"\n")
	}
	// deployedTo waits for env's latest deploy to succeed with rel's commit.
	deployedTo := func(envID, sha string) (deploy.Deploy, deploy.Release) {
		t.Helper()
		var d deploy.Deploy
		var rel deploy.Release
		waitFor(t, 20*time.Second, "a deploy of "+sha[:12], func() bool {
			flushEvents(t, cs.testHub)
			ds, _ := cs.h.mods.deploys.Deploys(ctx, deploy.DeployFilter{EnvironmentID: envID, Limit: 1})
			if len(ds) != 1 || ds[0].State != protocol.DeploySucceeded {
				return false
			}
			r, err := cs.h.mods.deploys.Release(ctx, ds[0].ReleaseID)
			if err != nil || r.Repos[0].SHA != sha {
				return false
			}
			d, rel = ds[0], r
			return true
		})
		return d, rel
	}
	// approveProduction approves production's deploy of rel as a person.
	approveProduction := func(rel deploy.Release) deploy.Deploy {
		t.Helper()
		var card deploy.DeployView
		waitFor(t, 20*time.Second, "production's approval card for "+rel.SID, func() bool {
			flushEvents(t, cs.testHub)
			var cards []deploy.DeployView
			if json.Unmarshal(rest(http.MethodGet, "/api/deploys?state=awaiting_approval&project=Factory", nil, http.StatusOK), &cards) != nil {
				return false
			}
			for _, c := range cards {
				if c.EnvironmentID == production.ID && c.ReleaseID == rel.ID {
					card = c
					return true
				}
			}
			return false
		})
		rest(http.MethodPost, "/api/deploys/"+card.SID+"/approve", map[string]any{}, http.StatusOK)
		d, _ := deployedTo(production.ID, rel.Repos[0].SHA)
		if d.ID != card.ID || d.Approver != "local" {
			t.Fatalf("production deploy %+v, card %s", d, card.SID)
		}
		return d
	}
	newIssue := func(title string) store.Issue {
		t.Helper()
		tk, err := cs.st.CreateIssue(ctx, store.Issue{ProjectID: proj.ID, Kind: store.IssueKindFeature, Title: title,
			Status: store.IssueStatusReady, Hints: store.IssueHints{Agent: "mock"}})
		if err != nil {
			t.Fatal(err)
		}
		if err := cs.st.PutIssueRepoBinding(ctx, store.IssueRepoBinding{IssueID: tk.ID, RepoID: repo.ID}); err != nil {
			t.Fatal(err)
		}
		return tk
	}

	// 1. The first change: worked, reviewed, merged, built, released, in staging by
	// itself, in production after one approval.
	iss1 := newIssue("Serve the api (mock_commit_change)")
	sha1 := reviewAndMerge(iss1.ID)
	passMergedRun(sha1, bytes.Repeat([]byte("\x7fELF api v1 "), 1000))
	_, rel1 := deployedTo(staging.ID, sha1)
	approveProduction(rel1)
	if a := prodD.applied(); len(a) != 1 || a[0].ReleaseSID != rel1.SID || a[0].Services[0].Secrets["DB_PASSWORD"] != productionSecret {
		t.Fatalf("production applies %+v", a)
	}

	// 2. A broken change goes out: it passes its health gate in staging, then its check
	// fails there inside the deploy's watch window.
	waitFor(t, 10*time.Second, "Autopilot finished with the board", func() bool { return cs.h.isProjectAutopilotFinished(proj.ID) })
	if _, err := cs.h.SetProjectAutopilot(ctx, proj.ID, true); err != nil {
		t.Fatal(err)
	}
	iss2 := newIssue("Cache the api's answers (mock_commit_change)")
	sha2 := reviewAndMerge(iss2.ID)
	passMergedRun(sha2, bytes.Repeat([]byte("\x7fELF api v2 broken "), 1000))
	d2, rel2 := deployedTo(staging.ID, sha2)
	waitFor(t, 10*time.Second, "Autopilot finished again", func() bool { return cs.h.isProjectAutopilotFinished(proj.ID) })
	checkState(stage, rel2, protocol.CheckFailing, time.Now())

	// Rolled back first (no approval), then exactly one bug issue; production's waiting
	// promotion of the broken release is canceled.
	inc := waitIncident(t, cs, "the incident filed its issue", func(i incident.Incident) bool { return i.IssueID != "" })
	if inc.RolledBackID != d2.ID || inc.RepoID != repo.ID {
		t.Fatalf("incident %+v", inc)
	}
	rb, _ := deployedTo(staging.ID, sha1)
	if rb.ID != inc.RollbackID || rb.Trigger != deploy.TriggerRollback || rb.Approver != "" {
		t.Fatalf("rollback %+v", rb)
	}
	if waiting, _ := cs.h.mods.deploys.Deploys(ctx, deploy.DeployFilter{EnvironmentID: production.ID, ReleaseID: rel2.ID}); len(waiting) != 1 ||
		waiting[0].State != protocol.DeployCanceled {
		t.Fatalf("production's deploys of the broken release %+v", waiting)
	}
	bugs := incidentIssues(t, cs, proj.ID)
	if len(bugs) != 1 || bugs[0].ID != inc.IssueID {
		t.Fatalf("incident issues %+v", bugs)
	}
	bug := bugs[0]

	// 3. Autopilot, which had finished, takes the bug; the mock agent fixes it; a person
	// approves the fix; it is merged (the merge names the issue), built and released.
	waitFor(t, 10*time.Second, "Autopilot playing again for the bug", func() bool {
		flushEvents(t, cs.testHub)
		st, err := cs.h.ProjectAutopilotState(ctx, proj.ID)
		return err == nil && st.Play
	})
	sha3 := reviewAndMerge(bug.ID)
	if !strings.Contains(gitOut(t, origin, "show", "--stat", sha3), "change_"+strings.ToLower(bug.SID)+".txt") &&
		!strings.Contains(gitOut(t, origin, "log", "--stat", "-3", sha3), "change_"+strings.ToLower(bug.SID)+".txt") {
		t.Fatalf("the fix commit lacks the mock agent's change:\n%s", gitOut(t, origin, "log", "--stat", "-3", sha3))
	}
	waitFor(t, 10*time.Second, "the fix recorded on the incident", func() bool {
		flushEvents(t, cs.testHub)
		fx, _ := cs.h.mods.incidents.Fixes(ctx, inc.ID)
		return len(fx) == 1 && fx[0].SHA == sha3
	})
	passMergedRun(sha3, bytes.Repeat([]byte("\x7fELF api v3 fixed "), 1000))
	_, rel3 := deployedTo(staging.ID, sha3)
	approveProduction(rel3)
	if a := prodD.applied(); len(a) != 2 || a[1].ReleaseSID != rel3.SID || a[1].Previous == nil || a[1].Previous.ReleaseSID != rel1.SID {
		t.Fatalf("production applies %+v", a)
	}
	if a := stageD.applied(); len(a) != 4 {
		t.Fatalf("staging applies %d, want 4 (v1, v2, the rollback to v1, v3)", len(a))
	}

	// 4. Its checks are green: the incident resolves, with a note on the issue, which
	// Syre does not close.
	green := time.Now()
	checkState(stage, rel3, protocol.CheckOK, green)
	waitIncident(t, cs, "green", func(i incident.Incident) bool { return i.GreenSince != nil })
	cs.h.mods.incidents.Sweep(ctx, green.Add(time.Second))
	inc = waitIncident(t, cs, "resolved", func(i incident.Incident) bool { return i.State == incident.StateResolved })
	waitFor(t, 5*time.Second, "the resolution's note on the issue", func() bool {
		flushEvents(t, cs.testHub)
		cms, _ := cs.st.ListIssueComments(ctx, inc.IssueID)
		return slices.ContainsFunc(cms, func(c store.IssueComment) bool { return strings.Contains(c.Body, "Incident "+inc.SID+" resolved") })
	})
	if n := len(incidentIssues(t, cs, proj.ID)); n != 1 {
		t.Fatalf("incident issues %d, want exactly one", n)
	}
	if cur, _ := cs.h.mods.deploys.CurrentRelease(ctx, production.ID); cur != rel3.ID {
		t.Fatalf("production runs %s, want the fix %s", cur, rel3.SID)
	}

	// The decision timing: three Reviews and two production approvals, each first looks
	// that approved.
	rds, err := cs.st.ListReviewDecisions(ctx, store.ReviewDecisionFilter{ProjectID: proj.ID})
	if err != nil || len(rds) != 3 {
		t.Fatalf("review decisions %+v %v", rds, err)
	}
	for _, d := range rds {
		if d.Decision != store.ReviewApproved || d.Round != 1 || d.DecidedBy == "" || d.IssueID == "" || d.AvailableAt.After(d.DecidedAt) {
			t.Fatalf("review decision %+v", d)
		}
	}
	dds, err := cs.h.mods.deploys.Decisions(ctx, deploy.DecisionFilter{ProjectID: proj.ID})
	if err != nil || len(dds) != 2 || dds[0].Verdict != deploy.VerdictApproved || dds[0].EnvironmentKind != deploy.KindProduction {
		t.Fatalf("deploy decisions %+v %v", dds, err)
	}
	for path, want := range map[string]decision.Summary{
		"/api/review-decisions?project=Factory": {Decisions: 3, Approved: 3, FirstLooks: 3, ApprovedFirstLook: 3},
		"/api/deploy-decisions?project=Factory": {Decisions: 2, Approved: 2, FirstLooks: 2, ApprovedFirstLook: 2},
	} {
		var got decision.Summary
		if err := json.Unmarshal(rest(http.MethodGet, path, nil, http.StatusOK), &got); err != nil {
			t.Fatal(err)
		}
		got.Since, got.MedianSeconds = time.Time{}, 0
		if got != want {
			t.Fatalf("%s: %+v, want %+v", path, got, want)
		}
	}

	// No secret value reached the issues or their comments.
	all, _ := cs.st.ListIssues(ctx, store.IssueFilter{ProjectID: proj.ID, Limit: 100})
	for _, tk := range all {
		cms, _ := cs.st.ListIssueComments(ctx, tk.ID)
		text := tk.Title + tk.Body
		for _, c := range cms {
			text += c.Body
		}
		if strings.Contains(text, stagingSecret) || strings.Contains(text, productionSecret) {
			t.Fatalf("a secret value reached issue %s", tk.SID)
		}
	}
	if got := stageD.bytesOf(string(blob.DigestOf(bytes.Repeat([]byte("\x7fELF api v3 fixed "), 1000)))); len(got) == 0 {
		t.Fatal("staging never fetched the fix's binary")
	}
}
