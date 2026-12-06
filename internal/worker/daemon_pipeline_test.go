package worker

import (
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/BryanSant/syre/internal/config"
	"github.com/BryanSant/syre/internal/gitutil"
	"github.com/BryanSant/syre/internal/protocol"
)

// pipelineOrigin makes a git repo with pipeline as its .syre/pipeline.toml (none when
// empty) and returns its path and head commit.
func pipelineOrigin(t *testing.T, pipeline string) (string, string) {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "origin")
	git := func(args ...string) string {
		t.Helper()
		out, err := exec.Command("git", append([]string{"-C", dir}, args...)...).CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
		return strings.TrimSpace(string(out))
	}
	if err := os.MkdirAll(filepath.Join(dir, ".syre"), 0o755); err != nil {
		t.Fatal(err)
	}
	git("init", "-q", "-b", "main")
	git("config", "user.email", "t@example.com")
	git("config", "user.name", "T")
	if err := os.WriteFile(filepath.Join(dir, "README"), []byte("app\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if pipeline != "" {
		if err := os.WriteFile(filepath.Join(dir, ".syre", "pipeline.toml"), []byte(pipeline), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	git("add", "-A")
	git("commit", "-q", "-m", "init")
	return dir, git("rev-parse", "HEAD")
}

// startPipelineDaemon runs a daemon whose workdir root is a temp dir and returns the
// connection the fake hub drives it on, and the root.
func startPipelineDaemon(t *testing.T) (*hubConn, string) {
	t.Helper()
	hub := newFakeHub(t)
	root := t.TempDir()
	startTestDaemon(t, hub, func(c *config.WorkerConfig) { c.AllowedRoots = []string{root} })
	c := hub.accept(t)
	c.waitFor(t, 10*time.Second, "worker.hello", isType(protocol.MsgWorkerHello))
	sendDirectives(t, c)
	resolved, err := filepath.EvalSymlinks(root)
	if err != nil {
		t.Fatal(err)
	}
	return c, resolved
}

// collectPipeline gathers the step reports of runID until its result.
func collectPipeline(t *testing.T, c *hubConn, runID string, timeout time.Duration) ([]protocol.PipelineStepReport, protocol.PipelineResult) {
	t.Helper()
	var steps []protocol.PipelineStepReport
	deadline := time.After(timeout)
	for {
		select {
		case env := <-c.msgs:
			switch env.Type {
			case protocol.MsgPipelineStep:
				r, err := protocol.DecodePayload[protocol.PipelineStepReport](env)
				if err != nil {
					t.Fatal(err)
				}
				if r.RunID == runID {
					steps = append(steps, r)
				}
			case protocol.MsgPipelineResult:
				r, err := protocol.DecodePayload[protocol.PipelineResult](env)
				if err != nil {
					t.Fatal(err)
				}
				if r.RunID == runID {
					return steps, r
				}
			}
		case <-deadline:
			t.Fatalf("no pipeline.result for %s after %s (steps so far %+v)", runID, timeout, steps)
			return nil, protocol.PipelineResult{}
		}
	}
}

// A run at a commit: the worktree is detached at the commit, every step is reported as
// it is planned, starts and ends, a failing step stops the run (the release step after
// it is skipped), the result carries the failing step's digest, and the worktree is gone
// afterwards.
func TestPipelineRunAtCommitReportsStepsAndCleansUp(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("uses sh pipeline steps")
	}
	origin, sha := pipelineOrigin(t, `
[[step]]
name = "test"
run = "echo commit=$SYRE_COMMIT ref=$SYRE_REF && git rev-parse HEAD > ../head.txt"

[[step]]
name = "build"
run = "printf '%s\n' '--- FAIL: TestBuildArtifacts (0.00s)' '    build_test.go:12: missing dist/api' 'FAIL	example.com/app	0.01s' && exit 3"
needs = ["test"]

[[step]]
name = "ship"
run = "touch shipped"
needs = ["build"]
release = true
`)
	c, root := startPipelineDaemon(t)
	c.send(t, protocol.MsgPipelineRun, "", protocol.PipelineRun{
		RunID: "run-1", RunSID: "pl1abcd", Project: "Factory", RepoName: "app", RemoteURL: origin, Ref: "main", SHA: sha, TimeoutS: 60,
	})
	reports, res := collectPipeline(t, c, "run-1", 60*time.Second)

	if res.State != protocol.PipelineFailed || res.SHA != sha {
		t.Fatalf("result %+v", res)
	}
	if len(res.Steps) != 3 || res.Steps[0].State != protocol.StepPassed || res.Steps[1].State != protocol.StepFailed ||
		res.Steps[1].Exit != 3 || res.Steps[2].State != protocol.StepSkipped || !res.Steps[2].Release {
		t.Fatalf("steps %+v", res.Steps)
	}
	if !strings.Contains(res.Steps[0].Tail, "commit="+sha+" ref=main") {
		t.Fatalf("the step did not see the commit and ref: %q", res.Steps[0].Tail)
	}
	if !strings.Contains(res.Steps[1].Tail, "missing dist/api") {
		t.Fatalf("failing tail %q", res.Steps[1].Tail)
	}
	d := res.Digest
	if d == nil || d.Status != protocol.DigestStatusFailed || d.Verify == nil || d.Verify.Step != "build" || d.Verify.Exit != 3 ||
		d.Failure == nil || len(d.Failure.Tests) != 1 || d.Failure.Tests[0] != "TestBuildArtifacts" || !strings.Contains(d.Summary, "step build failed") {
		t.Fatalf("digest %+v", d)
	}
	if toks := protocol.EstimateTokens(d.Text()); toks > protocol.DigestMaxTokens {
		t.Fatalf("digest is %d tokens", toks)
	}

	// Reported in order: three pending, then each started step's running and outcome.
	var seq []string
	for _, r := range reports {
		seq = append(seq, r.Name+":"+r.State)
	}
	want := "test:pending build:pending ship:pending test:running test:passed build:running build:failed"
	if strings.Join(seq, " ") != want {
		t.Fatalf("reports %s\nwant    %s", strings.Join(seq, " "), want)
	}

	// The worktree was detached at the commit (the step wrote HEAD next to it, inside the
	// run's directory, which is gone now with the worktree).
	runDir := gitutil.PipelineWorkdir(root, "pl1abcd")
	if _, err := os.Stat(runDir); !os.IsNotExist(err) {
		t.Fatalf("run directory left behind: %v", err)
	}
	clone := gitutil.CloneDir(root, "app")
	out, err := exec.Command("git", "-C", clone, "worktree", "list").CombinedOutput()
	if err != nil || strings.Contains(string(out), "pl1abcd") {
		t.Fatalf("worktree still registered: %s %v", out, err)
	}
}

// The hub-stored pipeline replaces the commit's file; a cancel stops the running step.
func TestPipelineRunHubPipelineAndCancel(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("uses sh pipeline steps")
	}
	origin, sha := pipelineOrigin(t, "[[step]]\nname = \"never\"\nrun = \"exit 1\"\n")
	c, root := startPipelineDaemon(t)
	c.send(t, protocol.MsgPipelineRun, "", protocol.PipelineRun{
		RunID: "run-2", RunSID: "pl2abcd", RepoName: "app", RemoteURL: origin, SHA: sha,
		Pipeline: "[[step]]\nname = \"slow\"\nrun = \"sleep 30\"\n",
	})
	c.waitFor(t, 30*time.Second, "slow step running", func(e protocol.Envelope) bool {
		r, _ := protocol.DecodePayload[protocol.PipelineStepReport](e)
		return e.Type == protocol.MsgPipelineStep && r.Name == "slow" && r.State == protocol.StepRunning
	})
	c.send(t, protocol.MsgPipelineCancel, "", protocol.PipelineCancel{RunID: "run-2"})
	_, res := collectPipeline(t, c, "run-2", 20*time.Second)
	if res.State != protocol.PipelineCanceled || len(res.Steps) != 1 || res.Steps[0].Name != "slow" || res.Steps[0].State != protocol.StepSkipped {
		t.Fatalf("canceled result %+v", res)
	}
	if _, err := os.Stat(gitutil.PipelineWorkdir(root, "pl2abcd")); !os.IsNotExist(err) {
		t.Fatalf("run directory left behind: %v", err)
	}
	// A cancel for a run that is not here is answered, so the hub stops waiting.
	c.send(t, protocol.MsgPipelineCancel, "", protocol.PipelineCancel{RunID: "run-gone"})
	if _, res := collectPipeline(t, c, "run-gone", 10*time.Second); res.State != protocol.PipelineCanceled {
		t.Fatalf("cancel of an unknown run: %+v", res)
	}
}

