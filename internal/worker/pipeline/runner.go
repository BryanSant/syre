// Package pipeline runs pipeline steps on a machine: the issue gate when an agent's turn
// ends, and a pipeline run at a commit (commit.go). A step is a shell command in a working
// directory. Steps run in order under the machine's guardrails, each with a timeout and
// its process group killed when it runs over; the first failing step stops the run.
// Output is redacted, capped and parsed for test results (internal/worker/digest).
package pipeline

import (
	"context"
	"errors"
	"fmt"
	"os/exec"
	"runtime"
	"strings"
	"time"

	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/worker/digest"
	"github.com/BryanSant/syre/internal/worker/drivers"
	"github.com/BryanSant/syre/internal/worker/guard"
	"github.com/BryanSant/syre/internal/worker/launch"
	"github.com/BryanSant/syre/internal/worker/redact"
	"github.com/BryanSant/syre/internal/worker/shellenv"
)

const (
	// DefaultTimeout bounds a step whose Timeout is zero (20m).
	DefaultTimeout = 20 * time.Minute
	// outputCap caps the combined stdout+stderr kept from one step.
	outputCap = 256 << 10
	killGrace = 2 * time.Second
	// maxDigestCmd caps DigestVerify.Cmd when it lists every step of a passing run.
	maxDigestCmd = 240
)

// Step is one command to run.
type Step struct {
	// Name labels the step's output lines and the digest (the gate uses "repo/step").
	Name string
	// Run is the shell command: sh -c on Unix; Git Bash, else PowerShell, on Windows.
	Run string
	// Dir is the working directory. Empty fails the step: its checkout is missing.
	Dir string
	// Env holds KEY=VALUE pairs set over syred's shell environment.
	Env []string
	// Timeout bounds the step (0: DefaultTimeout). A deadline on Run's ctx bounds it too.
	Timeout time.Duration
	// Check, when set, runs after the command exited 0: an error fails the step (its
	// message is the step's Problem and the last line of its output). A pipeline run
	// checks the step's declared artifacts are there.
	Check func() error
}

// StepResult is how one step ended.
type StepResult struct {
	Name string
	Run  string
	// Exit is the command's exit code; -1 when it could not start, timed out or was
	// stopped.
	Exit     int
	TimedOut bool
	Duration time.Duration
	// Output is the step's redacted stdout+stderr (its last 256 KiB), not labelled.
	Output []byte
	// Passed and Failed count tests when the output is a known runner's; Tests names
	// the failing ones.
	Passed, Failed int
	Tests          []string
	// Problem is why the step failed although its command exited 0: its Check failed
	// (a declared artifact is missing).
	Problem string
}

// OK reports whether the step passed.
func (s StepResult) OK() bool { return s.Exit == 0 && !s.TimedOut && s.Problem == "" }

// Result is how a run of steps ended.
type Result struct {
	// Steps are the steps that ran, in order. When the run failed, the last one is the
	// step that failed; the steps after it did not run.
	Steps []StepResult
	// Canceled is set when Run's ctx was canceled (not timed out): the result says
	// nothing about the code.
	Canceled bool
	// Shed is set when the guardrails shed a step under memory pressure; the result
	// says nothing about the code then.
	Shed *guard.Evidence
}

// Skipped reports whether there was nothing to run.
func (r Result) Skipped() bool { return len(r.Steps) == 0 && !r.Canceled && r.Shed == nil }

// Failure is the step that failed, or nil when every step passed.
func (r Result) Failure() *StepResult {
	if n := len(r.Steps); n > 0 && !r.Steps[n-1].OK() {
		return &r.Steps[n-1]
	}
	return nil
}

// TimedOut reports whether the failing step ran out of time.
func (r Result) TimedOut() bool {
	f := r.Failure()
	return f != nil && f.TimedOut
}

