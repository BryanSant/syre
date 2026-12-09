package pipeline

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/BryanSant/syre/internal/worker/drivers"
)

func TestShellCommand(t *testing.T) {
	t.Run("unix uses sh -c", func(t *testing.T) {
		bin, args := shellCommand(shellEnv{goos: "linux"}, "go test ./...")
		if bin != "sh" || !slices.Equal(args, []string{"-c", "go test ./..."}) {
			t.Fatalf("got (%q, %v), want (sh, [-c go test ./...])", bin, args)
		}
	})

	t.Run("windows prefers Git Bash", func(t *testing.T) {
		bin, args := shellCommand(shellEnv{
			goos:          "windows",
			detectGitBash: func() (string, bool) { return `C:\Program Files\Git\bin\bash.exe`, true },
			lookPath:      func(string) (string, error) { return "", errors.New("not found") },
		}, "go test ./...")
		if bin != `C:\Program Files\Git\bin\bash.exe` || !slices.Equal(args, []string{"-c", "go test ./..."}) {
			t.Fatalf("got (%q, %v)", bin, args)
		}
	})

	t.Run("windows falls back to pwsh then powershell", func(t *testing.T) {
		bin, args := shellCommand(shellEnv{
			goos:          "windows",
			detectGitBash: func() (string, bool) { return "", false },
			lookPath: func(name string) (string, error) {
				if name == "pwsh.exe" {
					return `C:\Program Files\PowerShell\7\pwsh.exe`, nil
				}
				return "", errors.New("not found")
			},
		}, "go test ./...")
		if bin != `C:\Program Files\PowerShell\7\pwsh.exe` || !slices.Equal(args, []string{"-NoProfile", "-NonInteractive", "-Command", "go test ./..."}) {
			t.Fatalf("got (%q, %v)", bin, args)
		}

		bin2, args2 := shellCommand(shellEnv{
			goos:          "windows",
			detectGitBash: func() (string, bool) { return "", false },
			lookPath:      func(string) (string, error) { return "", errors.New("not found") },
		}, "go test ./...")
		if bin2 != "powershell.exe" || !slices.Equal(args2, []string{"-NoProfile", "-NonInteractive", "-Command", "go test ./..."}) {
			t.Fatalf("got (%q, %v)", bin2, args2)
		}
	})
}

func skipWindows(t *testing.T) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("uses sh syntax")
	}
}

func TestRunNothing(t *testing.T) {
	res := Run(context.Background(), nil, Options{})
	if !res.Skipped() || res.Digest() != nil || res.Failure() != nil {
		t.Fatalf("empty run = %+v", res)
	}
}

func TestRunPass(t *testing.T) {
	skipWindows(t)
	dir := t.TempDir()
	cmd := "printf '%s\\n' '--- PASS: TestAlpha (0.00s)' '--- PASS: TestBeta (0.01s)' 'PASS'"
	res := Run(context.Background(), []Step{{Name: "test", Run: cmd, Dir: dir}}, Options{})
	if res.Skipped() || res.Failure() != nil || len(res.Steps) != 1 {
		t.Fatalf("result = %+v", res)
	}
	d := res.Digest()
	if d.Cmd != cmd || d.Exit != 0 || d.Passed != 2 || d.Failed != 0 || d.Step != "" {
		t.Fatalf("digest = %+v", d)
	}
}

func TestRunFailParsesGoTest(t *testing.T) {
	skipWindows(t)
	dir := t.TempDir()
	cmd := "printf '%s\\n' '=== RUN   TestOK' '--- PASS: TestOK (0.00s)' '=== RUN   TestBroken' '    foo_test.go:12: expected 1, got 2' '--- FAIL: TestBroken (0.01s)' '=== RUN   TestAlsoBroken' '--- FAIL: TestAlsoBroken (0.00s)' 'FAIL\texample.com/pkg\t0.02s' && exit 1"
	res := Run(context.Background(), []Step{{Name: "api/test", Run: cmd, Dir: dir}}, Options{})
	f := res.Failure()
	if f == nil || f.Exit != 1 || f.Passed != 1 || f.Failed != 2 {
		t.Fatalf("failure = %+v", f)
	}
	if !slices.Equal(res.Tests(), []string{"TestBroken", "TestAlsoBroken"}) {
		t.Fatalf("tests = %v", res.Tests())
	}
	d := res.Digest()
	if d.Cmd != cmd || d.Step != "api/test" || d.Exit != 1 {
		t.Fatalf("digest = %+v", d)
	}
	if out := string(res.Output()); !strings.Contains(out, "api/test:     foo_test.go:12: expected 1, got 2") {
		t.Fatalf("output not labelled:\n%s", out)
	}
}