// A commit without a pipeline is skipped and a machine that does not meet the pipeline's
// requires refuses it, naming them, before any worktree is made. Neither runs a step.
func TestPipelineRunSkipsAndRefuses(t *testing.T) {
	bare, bareSHA := pipelineOrigin(t, "")
	needsPlan9, plan9SHA := pipelineOrigin(t, "[[step]]\nname = \"test\"\nrun = \"exit 0\"\nrequires = { os = \"plan9\", tools = [\"acme\"] }\n")
	broken, brokenSHA := pipelineOrigin(t, "[[step]]\nname = \"test\"\n")
	c, root := startPipelineDaemon(t)

	c.send(t, protocol.MsgPipelineRun, "", protocol.PipelineRun{RunID: "run-s", RunSID: "pl3abcd", RepoName: "bare", RemoteURL: bare, SHA: bareSHA})
	reports, res := collectPipeline(t, c, "run-s", 30*time.Second)
	if res.State != protocol.PipelineSkipped || len(reports) != 0 || !strings.Contains(res.Error, "no .syre/pipeline.toml") || res.SHA != bareSHA {
		t.Fatalf("no pipeline: %+v %+v", res, reports)
	}

	c.send(t, protocol.MsgPipelineRun, "", protocol.PipelineRun{RunID: "run-r", RunSID: "pl4abcd", RepoName: "plan9", RemoteURL: needsPlan9, Ref: "main"})
	reports, res = collectPipeline(t, c, "run-r", 30*time.Second)
	if res.State != protocol.PipelineRefused || len(reports) != 0 || res.SHA != plan9SHA ||
		res.Requires == nil || res.Requires.OS != "plan9" || len(res.Requires.Tools) != 1 || !strings.Contains(res.Error, "os plan9") {
		t.Fatalf("unmet requires: %+v %+v", res, reports)
	}

	c.send(t, protocol.MsgPipelineRun, "", protocol.PipelineRun{RunID: "run-e", RunSID: "pl5abcd", RepoName: "broken", RemoteURL: broken, SHA: brokenSHA})
	_, res = collectPipeline(t, c, "run-e", 30*time.Second)
	if res.State != protocol.PipelineError || !strings.Contains(res.Error, "empty run") {
		t.Fatalf("broken pipeline: %+v", res)
	}

	c.send(t, protocol.MsgPipelineRun, "", protocol.PipelineRun{RunID: "run-x", RunSID: "pl6abcd", RepoName: "bare", RemoteURL: bare, SHA: "deadbeefdeadbeefdeadbeefdeadbeefdeadbeef"})
	_, res = collectPipeline(t, c, "run-x", 30*time.Second)
	if res.State != protocol.PipelineError || !strings.Contains(res.Error, "deadbeef") {
		t.Fatalf("missing commit: %+v", res)
	}
	for _, sid := range []string{"pl3abcd", "pl4abcd", "pl5abcd", "pl6abcd"} {
		if _, err := os.Stat(gitutil.PipelineWorkdir(root, sid)); !os.IsNotExist(err) {
			t.Fatalf("%s left a run directory: %v", sid, err)
		}
	}

	// A serving machine takes no pipeline runs, whatever the hub sends.
	c.send(t, protocol.MsgWorkerDirectives, "", protocol.WorkerDirectivesPayload{
		Directives: []protocol.WorkerDirective{},
		Policy:     &protocol.MachinePolicy{Role: protocol.MachineRoleServing},
	})
	c.send(t, protocol.MsgPipelineRun, "", protocol.PipelineRun{RunID: "run-p", RunSID: "pl7abcd", RepoName: "bare", RemoteURL: bare, SHA: bareSHA})
	_, res = collectPipeline(t, c, "run-p", 10*time.Second)
	if res.State != protocol.PipelineRefused || !strings.Contains(res.Error, "serving") {
		t.Fatalf("serving machine: %+v", res)
	}
}
