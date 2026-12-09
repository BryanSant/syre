package controller

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"

	"github.com/BryanSant/syre/internal/deploy"
	"github.com/BryanSant/syre/internal/fleetapi"
	"github.com/BryanSant/syre/internal/gitutil"
	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/runbook"
	"github.com/BryanSant/syre/internal/textutil"
)

// The runbook domain (internal/runbook) as the hub adapts its legacy core to it, and the
// Orchestrator's surface of it: inspect kind=runbook. Applying one is REST and the web
// app's (docs/design/runbooks.md); approving one is a person's only.

// coreRunbookProjects is runbook.Projects over the hub's projects and repos.
type coreRunbookProjects struct{ h *Hub }

func (c coreRunbookProjects) Project(ctx context.Context, id string) (runbook.Project, error) {
	p, err := c.h.store.GetProject(ctx, id)
	if err != nil {
		return runbook.Project{}, notFoundAs(runbook.ErrNotFound, err)
	}
	return runbook.Project{ID: p.ID, Name: p.Name}, nil
}

func (c coreRunbookProjects) FindProject(ctx context.Context, ref string) (runbook.Project, error) {
	p, err := c.h.resolveProject(ctx, ref)
	if err != nil {
		return runbook.Project{}, notFoundAs(runbook.ErrNotFound, err)
	}
	return runbook.Project{ID: p.ID, Name: p.Name}, nil
}

func (c coreRunbookProjects) FindRepo(ctx context.Context, projectID, ref string) (runbook.Repo, error) {
	r, err := resolveRepoIn(ctx, c.h.store, projectID, ref)
	if err != nil {
		return runbook.Repo{}, notFoundAs(runbook.ErrNotFound, fmt.Errorf("no repo %s in the project: %w", ref, err))
	}
	return runbook.Repo{ID: r.ID, Name: r.Name}, nil
}

// deployEnvironments is runbook.Environments over the deploy domain's environments.
type deployEnvironments struct{ d *deploy.Service }

func (e deployEnvironments) Environment(ctx context.Context, projectID, ref string) (runbook.Environment, error) {
	env, err := e.d.Environment(ctx, projectID, ref)
	if err != nil {
		return runbook.Environment{}, notFoundAs(runbook.ErrNotFound, err, deploy.ErrNotFound)
	}
	return runbook.Environment{ID: env.ID, SID: env.SID, ProjectID: env.ProjectID, Name: env.Name, Production: env.Kind == deploy.KindProduction,
		RequiresApproval: env.RequiresApproval, Targets: slices.Clone(env.Targets)}, nil
}

func (e deployEnvironments) SecretValues(ctx context.Context, envID, name string) (map[string]string, error) {
	v, err := e.d.SecretValues(ctx, envID, name)
	if err != nil {
		return nil, notFoundAs(runbook.ErrNotFound, err, deploy.ErrNotFound)
	}
	return v, nil
}

// coreRunbookMachines is runbook.Machines over the fleet: each machine's OS from its
// facts (os-release ID and VERSION_ID) and the backends it can prove runbooks with.
type coreRunbookMachines struct{ h *Hub }

func (c coreRunbookMachines) machine(id, name, goos, arch, facts string) runbook.Machine {
	m := runbook.Machine{ID: id, Name: name, OS: goos, Arch: arch}
	if f := decodeWorkerFacts(facts); f != nil {
		m.Distro, m.Version, m.ProofBackends = f.OSID, f.OSVersion, f.ProofBackends
	}
	return m
}

func (c coreRunbookMachines) Machine(ctx context.Context, id string) (runbook.Machine, error) {
	w, err := c.h.store.GetWorker(ctx, id)
	if err != nil {
		return runbook.Machine{}, notFoundAs(runbook.ErrNotFound, err)
	}
	return c.machine(w.ID, w.Name, w.OS, w.Arch, w.FactsJSON), nil
}

func (c coreRunbookMachines) Provers(ctx context.Context) ([]runbook.Machine, error) {
	ws, err := c.h.store.ListWorkers(ctx)
	if err != nil {
		return nil, err
	}
	var out []runbook.Machine
	for _, w := range ws {
		if m := c.machine(w.ID, w.Name, w.OS, w.Arch, w.FactsJSON); len(m.ProofBackends) > 0 {
			out = append(out, m)
		}
	}
	return out, nil
}

// runbookRequestMsg says what manage_work action=apply_runbook takes.
const runbookRequestMsg = "apply_runbook needs project, repo (the repo whose .syre/host.toml to apply) and id (the environment)"

// runbookRequest answers manage_work action=apply_runbook: it asks for a repo's latest
// runbook in an environment. It never approves one: an application that waits for a
// person says so.
func (s *FleetService) runbookRequest(ctx context.Context, item fleetapi.WorkItemInput) (any, error) {
	books := s.hub.mods.runbooks
	if books == nil {
		return nil, errors.New("this hub has no runbooks")
	}
	if strings.TrimSpace(item.ID) == "" || strings.TrimSpace(item.Repo) == "" {
		return nil, errors.New(runbookRequestMsg)
	}
	a, err := books.Apply(ctx, runbook.Request{Project: strings.TrimSpace(item.Project),
		Repo: item.Repo, Environment: item.ID, Requester: runbook.RequesterOrchestrator})
	if err != nil {
		return nil, err
	}
	return runbookResult(books.View(ctx, a)), nil
}

