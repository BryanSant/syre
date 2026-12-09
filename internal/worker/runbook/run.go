// Package runbook is the runbook domain's syred side (docs/design/runbooks.md;
// docs/design/modules.md). It applies a runbook the hub sends (runbook.apply) to the
// machine it runs on, and proves one (runbook.prove) on a disposable guest: a fresh
// guest of the targets' OS that the runbook is applied to twice, the second pass having
// to find every step already satisfied. Either way the steps run through one loop
// (Apply): check, apply when the check fails, check again; the first failure stops the
// run. Only this deterministic code touches a host (decision 3: syred applies, agents
// author); scripts arrive in the message, pinned by digest, and are written only when
// they match.
package runbook

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/BryanSant/syre/internal/gitutil"
	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/runbook/spec"
	"github.com/BryanSant/syre/internal/worker/redact"
)

// Cmd is one command of a step: its check (a shell command line), its apply script (a
// path among the runbook's scripts), or a program and its arguments (a tofu step's
// `tofu init`, `plan`, `apply`) run in Dir, a directory among the scripts'. Exactly one
// of Shell, Script and Exec is set.
type Cmd struct {
	Shell  string
	Script string
	Exec   []string
	Dir    string
	// Privileged runs it as root.
	Privileged bool
	Timeout    time.Duration
	// Env are extra KEY=VALUE entries.
	Env []string
}

// Output is how a command ended. Exit is -1 when it did not start (Err says why) or
// timed out.
type Output struct {
	Exit     int
	Output   []byte
	TimedOut bool
	Err      error
}

// Runner runs a runbook's commands somewhere: on this machine (a target) or in a
// disposable guest (a proof). Tests use a fake.
type Runner interface {
	// Host is where the commands run, for the steps' requires.
	Host(ctx context.Context) (spec.Host, error)
	// Elevate says why privileged commands cannot run there (nil: they can). It is asked
	// before any step runs, so a host without passwordless sudo changes nothing.
	Elevate(ctx context.Context) error
	// Prepare puts the scripts where Run finds them (their content already matched
	// their digests).
	Prepare(ctx context.Context, scripts []protocol.RunbookScript) error
	// Run runs one command to its end, its timeout, or ctx's cancellation.
	Run(ctx context.Context, c Cmd) Output
}

// Digest is "sha256:<hex>" of b: a script's pin.
func Digest(b []byte) string {
	sum := sha256.Sum256(b)
	return "sha256:" + hex.EncodeToString(sum[:])
}

// VerifyScripts checks every script the steps name is there, once, matching its digest.
func VerifyScripts(steps []protocol.RunbookStep, scripts []protocol.RunbookScript) error {
	have := map[string]bool{}
	var paths []string
	for _, s := range scripts {
		if s.Path == "" || spec.ScriptPath(s.Path) != s.Path || strings.HasPrefix(s.Path, "../") || strings.HasPrefix(s.Path, "/") {
			return fmt.Errorf("script %q is not a clean repo path", s.Path)
		}
		if have[s.Path] {
			return fmt.Errorf("script %s is sent twice", s.Path)
		}
		if got := Digest([]byte(s.Content)); got != s.Digest {
			return fmt.Errorf("script %s does not match its digest (%s, the hub pinned %s); nothing was run", s.Path, short(got), short(s.Digest))
		}
		have[s.Path] = true
		paths = append(paths, s.Path)
	}
	for _, st := range steps {
		// A step's name names its kept plan files (planFileName).
		if err := gitutil.ValidatePathSegment(st.Name); err != nil {
			return fmt.Errorf("step name: %w", err)
		}
		switch st.Kind {
		case protocol.RunbookStepTofu:
			if st.Tofu == nil || !slices.ContainsFunc(paths, func(p string) bool { return spec.InDir(p, st.Tofu.Dir) }) {
				return fmt.Errorf("step %s is a tofu module whose files were not sent", st.Name)
			}
		case protocol.RunbookStepScript:
			if !have[st.Apply] {
				return fmt.Errorf("step %s names script %s, which was not sent", st.Name, st.Apply)
			}
		default:
			return fmt.Errorf("step %s is of kind %q, which this syred does not run", st.Name, st.Kind)
		}
	}
	return nil
}

