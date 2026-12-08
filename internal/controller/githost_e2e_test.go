package controller

import (
	"context"
	"encoding/json/v2"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/BryanSant/syre/internal/config"
	"github.com/BryanSant/syre/internal/githost"
	"github.com/BryanSant/syre/internal/gitutil"
	"github.com/BryanSant/syre/internal/hubapi"
	"github.com/BryanSant/syre/internal/pipeline"
	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/store"
	"github.com/BryanSant/syre/internal/worker/drivers"
)

// hostedPipeline is the hosted repo's .syre/pipeline.toml: one release step every shell
// can run (sh, Git Bash).
const hostedPipeline = `[[step]]
name = "build"
run = "echo built"
release = true
`

// startHostedTestDaemon runs a real syred that connects out to the hub as machine id,
// with workdir root root.
func startHostedTestDaemon(t *testing.T, cs *chatServer, id, root string, mock bool) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	wCfg := config.DefaultWorkerConfig()
	wCfg.ControllerURL = cs.wsURL("/ws/worker")
	wCfg.WorkerID, wCfg.Name, wCfg.HostGroup = id, id, id
	wCfg.EnableMockDriver = mock
	wCfg.AllowedRoots = []string{root}
	daemon := newTestDaemon(t, wCfg, drivers.DefaultRegistry, nil)
	done := make(chan struct{})
	go func() {
		defer close(done)
		_ = daemon.Run(ctx)
	}()
	t.Cleanup(func() {
		cancel()
		<-done
	})
	waitFor(t, 10*time.Second, id+" linked", func() bool { return cs.h.IsWorkerConnected(id) })
}