// runbookResult is an application as manage_work answers it.
func runbookResult(v runbook.ApplicationView) map[string]any {
	out := map[string]any{"application": v.SID, "repo": v.Repo, "environment": v.Environment, "state": v.State}
	switch v.State {
	case runbook.StateProving:
		out["note"] = "proving on a disposable guest first; then it applies, or waits for a person's approval in Decisions"
	case runbook.StatePlanning, runbook.StateAwaitingApproval:
		out["note"] = "waits for a person's approval in Decisions; you cannot approve it"
	case runbook.StateQueued, runbook.StateApplying, runbook.StateSucceeded, runbook.StateFailed, runbook.StateCanceled:
	}
	if v.Error != "" {
		out["error"] = v.Error
	}
	return out
}

// runbookTargetMsg says what inspect kind=runbook takes.
const runbookTargetMsg = "inspect kind=runbook needs a target: a project or an application (ap…)"

// inspectRunbook answers inspect kind=runbook: a project's runbooks one line each, or an
// application with each target's steps.
func (s *FleetService) inspectRunbook(ctx context.Context, req fleetapi.InspectRequest) (fleetapi.InspectResult, error) {
	books := s.hub.mods.runbooks
	if books == nil {
		return fleetapi.InspectResult{}, &fleetapi.InspectFailure{Status: http.StatusServiceUnavailable, Msg: "this hub has no runbooks"}
	}
	target := strings.TrimSpace(req.Target)
	if target == "" {
		return fleetapi.InspectResult{}, &fleetapi.InspectFailure{Status: http.StatusBadRequest, Msg: runbookTargetMsg}
	}
	res := fleetapi.InspectResult{Target: req.Target, Kind: req.Kind}
	if a, err := books.Application(ctx, target); err == nil {
		applyPage(&res, protocol.PageText(runbookApplicationText(books.View(ctx, a)), req.MaxLines, req.Offset))
		return res, nil
	}
	list, err := books.Runbooks(ctx, target)
	if err != nil {
		return fleetapi.InspectResult{}, &fleetapi.InspectFailure{Status: http.StatusNotFound, Msg: "no runbook application or project " + target}
	}
	applyPage(&res, protocol.PageText(runbookListText(list), req.MaxLines, req.Offset))
	return res, nil
}

// runbookListText is a project's runbooks: "infra@1a2b3c4d5e6f 5 steps (privileged)
// proofs ubuntu:24.04 passed; staging ap7k2m3 succeeded; production ap9x… awaiting_approval".
func runbookListText(list []runbook.RunbookView) string {
	if len(list) == 0 {
		return "runbooks: none (a repo's .syre/host.toml on its default branch)"
	}
	var b strings.Builder
	b.WriteString("runbooks:")
	for _, v := range list {
		rev := v.Revision
		fmt.Fprintf(&b, "\n%s@%s %d steps", v.Repo, gitutil.ShortSHA(rev.SHA), len(rev.Steps))
		if rev.Privileged {
			b.WriteString(" (privileged)")
		}
		if rev.Problem != "" {
			b.WriteString("; cannot apply: " + textutil.Clip(rev.Problem, 80))
		}
		var proofs []string
		for _, p := range v.Proofs {
			proofs = append(proofs, strings.TrimPrefix(p.Image, "docker.io/library/")+" "+string(p.State))
		}
		if len(proofs) > 0 {
			b.WriteString("; proofs " + strings.Join(proofs, ", "))
		}
		for _, a := range v.Applications {
			fmt.Fprintf(&b, "; %s %s %s", a.Environment, a.SID, a.State)
		}
	}
	return b.String()
}

// runbookApplicationText is an application: its line, then each target's steps.
func runbookApplicationText(v runbook.ApplicationView) string {
	var b strings.Builder
	b.WriteString(v.Summary())
	for _, p := range v.Proofs {
		fmt.Fprintf(&b, "\nproof %s %s %s", p.SID, strings.TrimPrefix(p.Image, "docker.io/library/"), p.State)
		if p.Error != "" {
			b.WriteString(": " + textutil.Clip(p.Error, 100))
		}
	}
	for _, t := range v.Targets {
		fmt.Fprintf(&b, "\n%s %s", t.Machine, t.State)
		var steps []string
		for _, st := range t.Steps {
			steps = append(steps, st.Name+" "+string(st.Outcome))
		}
		if len(steps) > 0 {
			b.WriteString(": " + strings.Join(steps, ", "))
		}
		if t.Error != "" {
			b.WriteString("; " + textutil.Clip(t.Error, 120))
		}
	}
	return b.String()
}