func short(d string) string {
	if i := strings.IndexByte(d, ':'); i >= 0 && len(d) > i+13 {
		return d[:i+13]
	}
	return d
}

// Env names the scripts and checks see: the step, the directory the scripts are in, and
// the unprivileged user the runbook is applied for (syred's user on a host, the guest's
// user in a proof), which a privileged step names when it sets something up for it
// (lingering, a home directory).
const (
	EnvStep = "SYRE_RUNBOOK_STEP"
	EnvDir  = "SYRE_RUNBOOK_DIR"
	EnvUser = "SYRE_RUNBOOK_USER"
)

// Options change how Apply runs a runbook.
type Options struct {
	// Plan is a plan pass: every step's check runs and nothing is applied; a step whose
	// check finds work is planned (a tofu step's plan file is kept in PlanDir, its plan in
	// the report).
	Plan bool
	// PlanDir holds the tofu steps' plan files (<step>.tfplan): kept from a plan pass for
	// the apply of the same application ("": the module's own directory, not kept).
	PlanDir string
	// Saved are the plans a plan pass of this application made and a person approved (by
	// step): a tofu step applies its saved plan file instead of planning anew.
	Saved map[string]string
	// Guest is a proof on a disposable guest: tofu steps are skipped (they change
	// infrastructure, not the host, and are planned on the target instead).
	Guest bool
}

// Apply runs steps through r: for each step whose requires the host meets, its check;
// when that fails, its apply script, then the check again. The first failure stops the
// run (the steps after it are skipped). report sees every step as it moves (pending,
// running, its outcome); the result lists every step. Output tails are redacted.
func Apply(ctx context.Context, r Runner, steps []protocol.RunbookStep, scripts []protocol.RunbookScript,
	report func(protocol.RunbookStepReport)) protocol.RunbookResult {
	return ApplyWith(ctx, r, steps, scripts, Options{}, report)
}

// ApplyWith is Apply with options: a plan pass, kept and saved tofu plans, a guest.
func ApplyWith(ctx context.Context, r Runner, steps []protocol.RunbookStep, scripts []protocol.RunbookScript, opts Options,
	report func(protocol.RunbookStepReport)) protocol.RunbookResult {
	started := time.Now().UTC()
	res := protocol.RunbookResult{StartedAt: started}
	if report == nil {
		report = func(protocol.RunbookStepReport) {}
	}
	fail := func(msg, note string) protocol.RunbookResult {
		res.Outcome, res.Error, res.FinishedAt = protocol.RunbookFailed, msg, time.Now().UTC()
		for i := range res.Steps {
			if !res.Steps[i].Outcome.Final() {
				res.Steps[i].Outcome, res.Steps[i].Note = protocol.RunbookStepSkipped, "not run: "+note
			}
		}
		return res
	}
	res.Steps = make([]protocol.RunbookStepReport, len(steps))
	for i, st := range steps {
		res.Steps[i] = protocol.RunbookStepReport{Index: i, Name: st.Name, Outcome: protocol.RunbookStepPending}
	}
	if err := VerifyScripts(steps, scripts); err != nil {
		return fail(err.Error(), "the runbook was refused")
	}
	host, err := r.Host(ctx)
	if err != nil {
		return fail("could not read what this host is: "+err.Error(), "the runbook was refused")
	}
	// Which steps run here, decided before anything runs.
	needRoot := false
	for i, st := range steps {
		req := spec.Requires{OS: st.Requires.OS, Arch: st.Requires.Arch, Distro: st.Requires.Distro, Version: st.Requires.Version}
		if why := req.Unmet(host); why != "" {
			res.Steps[i].Outcome, res.Steps[i].Note = protocol.RunbookStepSkipped, "not for this host: "+why
			continue
		}
		if opts.Guest && st.Kind == protocol.RunbookStepTofu {
			res.Steps[i].Outcome, res.Steps[i].Note = protocol.RunbookStepSkipped, "a tofu step changes infrastructure, not the host: "+
				"it is planned on the target before a person approves it, never applied from a guest"
			continue
		}
		needRoot = needRoot || st.Privileged
	}
	for _, s := range res.Steps {
		report(s)
	}
	if needRoot {
		if err := r.Elevate(ctx); err != nil {
			return fail(err.Error(), "privileged steps cannot run here")
		}
	}
	if err := r.Prepare(ctx, scripts); err != nil {
		return fail("could not write the scripts: "+err.Error(), "the scripts could not be written")
	}
	for i, st := range steps {
		if res.Steps[i].Outcome == protocol.RunbookStepSkipped {
			continue
		}
		if ctx.Err() != nil {
			return fail("stopped before step "+st.Name+": "+context.Cause(ctx).Error(), "stopped")
		}
		var out protocol.RunbookStepReport
		switch st.Kind {
		case protocol.RunbookStepTofu:
			out = runTofu(ctx, r, i, st, opts, report)
		case protocol.RunbookStepScript:
			out = runStep(ctx, r, i, st, opts.Plan, report)
		}
		res.Steps[i] = out
		report(out)
		if out.Outcome == protocol.RunbookStepFailed {
			return fail("step "+st.Name+" failed: "+out.Note, "step "+st.Name+" failed")
		}
	}
	res.Outcome, res.FinishedAt = protocol.RunbookSucceeded, time.Now().UTC()
	return res
}