// personGit runs git as a person at their own machine: no credential helper, no prompt.
func personGit(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-c", "credential.helper=", "-c", "user.name=Person", "-c", "user.email=p@example.com"}, args...)...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "GIT_TERMINAL_PROMPT=0")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

// The F5 exit criterion without SSH (plan F5; docs/design/githost.md): a project with
// no external remote gets a repo the hub hosts; a person clones it over smart HTTP and
// pushes the pipeline file, and the push itself starts a pipeline run; two machines
// clone it from the hub (one works an issue with the mock agent, the other builds);
// the issue is approved and delivered direct, its merge pushed back to the hub, and
// that push starts the next run, which the builder fetches and passes. Only the hub is
// involved: there is no other remote.
func TestHostedRepoEndToEnd(t *testing.T) {
	t.Parallel()
	cs := newChatServer(t)
	ctx := context.Background()
	rest := func(method, path string, body any, want int) []byte {
		t.Helper()
		code, raw := cs.api(t, method, path, body)
		if code != want {
			t.Fatalf("%s %s: %d %s", method, path, code, raw)
		}
		return raw
	}
	var proj store.Project
	_ = json.Unmarshal(rest(http.MethodPost, "/api/projects", map[string]any{"name": "Hosted", "autopilot": true}, http.StatusCreated), &proj)

	// A PR delivery mode is refused for a hosted repo; the repo is created direct.
	rest(http.MethodPost, "/api/projects/"+proj.SID+"/repos", map[string]any{"hosted": true, "name": "api", "delivery_mode": store.DeliveryModePRMerge}, http.StatusBadRequest)
	var created struct {
		store.Repo
		CloneURL string `json:"clone_url"`
	}
	_ = json.Unmarshal(rest(http.MethodPost, "/api/projects/"+proj.SID+"/repos", map[string]any{"hosted": true, "name": "api"}, http.StatusCreated), &created)
	if created.Identity != store.RepoIdentityHosted || created.RemoteURL != "" || created.DefaultBranch != "main" ||
		created.CloneURL != cs.ts.URL+"/git/Hosted/api.git" {
		t.Fatalf("created %+v", created)
	}
	rest(http.MethodPatch, "/api/projects/"+proj.SID+"/repos/"+created.SID, map[string]any{"delivery_mode": store.DeliveryModePROpen}, http.StatusBadRequest)
	repo, err := cs.st.GetRepo(ctx, created.ID)
	if err != nil {
		t.Fatal(err)
	}
	hosted, err := cs.h.mods.githost.Get(ctx, repo.ID)
	if err != nil {
		t.Fatal(err)
	}

	// A person clones the empty repo and pushes its first commit with the pipeline file.
	work := filepath.Join(t.TempDir(), "work")
	personGit(t, t.TempDir(), "clone", "-q", created.CloneURL, work)
	if err := os.MkdirAll(filepath.Join(work, ".syre"), 0o755); err != nil {
		t.Fatal(err)
	}
	for name, text := range map[string]string{"README.md": "hosted\n", ".syre/pipeline.toml": hostedPipeline} {
		if err := os.WriteFile(filepath.Join(work, filepath.FromSlash(name)), []byte(text), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	personGit(t, work, "add", "-A")
	personGit(t, work, "commit", "-q", "-m", "the pipeline")
	personGit(t, work, "push", "-q", "origin", "main")
	first := personGit(t, work, "rev-parse", "HEAD")

	// Its push queues a run (no merge involved), which waits for a machine that builds.
	var run1 pipeline.Run
	waitFor(t, 10*time.Second, "the push's pipeline run", func() bool {
		flushEvents(t, cs.testHub)
		runs, _ := cs.h.mods.pipelines.List(ctx, pipeline.RunFilter{RepoID: repo.ID})
		if len(runs) != 1 {
			return false
		}
		run1 = runs[0]
		return true
	})
	if run1.SHA != first || run1.Trigger != pipeline.TriggerPush || run1.Ref != "main" {
		t.Fatalf("first run %+v", run1)
	}

	// Two machines, neither with a checkout: one works issues, one builds.
	if err := cs.st.SetSettings(ctx, map[string]string{"default_agent": "mock"}); err != nil {
		t.Fatal(err)
	}
	// Their policies are in place before they link, so the waiting run goes to the builder.
	for id, pol := range map[string]string{
		"w-agent": `{"role":"dedicated","allowed_work":["chat","task","issue"]}`,
		"w-build": `{"role":"dedicated","allowed_work":["pipeline"]}`,
	} {
		if err := cs.st.UpsertWorker(ctx, store.Worker{ID: id, Name: id, Status: "offline", LastSeenAt: time.Now()}); err != nil {
			t.Fatal(err)
		}
		if err := cs.st.SetWorkerPolicy(ctx, id, pol); err != nil {
			t.Fatal(err)
		}
	}
	agentRoot, buildRoot := t.TempDir(), t.TempDir()
	startHostedTestDaemon(t, cs, "w-agent", agentRoot, true)
	startHostedTestDaemon(t, cs, "w-build", buildRoot, false)
	waitPassed := func(what string, id string) pipeline.Run {
		t.Helper()
		var run pipeline.Run
		waitFor(t, 60*time.Second, what, func() bool {
			cs.h.kickScheduler()
			r, err := cs.h.mods.pipelines.Get(ctx, id)
			if err != nil {
				return false
			}
			run = r
			return protocol.PipelineFinal(r.State)
		})
		if run.State != protocol.PipelinePassed || run.WorkerID != "w-build" {
			t.Fatalf("%s: %+v", what, run)
		}
		return run
	}
	waitPassed("the first run passed on the builder", run1.ID)
	buildClone := gitutil.CloneDir(buildRoot, repo.ID)
	if origin := gitOut(t, buildClone, "remote", "get-url", "origin"); origin != cs.ts.URL+"/git/Hosted/api.git" {
		t.Fatalf("the builder's clone's origin is %s", origin)
	}

	// An issue on the repo: the mock agent works it on the other machine, from its own
	// clone of the hub's repo.
	tk, err := cs.st.CreateIssue(ctx, store.Issue{ProjectID: proj.ID, Kind: store.IssueKindFeature, Title: "Serve the api (mock_commit_change)",
		Status: store.IssueStatusReady, Hints: store.IssueHints{Agent: "mock"}})
	if err != nil {
		t.Fatal(err)
	}
	if err := cs.st.PutIssueRepoBinding(ctx, store.IssueRepoBinding{IssueID: tk.ID, RepoID: repo.ID}); err != nil {
		t.Fatal(err)
	}
	cs.h.kickScheduler()
	waitFor(t, 60*time.Second, "the issue in review", func() bool {
		cur, err := cs.st.GetIssue(ctx, tk.ID)
		return err == nil && cur.Status == store.IssueStatusReview
	})
	tasks, err := cs.st.ListTasksByIssue(ctx, tk.ID)
	if err != nil || len(tasks) == 0 || tasks[0].WorkerID != "w-agent" {
		t.Fatalf("tasks %+v %v", tasks, err)
	}
	agentClone := gitutil.CloneDir(agentRoot, repo.ID)
	if origin := gitOut(t, agentClone, "remote", "get-url", "origin"); origin != cs.ts.URL+"/git/Hosted/api.git" {
		t.Fatalf("the agent machine's clone's origin is %s", origin)
	}

	// Delivered direct: merged on the agent's machine and pushed to the hub.
	var res ReviewResult
	_ = json.Unmarshal(rest(http.MethodPost, "/api/tasks/"+tasks[0].ID+"/review", map[string]any{"decision": "approved"}, http.StatusOK), &res)
	if res.Review.DeliveryMode != store.DeliveryModeDirect || res.Review.DeliveryStatus != store.DeliveryStatusDelivered || res.Review.MergeSHA == "" {
		t.Fatalf("delivery %+v", res.Review)
	}
	head := gitOut(t, cs.h.mods.githost.Path(hosted), "rev-parse", "main")
	if !strings.HasPrefix(head, res.Review.MergeSHA) && head != res.Review.MergeSHA {
		t.Fatalf("the hub's main is %s, the merge %s", head, res.Review.MergeSHA)
	}
	if head == first {
		t.Fatal("the merge did not reach the hub")
	}

	// The push of the merge starts the next run (the merge event itself starts none),
	// and the builder fetches the new commit into its clone.
	var run2 pipeline.Run
	waitFor(t, 10*time.Second, "the merge's pipeline run", func() bool {
		flushEvents(t, cs.testHub)
		runs, _ := cs.h.mods.pipelines.List(ctx, pipeline.RunFilter{RepoID: repo.ID})
		for _, r := range runs {
			if r.SHA == head {
				run2 = r
			}
		}
		return run2.ID != "" && len(runs) == 2
	})
	if run2.Trigger != pipeline.TriggerPush {
		t.Fatalf("second run %+v", run2)
	}
	waitPassed("the merge's run passed on the builder", run2.ID)

	// The repo list shows the clone URL and both machines' clones.
	var list struct {
		Repos []struct {
			store.Repo
			CloneURL  string            `json:"clone_url"`
			Checkouts []MachineCheckout `json:"checkouts"`
		} `json:"repos"`
	}
	_ = json.Unmarshal(rest(http.MethodGet, "/api/projects/"+proj.SID+"/repos", nil, http.StatusOK), &list)
	if len(list.Repos) != 1 || list.Repos[0].CloneURL != created.CloneURL {
		t.Fatalf("repo list %+v", list)
	}
	if _, err := cs.h.mods.githost.Resolve(ctx, "Hosted", "api.git"); err != nil {
		t.Fatal(err)
	}
	if errs := githost.Authorize(hubapi.Principal{Kind: hubapi.PrincipalMCP}, githost.ReceivePack); errs == nil {
		t.Fatal("an MCP credential may push")
	}
}