// Digest is the run's verify digest: the failing step's command, name and exit, or the
// commands that passed, with test counts summed over the steps that ran. Nil when
// nothing ran.
func (r Result) Digest() *protocol.DigestVerify {
	if len(r.Steps) == 0 {
		return nil
	}
	d := &protocol.DigestVerify{}
	for _, s := range r.Steps {
		d.Passed += s.Passed
		d.Failed += s.Failed
	}
	if f := r.Failure(); f != nil {
		d.Cmd, d.Exit, d.Step = f.Run, f.Exit, f.Name
		return d
	}
	if len(r.Steps) == 1 {
		d.Cmd = r.Steps[0].Run
		return d
	}
	parts := make([]string, 0, len(r.Steps))
	for _, s := range r.Steps {
		parts = append(parts, labelled(s.Name, s.Run))
	}
	d.Cmd = capRunes(strings.Join(parts, "; "), maxDigestCmd)
	return d
}

// Output is every ran step's output, each line labelled with its step's name.
func (r Result) Output() []byte {
	var b strings.Builder
	for _, s := range r.Steps {
		text := string(s.Output)
		if text == "" && !s.OK() {
			text = fmt.Sprintf("exit %d\n", s.Exit)
		}
		b.WriteString(labelLines(s.Name, text))
	}
	return []byte(b.String())
}

// Tests names the failing tests of every step that ran.
func (r Result) Tests() []string {
	var out []string
	for _, s := range r.Steps {
		out = append(out, s.Tests...)
	}
	return out
}

// Options tune a run.
type Options struct {
	// Guard runs every step as a managed session (guardrails, container).
	Guard *launch.Spec
	// OnStart, when set, is called as step index (of the steps passed to Run) starts;
	// OnDone with its result when it ended (not when the run was canceled or shed).
	OnStart func(index int)
	OnDone  func(index int, res StepResult)
}

// Run runs steps in order and stops at the first that fails. A canceled ctx stops the
// run with Canceled; a ctx deadline fails the running (or next) step as timed out.
func Run(ctx context.Context, steps []Step, opts Options) Result {
	var res Result
	for i, step := range steps {
		step.Run = strings.TrimSpace(step.Run)
		step.Name = strings.TrimSpace(step.Name)
		if step.Timeout <= 0 {
			step.Timeout = DefaultTimeout
		}
		if err := ctx.Err(); err != nil {
			if !errors.Is(err, context.DeadlineExceeded) {
				return Result{Canceled: true}
			}
			res.Steps = append(res.Steps, StepResult{
				Name: step.Name, Run: step.Run, Exit: -1, TimedOut: true,
				Output: []byte(fmt.Sprintf("did not start: the run timed out after %s\n", step.Timeout)),
			})
			return res
		}
		if opts.OnStart != nil {
			opts.OnStart(i)
		}
		sr, canceled, shed := runStep(ctx, step, opts)
		if canceled {
			return Result{Canceled: true}
		}
		if shed != nil {
			return Result{Shed: shed}
		}
		if opts.OnDone != nil {
			opts.OnDone(i, sr)
		}
		res.Steps = append(res.Steps, sr)
		if !sr.OK() {
			return res
		}
	}
	return res
}