// runStep runs one step: check, apply, check (a plan pass: the check only).
func runStep(ctx context.Context, r Runner, i int, st protocol.RunbookStep, plan bool, report func(protocol.RunbookStepReport)) protocol.RunbookStepReport {
	start := time.Now().UTC()
	rep := protocol.RunbookStepReport{Index: i, Name: st.Name, Outcome: protocol.RunbookStepRunning, StartedAt: &start}
	report(rep)
	end := func(o protocol.RunbookStepOutcome, note string, exit int, out []byte) protocol.RunbookStepReport {
		now := time.Now().UTC()
		rep.Outcome, rep.Note, rep.Exit, rep.FinishedAt = o, note, exit, &now
		rep.DurationMS = now.Sub(start).Milliseconds()
		rep.Tail = Tail(out)
		return rep
	}
	env := []string{EnvStep + "=" + st.Name}
	check := Cmd{Shell: st.Check, Privileged: st.Privileged, Timeout: spec.CheckTimeout, Env: env}
	before := r.Run(ctx, check)
	if before.Err != nil {
		return end(protocol.RunbookStepFailed, "the check could not run: "+before.Err.Error(), -1, before.Output)
	}
	if before.Exit == 0 && !before.TimedOut {
		return end(protocol.RunbookStepSatisfied, "", 0, nil)
	}
	if plan {
		return end(protocol.RunbookStepPlanned, "its check fails: applying runs "+st.Apply, 0, before.Output)
	}
	timeout := time.Duration(st.TimeoutMS) * time.Millisecond
	if timeout <= 0 {
		timeout = spec.DefaultTimeout
	}
	ap := r.Run(ctx, Cmd{Script: st.Apply, Privileged: st.Privileged, Timeout: timeout, Env: env})
	switch {
	case ap.Err != nil:
		return end(protocol.RunbookStepFailed, "the script could not run: "+ap.Err.Error(), -1, ap.Output)
	case ap.TimedOut:
		return end(protocol.RunbookStepFailed, "the script ran over its "+timeout.String()+" timeout", -1, ap.Output)
	case ap.Exit != 0:
		return end(protocol.RunbookStepFailed, fmt.Sprintf("the script exited %d", ap.Exit), ap.Exit, ap.Output)
	}
	after := r.Run(ctx, check)
	if after.Err != nil || after.TimedOut || after.Exit != 0 {
		out := append(append([]byte{}, ap.Output...), after.Output...)
		return end(protocol.RunbookStepFailed, "the script exited 0 but the check still fails", 0, out)
	}
	return end(protocol.RunbookStepApplied, "", 0, ap.Output)
}

// Tail is the last protocol.RunbookTailMax bytes of out, redacted.
func Tail(out []byte) string {
	s := redact.Secrets(strings.ToValidUTF8(string(out), "?"))
	if len(s) > protocol.RunbookTailMax {
		s = s[len(s)-protocol.RunbookTailMax:]
		if i := strings.IndexByte(s, '\n'); i >= 0 && i < len(s)-1 {
			s = s[i+1:]
		}
	}
	return s
}
