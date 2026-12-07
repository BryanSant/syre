package pipeline

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

func git(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

func write(t *testing.T, dir, rel, content string) {
	t.Helper()
	p := filepath.Join(dir, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

// repo makes a git repo holding files in one commit and returns its path and that commit.
func repo(t *testing.T, files map[string]string) (string, string) {
	t.Helper()
	dir := t.TempDir()
	git(t, dir, "init", "-q", "-b", "main")
	git(t, dir, "config", "user.email", "test@example.com")
	git(t, dir, "config", "user.name", "Test")
	write(t, dir, "README.md", "hello\n")
	for rel, content := range files {
		write(t, dir, rel, content)
	}
	git(t, dir, "add", "-A")
	git(t, dir, "commit", "-q", "-m", "base")
	return dir, git(t, dir, "rev-parse", "HEAD")
}

const basePipeline = `
[[step]]
name = "test"
run = "go test ./..."

[[step]]
name = "build"
run = "make dist"
needs = ["test"]
release = true
`

func stepNames(g Gate) []string {
	var out []string
	for _, s := range g.Steps {
		out = append(out, s.Name+"="+s.Run)
	}
	return out
}

func TestIssueGateNoPipelineNoVerify(t *testing.T) {
	dir, base := repo(t, nil)
	g, err := IssueGate(context.Background(), "", t.TempDir(), []GateRepo{{Name: "app", Checkout: dir, BaseSHA: base}}, time.Minute)
	if err != nil || len(g.Steps) != 0 || len(g.SyreChanged) != 0 {
		t.Fatalf("gate = %+v, err = %v", g, err)
	}
}

func TestIssueGateVerifyCmdThenGateSteps(t *testing.T) {
	api, apiBase := repo(t, map[string]string{".syre/pipeline.toml": basePipeline})
	web, webBase := repo(t, map[string]string{".syre/pipeline.toml": "[[step]]\nname = \"lint\"\nrun = \"npm run lint\"\n"})
	issueDir := t.TempDir()
	g, err := IssueGate(context.Background(), "go test ./pkg/auth/...", issueDir, []GateRepo{
		{Name: "web", Checkout: web, BaseSHA: webBase},
		{Name: "api", Checkout: api, BaseSHA: apiBase},
	}, 7*time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"issue=go test ./pkg/auth/...", "api/test=go test ./...", "web/lint=npm run lint"}
	if got := stepNames(g); !slices.Equal(got, want) {
		t.Fatalf("steps = %v, want %v", got, want)
	}
	if g.Steps[0].Dir != issueDir || g.Steps[1].Dir != api || g.Steps[2].Dir != web {
		t.Fatalf("dirs = %+v", g.Steps)
	}
	for _, s := range g.Steps {
		if s.Timeout != 7*time.Minute {
			t.Fatalf("timeout = %v", s.Timeout)
		}
	}
}

func TestIssueGateVerifyCmdRunsInTheOneCheckout(t *testing.T) {
	api, base := repo(t, nil)
	g, err := IssueGate(context.Background(), "make check", t.TempDir(), []GateRepo{{Name: "api", Checkout: api, BaseSHA: base}}, time.Minute)
	if err != nil || len(g.Steps) != 1 || g.Steps[0].Dir != api || g.Steps[0].Name != IssueVerifyStep {
		t.Fatalf("gate = %+v, err = %v", g, err)
	}
}

// An agent that edits .syre/pipeline.toml cannot weaken its gate: the gate runs the
// pipeline of the base commit and names the repo in SyreChanged.
func TestIssueGateUsesBasePipelineWhenSyreChanged(t *testing.T) {
	weakened := "[[step]]\nname = \"test\"\nrun = \"true\"\n"
	cases := map[string]func(t *testing.T, dir string){
		"uncommitted edit": func(t *testing.T, dir string) {
			write(t, dir, ".syre/pipeline.toml", weakened)
		},
		"committed edit": func(t *testing.T, dir string) {
			write(t, dir, ".syre/pipeline.toml", weakened)
			git(t, dir, "commit", "-q", "-am", "weaken")
		},
		"deleted": func(t *testing.T, dir string) {
			git(t, dir, "rm", "-q", ".syre/pipeline.toml")
		},
		"new file beside it": func(t *testing.T, dir string) {
			write(t, dir, ".syre/deploy.toml", "x = 1\n")
		},
		"ignored file": func(t *testing.T, dir string) {
			write(t, dir, ".gitignore", ".syre/local.toml\n")
			write(t, dir, ".syre/local.toml", "x = 1\n")
		},
	}
	for name, change := range cases {
		t.Run(name, func(t *testing.T) {
			dir, base := repo(t, map[string]string{".syre/pipeline.toml": basePipeline})
			change(t, dir)
			g, err := IssueGate(context.Background(), "", t.TempDir(), []GateRepo{{Name: "api", Checkout: dir, BaseSHA: base}}, time.Minute)
			if err != nil {
				t.Fatal(err)
			}
			if got := stepNames(g); !slices.Equal(got, []string{"api/test=go test ./..."}) {
				t.Fatalf("steps = %v, want the base pipeline's", got)
			}
			if !slices.Equal(g.SyreChanged, []string{"api"}) {
				t.Fatalf("SyreChanged = %v", g.SyreChanged)
			}
		})
	}
}

func TestIssueGateNewPipelineDoesNotGateItsOwnRun(t *testing.T) {
	dir, base := repo(t, nil)
	write(t, dir, ".syre/pipeline.toml", "[[step]]\nname = \"test\"\nrun = \"true\"\n")
	g, err := IssueGate(context.Background(), "", t.TempDir(), []GateRepo{{Name: "api", Checkout: dir, BaseSHA: base}}, time.Minute)
	if err != nil || len(g.Steps) != 0 || !slices.Equal(g.SyreChanged, []string{"api"}) {
		t.Fatalf("gate = %+v, err = %v", g, err)
	}
}

func TestIssueGateUnchangedOutsideSyre(t *testing.T) {
	dir, base := repo(t, map[string]string{".syre/pipeline.toml": basePipeline})
	write(t, dir, "main.go", "package main\n")
	git(t, dir, "add", "main.go")
	git(t, dir, "commit", "-q", "-m", "code")
	g, err := IssueGate(context.Background(), "", t.TempDir(), []GateRepo{{Name: "api", Checkout: dir, BaseSHA: base}}, time.Minute)
	if err != nil || len(g.SyreChanged) != 0 || len(g.Steps) != 1 {
		t.Fatalf("gate = %+v, err = %v", g, err)
	}
}

func TestIssueGateHubPipelineWins(t *testing.T) {
	dir, base := repo(t, map[string]string{".syre/pipeline.toml": basePipeline})
	hub := "[[step]]\nname = \"check\"\nrun = \"make check\"\n"
	g, err := IssueGate(context.Background(), "", t.TempDir(), []GateRepo{{Name: "lib", Checkout: dir, BaseSHA: base, Pipeline: hub}}, time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	if got := stepNames(g); !slices.Equal(got, []string{"lib/check=make check"}) {
		t.Fatalf("steps = %v", got)
	}
}

func TestIssueGateBrokenPipelineFailsTheGate(t *testing.T) {
	dir, base := repo(t, map[string]string{".syre/pipeline.toml": "[[step]]\nname = \"test\"\nrun = \"x\"\ntimeout = 5\n"})
	_, err := IssueGate(context.Background(), "", t.TempDir(), []GateRepo{{Name: "api", Checkout: dir, BaseSHA: base}}, time.Minute)
	var ge *GateError
	if !errors.As(err, &ge) || ge.Repo != "api" {
		t.Fatalf("err = %v", err)
	}
	res := ge.Result()
	f := res.Failure()
	if f == nil || f.Name != "api/pipeline" || !strings.Contains(string(f.Output), "unknown key step.timeout") ||
		!strings.Contains(string(f.Output), ".syre/pipeline.toml at "+base[:12]) {
		t.Fatalf("failure = %+v (%s)", f, f.Output)
	}
	if d := res.Digest(); d.Step != "api/pipeline" || d.Exit != -1 {
		t.Fatalf("digest = %+v", d)
	}
}

func TestIssueGateNeedsTheBaseCommit(t *testing.T) {
	dir, _ := repo(t, nil)
	_, err := IssueGate(context.Background(), "", t.TempDir(), []GateRepo{{Name: "api", Checkout: dir}}, time.Minute)
	var ge *GateError
	if !errors.As(err, &ge) {
		t.Fatalf("err = %v", err)
	}
	_, err = IssueGate(context.Background(), "", t.TempDir(), []GateRepo{{Name: "api"}}, time.Minute)
	if !errors.As(err, &ge) || !strings.Contains(err.Error(), "checkout is missing") {
		t.Fatalf("err = %v", err)
	}
}
