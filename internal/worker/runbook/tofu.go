package runbook

import (
	"context"
	"fmt"
	"maps"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/runbook/spec"
	"github.com/BryanSant/syre/internal/worker/redact"
)

// OpenTofu steps (docs/design/runbooks.md, "OpenTofu steps"). A tofu step's check is
// `tofu plan -detailed-exitcode` of its module (exit 0: nothing to change, the step is
// satisfied; 2: there are changes; anything else: the plan failed), written to a plan
// file; its apply is `tofu apply` of exactly that plan file, and its check runs again
// after (it must find nothing left to change). A plan pass keeps the plan file and
// reports the plan, so a person approves what is applied; the apply of the same
// application then applies the saved plan, which tofu refuses when the infrastructure
// changed since (a stale plan) rather than applying something else. The environment's
// secret set reaches tofu's environment only, and every output is redacted of its values.

// Tofu is the program a tofu step runs (Local maps it to its Tofu binary).
const Tofu = "tofu"

// planFileName is a tofu step's plan file in its plan directory.
func planFileName(step string) string { return step + ".tfplan" }

// tofuEnv is a tofu step's environment: the step, automation mode, and its secret set.
func tofuEnv(st protocol.RunbookStep) []string {
	env := []string{EnvStep + "=" + st.Name, "TF_IN_AUTOMATION=1", "TF_INPUT=0"}
	for _, k := range slices.Sorted(maps.Keys(st.Tofu.Secrets)) {
		env = append(env, k+"="+st.Tofu.Secrets[k])
	}
	return env
}

// tofuVars are the -var arguments of a step, in name order.
func tofuVars(t *protocol.RunbookTofu) []string {
	var out []string
	for _, k := range slices.Sorted(maps.Keys(t.Vars)) {
		out = append(out, "-var="+k+"="+t.Vars[k])
	}
	return out
}

// TofuInit, TofuPlan and TofuApply are a tofu step's commands.
func TofuInit(t *protocol.RunbookTofu) []string {
	argv := []string{Tofu, "init", "-input=false", "-no-color"}
	for _, k := range slices.Sorted(maps.Keys(t.Backend)) {
		argv = append(argv, "-backend-config="+k+"="+t.Backend[k])
	}
	return argv
}

func TofuPlan(t *protocol.RunbookTofu, planFile string) []string {
	argv := []string{Tofu, "plan", "-input=false", "-no-color", "-detailed-exitcode"}
	if planFile != "" {
		argv = append(argv, "-out="+planFile)
	}
	return append(argv, tofuVars(t)...)
}

func TofuApply(planFile string) []string {
	return []string{Tofu, "apply", "-input=false", "-no-color", "-auto-approve", planFile}
}

// redactValues replaces each of values (at least 4 bytes, longest first) in text.
func redactValues(text string, values []string) string {
	vs := slices.Clone(values)
	slices.SortFunc(vs, func(a, b string) int { return len(b) - len(a) })
	for _, v := range vs {
		if len(v) >= 4 {
			text = strings.ReplaceAll(text, v, "[redacted]")
		}
	}
	return text
}

// PlanText is a tofu plan's output as a report carries it: redacted (the step's secret
// values, anything that looks like a credential), its last protocol.RunbookPlanMax bytes.
func PlanText(out []byte, secrets protocol.SecretValues) string {
	s := redact.Secrets(redactValues(strings.ToValidUTF8(string(out), "?"), slices.Collect(maps.Values(secrets))))
	if len(s) > protocol.RunbookPlanMax {
		s = s[len(s)-protocol.RunbookPlanMax:]
		if i := strings.IndexByte(s, '\n'); i >= 0 && i < len(s)-1 {
			s = s[i+1:]
		}
	}
	return s
}

// runTofu runs a tofu step: init, plan (or the approved plan), apply, plan again.
func runTofu(ctx context.Context, r Runner, i int, st protocol.RunbookStep, opts Options, report func(protocol.RunbookStepReport)) protocol.RunbookStepReport {
	start := time.Now().UTC()
	rep := protocol.RunbookStepReport{Index: i, Name: st.Name, Outcome: protocol.RunbookStepRunning, StartedAt: &start}
	report(rep)
	t := st.Tofu
	secrets := slices.Collect(maps.Values(t.Secrets))
	tail := func(out []byte) string { return Tail([]byte(redactValues(string(out), secrets))) }
	end := func(o protocol.RunbookStepOutcome, note string, exit int, out []byte) protocol.RunbookStepReport {
		now := time.Now().UTC()
		rep.Outcome, rep.Note, rep.Exit, rep.FinishedAt = o, note, exit, &now
		rep.DurationMS = now.Sub(start).Milliseconds()
		rep.Tail = tail(out)
		return rep
	}
	timeout := time.Duration(st.TimeoutMS) * time.Millisecond
	if timeout <= 0 {
		timeout = spec.DefaultTimeout
	}
	env := tofuEnv(st)
	run := func(argv []string) Output {
		return r.Run(ctx, Cmd{Exec: argv, Dir: t.Dir, Timeout: timeout, Env: env})
	}
	failed := func(what string, o Output) protocol.RunbookStepReport {
		switch {
		case o.Err != nil:
			return end(protocol.RunbookStepFailed, what+" could not run: "+o.Err.Error(), -1, o.Output)
		case o.TimedOut:
			return end(protocol.RunbookStepFailed, what+" ran over its "+timeout.String()+" timeout", -1, o.Output)
		}
		return end(protocol.RunbookStepFailed, fmt.Sprintf("%s exited %d", what, o.Exit), o.Exit, o.Output)
	}
	planFile := filepath.Join(opts.PlanDir, planFileName(st.Name))
	if opts.PlanDir == "" {
		planFile = ".syre-" + planFileName(st.Name)
	}
	if init := run(TofuInit(t)); init.Err != nil || init.TimedOut || init.Exit != 0 {
		return failed("tofu init", init)
	}
	saved, approved := opts.Saved[st.Name]
	if approved && !opts.Plan {
		// What a person approved is applied: the plan the plan pass kept.
		rep.Plan = saved
	} else {
		plan := run(TofuPlan(t, planFile))
		switch {
		case plan.Err != nil || plan.TimedOut:
			return failed("tofu plan", plan)
		case plan.Exit == 0:
			rep.Plan = PlanText(plan.Output, t.Secrets)
			return end(protocol.RunbookStepSatisfied, "", 0, nil)
		case plan.Exit != 2:
			return failed("tofu plan", plan)
		}
		rep.Plan = PlanText(plan.Output, t.Secrets)
		if opts.Plan {
			return end(protocol.RunbookStepPlanned, "tofu plan has changes; a person approves them before they are applied", 2, nil)
		}
	}
	ap := run(TofuApply(planFile))
	if ap.Err != nil || ap.TimedOut || ap.Exit != 0 {
		rep := failed("tofu apply", ap)
		if approved && strings.Contains(strings.ToLower(string(ap.Output)), "stale") {
			rep.Note = "the infrastructure changed since the plan a person approved (tofu calls the plan stale); apply the runbook again to plan anew"
		}
		return rep
	}
	after := run(TofuPlan(t, ""))
	if after.Err != nil || after.TimedOut || after.Exit != 0 {
		out := append(append([]byte{}, ap.Output...), after.Output...)
		return end(protocol.RunbookStepFailed, "tofu apply exited 0 but tofu plan still finds changes", after.Exit, out)
	}
	return end(protocol.RunbookStepApplied, "", 0, ap.Output)
}