func TestRunStopsAtFirstFailure(t *testing.T) {
	skipWindows(t)
	dir := t.TempDir()
	steps := []Step{
		{Name: "a", Run: "printf '%s\\n' '--- PASS: TestOK (0.00s)' 'PASS'", Dir: dir},
		{Name: "b", Run: "echo broken && exit 3", Dir: dir},
		{Name: "c", Run: "touch ran-c", Dir: dir},
	}
	res := Run(context.Background(), steps, Options{})
	if len(res.Steps) != 2 {
		t.Fatalf("ran %d steps, want 2: %+v", len(res.Steps), res.Steps)
	}
	if _, err := os.Stat(filepath.Join(dir, "ran-c")); err == nil {
		t.Fatal("step c ran after b failed")
	}
	d := res.Digest()
	if d.Step != "b" || d.Exit != 3 || d.Cmd != "echo broken && exit 3" || d.Passed != 1 {
		t.Fatalf("digest = %+v", d)
	}
	out := string(res.Output())
	if !strings.Contains(out, "a: --- PASS: TestOK") || !strings.Contains(out, "b: broken") {
		t.Fatalf("output:\n%s", out)
	}
}

func TestRunPassingDigestListsSteps(t *testing.T) {
	skipWindows(t)
	dir := t.TempDir()
	res := Run(context.Background(), []Step{
		{Name: "issue", Run: "true", Dir: dir},
		{Name: "api/test", Run: "true", Dir: dir},
	}, Options{})
	if d := res.Digest(); d.Cmd != "issue: true; api/test: true" || d.Exit != 0 {
		t.Fatalf("digest = %+v", d)
	}
}

func TestRunTimeout(t *testing.T) {
	skipWindows(t)
	dir := t.TempDir()
	start := time.Now()
	res := Run(context.Background(), []Step{
		{Name: "slow", Run: "echo starting && sleep 10", Dir: dir, Timeout: 150 * time.Millisecond},
		{Name: "after", Run: "true", Dir: dir},
	}, Options{})
	if time.Since(start) > 5*time.Second {
		t.Fatalf("the timed-out step was not killed in time")
	}
	if !res.TimedOut() || len(res.Steps) != 1 {
		t.Fatalf("result = %+v", res)
	}
	if d := res.Digest(); d.Exit != -1 || d.Step != "slow" {
		t.Fatalf("digest = %+v", d)
	}
	if out := string(res.Output()); !strings.Contains(out, "timed out") || !strings.Contains(out, "starting") {
		t.Fatalf("output = %q", out)
	}
}

// A process the step leaves holding its output pipe must not keep the step running.
func TestRunLeftoverProcessDoesNotHangStep(t *testing.T) {
	if runtime.GOOS == "windows" {
		if _, ok := drivers.DetectGitBash(); !ok {
			t.Skip("uses sh syntax and Git Bash is not installed")
		}
	}
	dir := t.TempDir()
	start := time.Now()
	res := Run(context.Background(), []Step{
		{Name: "daemon", Run: "sleep 15 & echo started", Dir: dir, Timeout: time.Minute},
	}, Options{})
	if took := time.Since(start); took > 10*time.Second {
		t.Fatalf("the step waited %s for its leftover process", took)
	}
	if res.Failure() != nil || len(res.Steps) != 1 {
		t.Fatalf("result = %+v", res)
	}
	if out := string(res.Output()); !strings.Contains(out, "started") {
		t.Fatalf("output = %q", out)
	}
}

func TestRunDeadlineFailsNextStep(t *testing.T) {
	ctx, cancel := context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
	defer cancel()
	res := Run(ctx, []Step{{Name: "a", Run: "true", Dir: t.TempDir()}}, Options{})
	if !res.TimedOut() || res.Canceled {
		t.Fatalf("result = %+v", res)
	}
}

func TestRunCanceled(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	res := Run(ctx, []Step{{Name: "a", Run: "true", Dir: t.TempDir()}}, Options{})
	if !res.Canceled || res.Digest() != nil {
		t.Fatalf("result = %+v", res)
	}
}

func TestRunMissingDir(t *testing.T) {
	res := Run(context.Background(), []Step{{Name: "web/test", Run: "true"}}, Options{})
	f := res.Failure()
	if f == nil || f.Exit != -1 || !strings.Contains(string(f.Output), "working directory is missing") {
		t.Fatalf("failure = %+v", f)
	}
}

func TestRunRedactsSecrets(t *testing.T) {
	skipWindows(t)
	res := Run(context.Background(), []Step{{Name: "a", Run: "echo token=supersecretvalue && exit 1", Dir: t.TempDir()}}, Options{})
	if out := string(res.Output()); strings.Contains(out, "supersecretvalue") || !strings.Contains(out, "[REDACTED]") {
		t.Fatalf("output = %q", out)
	}
}

func TestRunStepEnv(t *testing.T) {
	skipWindows(t)
	dir := t.TempDir()
	res := Run(context.Background(), []Step{{Name: "a", Run: `test "$SYRE_STEP_TEST" = yes`, Dir: dir, Env: []string{"SYRE_STEP_TEST=yes"}}}, Options{})
	if res.Failure() != nil {
		t.Fatalf("env not set: %+v", res)
	}
}
