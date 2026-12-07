package runbook

import (
	"context"
	"fmt"
	"time"

	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/runbook/spec"
)

// Recheck runs the checks of a runbook's steps through r again and applies nothing: a
// maintenance drift check (docs/design/maintenance.md). Each step the host is for is
// satisfied (its check passes) or failed (it no longer does, or its check could not run);
// the others are skipped. Privileged checks run as root like an apply's, so a host where
// sudo would ask for a password answers an error before any check runs.
func Recheck(ctx context.Context, r Runner, steps []protocol.RunbookStep) ([]protocol.RunbookStepReport, error) {
	host, err := r.Host(ctx)
	if err != nil {
		return nil, fmt.Errorf("could not read what this host is: %w", err)
	}
	out := make([]protocol.RunbookStepReport, len(steps))
	needRoot := false
	for i, st := range steps {
		out[i] = protocol.RunbookStepReport{Index: i, Name: st.Name, Outcome: protocol.RunbookStepPending}
		req := spec.Requires{OS: st.Requires.OS, Arch: st.Requires.Arch, Distro: st.Requires.Distro, Version: st.Requires.Version}
		if why := req.Unmet(host); why != "" {
			out[i].Outcome, out[i].Note = protocol.RunbookStepSkipped, "not for this host: "+why
			continue
		}
		if st.Kind == protocol.RunbookStepTofu {
			out[i].Outcome, out[i].Note = protocol.RunbookStepSkipped, "a tofu step's drift is its plan, which an apply of the runbook shows"
			continue
		}
		needRoot = needRoot || st.Privileged
	}
	if needRoot {
		if err := r.Elevate(ctx); err != nil {
			return nil, err
		}
	}
	for i, st := range steps {
		if out[i].Outcome == protocol.RunbookStepSkipped {
			continue
		}
		if ctx.Err() != nil {
			return nil, fmt.Errorf("stopped before step %s: %w", st.Name, context.Cause(ctx))
		}
		start := time.Now().UTC()
		res := r.Run(ctx, Cmd{Shell: st.Check, Privileged: st.Privileged, Timeout: spec.CheckTimeout, Env: []string{EnvStep + "=" + st.Name}})
		end := time.Now().UTC()
		rep := protocol.RunbookStepReport{Index: i, Name: st.Name, Exit: res.Exit, DurationMS: end.Sub(start).Milliseconds(),
			StartedAt: &start, FinishedAt: &end}
		switch {
		case res.Err != nil:
			rep.Outcome, rep.Note, rep.Tail = protocol.RunbookStepFailed, "the check could not run: "+res.Err.Error(), Tail(res.Output)
		case res.TimedOut:
			rep.Outcome, rep.Note, rep.Tail = protocol.RunbookStepFailed, "the check timed out", Tail(res.Output)
		case res.Exit != 0:
			rep.Outcome, rep.Note, rep.Tail = protocol.RunbookStepFailed, fmt.Sprintf("no longer satisfied: the check exits %d", res.Exit), Tail(res.Output)
		default:
			rep.Outcome = protocol.RunbookStepSatisfied
		}
		out[i] = rep
	}
	return out, nil
}