func runStep(ctx context.Context, step Step, opts Options) (StepResult, bool, *guard.Evidence) {
	sr := StepResult{Name: step.Name, Run: step.Run}
	started := time.Now()
	fail := func(msg string) (StepResult, bool, *guard.Evidence) {
		sr.Exit, sr.Output, sr.Duration = -1, []byte(msg), time.Since(started)
		return sr, false, nil
	}
	if step.Run == "" {
		return fail("the step has no command\n")
	}
	if strings.TrimSpace(step.Dir) == "" {
		return fail("the step's working directory is missing\n")
	}

	sctx, cancel := context.WithTimeout(ctx, step.Timeout)
	defer cancel()

	bin, args := shellCommand(defaultShellEnv(), step.Run)
	cmd, l, err := launch.Command(opts.Guard, bin, args, step.Dir, step.Env)
	if err != nil {
		return fail(fmt.Sprintf("the step failed to start: %v\n", err))
	}
	cmd.Dir = step.Dir
	cmd.Env = append(shellenv.Environ(), step.Env...)
	launch.SetGroup(cmd)
	// A process the step leaves behind (a build daemon, `server &`) holds the output
	// pipe open after the step's own process exits; Wait stops waiting for it after
	// WaitDelay instead of hanging the run until the timeout, or forever on Windows,
	// where taskkill cannot find an orphaned descendant.
	cmd.WaitDelay = killGrace
	buf := launch.NewTailBuffer(outputCap)
	cmd.Stdout = buf
	cmd.Stderr = buf
	if err := cmd.Start(); err != nil {
		return fail(fmt.Sprintf("the step failed to start: %v\n", err))
	}

	gsess := launch.Attach(l, cmd)
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()

	var waitErr error
	stopped := false
	select {
	case waitErr = <-done:
	case <-sctx.Done():
		stopped = true
		launch.KillGroup(cmd, false)
		select {
		case waitErr = <-done:
		case <-time.After(killGrace):
			launch.KillGroup(cmd, true)
			waitErr = <-done
		}
	}
	if errors.Is(waitErr, exec.ErrWaitDelay) {
		waitErr = nil // the step exited 0; only a leftover process held its output
	}
	usage := gsess.Release(cmd.ProcessState)
	sr.Duration = time.Since(started)
	if stopped && !errors.Is(sctx.Err(), context.DeadlineExceeded) {
		return sr, true, nil
	}
	if usage.Shed != nil {
		return sr, false, usage.Shed
	}

	if cmd.ProcessState != nil {
		sr.Exit = cmd.ProcessState.ExitCode()
	}
	if stopped {
		sr.TimedOut, sr.Exit = true, -1
	} else if waitErr != nil && sr.Exit == 0 {
		sr.Exit = 1
	}
	out := redact.Secrets(buf.String())
	if sr.TimedOut {
		out = withLine(out, fmt.Sprintf("the step timed out after %s", step.Timeout))
	}
	if sr.Exit == 0 && !sr.TimedOut && step.Check != nil {
		if err := step.Check(); err != nil {
			sr.Problem = err.Error()
			out = withLine(out, sr.Problem)
		}
	}
	if usage.OOMKilled {
		out = withLine(out, "the step was killed by the out-of-memory killer")
	}
	sr.Output = []byte(out)
	if parsed, ok := digest.ParseTestOutput(out); ok {
		sr.Passed, sr.Failed, sr.Tests = parsed.Passed, parsed.Failed, parsed.Names
	}
	return sr, false, nil
}

func withLine(s, line string) string {
	if s != "" && !strings.HasSuffix(s, "\n") {
		s += "\n"
	}
	return s + line + "\n"
}

type shellEnv struct {
	goos          string
	detectGitBash func() (string, bool)
	lookPath      func(string) (string, error)
}

func defaultShellEnv() shellEnv {
	return shellEnv{goos: runtime.GOOS, detectGitBash: drivers.DetectGitBash, lookPath: exec.LookPath}
}

// shellCommand chooses the shell and flags that run cmd on the host OS:
//   - Unix: sh -c <cmd>
//   - Windows: Git Bash (-c <cmd>) when installed, else pwsh.exe / powershell.exe
//     (-NoProfile -NonInteractive -Command <cmd>).
func shellCommand(env shellEnv, cmd string) (string, []string) {
	if env.goos == "windows" {
		if bashPath, ok := env.detectGitBash(); ok && bashPath != "" {
			return bashPath, []string{"-c", cmd}
		}
		shell := "powershell.exe"
		if p, err := env.lookPath("pwsh.exe"); err == nil && p != "" {
			shell = p
		} else if p, err := env.lookPath("powershell.exe"); err == nil && p != "" {
			shell = p
		}
		return shell, []string{"-NoProfile", "-NonInteractive", "-Command", cmd}
	}
	return "sh", []string{"-c", cmd}
}

func labelled(name, s string) string {
	if name == "" {
		return s
	}
	return name + ": " + s
}

// labelLines prefixes each non-empty line with "name: " and keeps a trailing newline.
func labelLines(name, s string) string {
	if name == "" || s == "" {
		return s
	}
	trailingNL := strings.HasSuffix(s, "\n")
	lines := strings.Split(strings.TrimSuffix(s, "\n"), "\n")
	var b strings.Builder
	for i, line := range lines {
		if line != "" {
			b.WriteString(name)
			b.WriteString(": ")
			b.WriteString(line)
		}
		if i < len(lines)-1 || trailingNL {
			b.WriteByte('\n')
		}
	}
	return b.String()
}

func capRunes(s string, n int) string {
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[:n-1]) + "…"
}
