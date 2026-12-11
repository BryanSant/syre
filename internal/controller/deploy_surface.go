package controller

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"

	"github.com/BryanSant/syre/internal/deploy"
	"github.com/BryanSant/syre/internal/events"
	"github.com/BryanSant/syre/internal/fleetapi"
	"github.com/BryanSant/syre/internal/gitutil"
	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/textutil"
)

// The Orchestrator's surface of the deploy domain (internal/deploy): manage_work
// action=promote|rollback (which ask for a deploy and never approve one), inspect
// kind=deploy, and the deploy_awaiting_approval and deploy_rolled_back pulse triggers.
// All of it calls the domain's Service or reads its events.

// onDeployRequested subscribes to deploy.DeployRequested: a deploy waiting for a
// person's approval is a pulse trigger (the Orchestrator can tell the user; it cannot
// approve). A redelivered event records the trigger again, which is harmless.
func (h *Hub) onDeployRequested(ctx context.Context, _ events.Meta, ev deploy.DeployRequested) error {
	if !ev.AwaitsApproval() {
		return nil
	}
	h.recordProjectPulse(ctx, protocol.PulseTriggerDeployAwaitingApproval, ev.ProjectID, "",
		fmt.Sprintf("%s → %s (%s)", ev.ReleaseSID, ev.Environment, ev.DeploySID))
	return nil
}

// onDeployFinished subscribes to deploy.DeployFinished: a deploy that failed or was rolled
// back is a pulse trigger.
func (h *Hub) onDeployFinished(ctx context.Context, _ events.Meta, ev deploy.DeployFinished) error {
	switch ev.State {
	case protocol.DeployRolledBack, protocol.DeployFailed:
	case protocol.DeploySucceeded, protocol.DeployCanceled, protocol.DeployAwaitingApproval, protocol.DeployQueued,
		protocol.DeployApplying, protocol.DeployHealthCheck:
		return nil
	default:
		return nil
	}
	s := fmt.Sprintf("%s in %s (%s)", ev.ReleaseSID, ev.Environment, ev.DeploySID)
	if ev.State == protocol.DeployFailed {
		s += " failed to apply"
	}
	if ev.Error != "" {
		s += ": " + textutil.Clip(ev.Error, 120)
	}
	h.recordProjectPulse(ctx, protocol.PulseTriggerDeployRolledBack, ev.ProjectID, "", s)
	return nil
}

// recordProjectPulse records a project-level pulse trigger (a deploy, incident,
// pipeline or maintenance event), named for its project, on workerID when one ran it.
func (h *Hub) recordProjectPulse(ctx context.Context, kind protocol.PulseTriggerKind, projectID, workerID, summary string) {
	meta := pulseTriggerMeta{Kind: kind, ProjectID: projectID, ProjectLevel: true, Summary: summary}
	if p, err := h.store.GetProject(ctx, projectID); err == nil {
		meta.ProjectName = p.Name
	}
	h.recordPulseTrigger(ctx, meta, workerID, "", "")
}

// deployRequest answers manage_work action=promote|rollback for one item: project names
// the project, id the environment. It asks for a deploy; a person approves it where the
// environment requires approval.
func (s *FleetService) deployRequest(ctx context.Context, action string, item fleetapi.WorkItemInput) (any, error) {
	deps := s.hub.mods.deploys
	if deps == nil {
		return nil, errors.New("this hub does not deploy")
	}
	env := strings.TrimSpace(item.ID)
	if env == "" {
		return nil, fmt.Errorf("%s needs id: the environment (and project when id is its name)", action)
	}
	project := strings.TrimSpace(item.Project)
	var (
		d   deploy.Deploy
		err error
	)
	if action == "promote" {
		d, err = deps.Promote(ctx, project, env, deploy.RequesterOrchestrator)
	} else {
		d, err = deps.Rollback(ctx, project, env, deploy.RequesterOrchestrator)
	}
	if err != nil {
		return nil, err
	}
	return deployResult(deps.View(ctx, d)), nil
}

// deployResult is a deploy as manage_work answers it.
func deployResult(v deploy.DeployView) map[string]any {
	out := map[string]any{"deploy": v.SID, "release": v.ReleaseSID, "environment": v.Environment, "state": v.State}
	if v.State == protocol.DeployAwaitingApproval {
		out["note"] = "waits for a person's approval in Decisions; you cannot approve it"
	}
	if v.Error != "" {
		out["error"] = v.Error
	}
	return out
}

// deployListLimit bounds the deploys inspect lists.
const deployListLimit = 10

// inspectDeploy answers inspect kind=deploy: one deploy (target a deploy's id or sid) or
// release (a release's), else a project's environments, repo heads and recent deploys.
func (s *FleetService) inspectDeploy(ctx context.Context, req fleetapi.InspectRequest) (fleetapi.InspectResult, error) {
	deps := s.hub.mods.deploys
	if deps == nil {
		return fleetapi.InspectResult{}, &fleetapi.InspectFailure{Status: http.StatusServiceUnavailable, Msg: "this hub does not deploy"}
	}
	res := fleetapi.InspectResult{Target: req.Target, Kind: req.Kind}
	target := strings.TrimSpace(req.Target)
	if target == "" {
		return fleetapi.InspectResult{}, &fleetapi.InspectFailure{Status: http.StatusBadRequest, Msg: "inspect kind=deploy needs a target: a project, a deploy or a release"}
	}
	if d, err := deps.Deploy(ctx, target); err == nil {
		fleetapi.ApplyPage(&res, protocol.PageText(s.hub.deployText(ctx, deps.View(ctx, d)), req.MaxLines, req.Offset))
		return res, nil
	}
	if rel, err := deps.Release(ctx, target); err == nil {
		fleetapi.ApplyPage(&res, protocol.PageText(releaseText(rel), req.MaxLines, req.Offset))
		return res, nil
	}
	proj, err := deps.FindProject(ctx, target)
	if err != nil {
		return fleetapi.InspectResult{}, &fleetapi.InspectFailure{Status: http.StatusNotFound, Msg: "no deploy, release or project " + target}
	}
	text, err := s.hub.projectDeployText(ctx, deps, proj)
	if err != nil {
		return fleetapi.InspectResult{}, err
	}
	fleetapi.ApplyPage(&res, protocol.PageText(text, req.MaxLines, req.Offset))
	return res, nil
}

// deployText is one deploy for inspect: where, why, its state on each target, what it
// changes, and the failing service's log tail (its end).
func (h *Hub) deployText(ctx context.Context, v deploy.DeployView) string {
	var b strings.Builder
	fmt.Fprintf(&b, "deploy: %s %s → %s (%s, by %s)", v.SID, v.ReleaseSID, v.Environment, v.Trigger, v.Requester)
	b.WriteString("\nstate: " + string(v.State))
	if v.Approver != "" {
		b.WriteString(", approved by " + v.Approver)
	}
	if v.FromReleaseSID != "" {
		b.WriteString("; from " + v.FromReleaseSID)
	}
	var tail string
	if len(v.Targets) > 0 {
		parts := make([]string, 0, len(v.Targets))
		for _, t := range v.Targets {
			p := t.Machine + " " + string(t.State)
			if t.Health != "" {
				p += " health " + string(t.Health)
			}
			if t.Error != "" {
				p += ": " + textutil.Clip(t.Error, 120)
			}
			parts = append(parts, p)
			if tail == "" && t.LogTail != "" {
				tail = t.LogTail
			}
		}
		b.WriteString("\ntargets: " + strings.Join(parts, "; "))
	}
	if g := v.GitOps; g != nil {
		b.WriteString("\ngitops: ")
		switch {
		case g.Commit != "":
			b.WriteString("commit " + gitutil.ShortSHA(g.Commit))
			if g.Unchanged {
				b.WriteString(" (already pinned)")
			}
		case g.Error != "":
			fmt.Fprintf(&b, "try %d failed: %s", g.Attempts, textutil.Clip(g.Error, 120))
		}
		if a := g.Argo; a != nil {
			fmt.Fprintf(&b, "; argo %s %s at %s", a.Sync, a.Health, gitutil.ShortSHA(a.Revision))
		}
		if g.RollbackCommit != "" {
			b.WriteString("; rolled back by " + gitutil.ShortSHA(g.RollbackCommit))
		}
	}
	if len(v.Commits) > 0 {
		parts := make([]string, 0, len(v.Commits))
		for _, c := range v.Commits {
			p := c.Repo + " "
			if c.From != "" && c.From != c.To {
				p += gitutil.ShortSHA(c.From) + ".."
			}
			p += gitutil.ShortSHA(c.To) + " (" + c.RunSID + " passed)"
			if c.From == c.To {
				p += " unchanged"
			}
			parts = append(parts, p)
		}
		b.WriteString("\ncommits: " + strings.Join(parts, "; "))
	}
	if len(v.Services) > 0 {
		parts := make([]string, 0, len(v.Services))
		for _, sv := range v.Services {
			parts = append(parts, sv.Name+" "+string(sv.Change))
		}
		b.WriteString("\nservices: " + strings.Join(parts, ", "))
	}
	if v.Error != "" {
		b.WriteString("\nerror: " + textutil.Clip(v.Error, 200))
	}
	if tail != "" {
		b.WriteString("\nlog tail:\n" + lastLines(tail, 6, 480))
	}
	return b.String()
}

// lastLines is the end of s: at most n lines and max bytes.
func lastLines(s string, n, max int) string {
	lines := strings.Split(strings.TrimRight(s, "\n"), "\n")
	if len(lines) > n {
		lines = lines[len(lines)-n:]
	}
	return textutil.TailBytes(strings.Join(lines, "\n"), max)

}

// releaseText is one release for inspect.
func releaseText(rel deploy.Release) string {
	var b strings.Builder
	fmt.Fprintf(&b, "release: %s %s", rel.SID, rel.CreatedAt.Local().Format("01-02 15:04"))
	parts := make([]string, 0, len(rel.Repos))
	for _, r := range rel.Repos {
		parts = append(parts, r.Repo+"@"+gitutil.ShortSHA(r.SHA)+" ("+r.RunSID+")")
	}
	b.WriteString("\nrepos: " + strings.Join(parts, "; "))
	parts = parts[:0]
	short := func(dg string) string {
		if len(dg) > len("sha256:")+12 {
			return dg[:len("sha256:")+12]
		}
		return dg
	}
	for _, sv := range rel.Services {
		switch sv.Kind {
		case protocol.ServiceCompose:
			imgs := make([]string, 0, len(sv.Images))
			for _, im := range sv.Images {
				imgs = append(imgs, im.Service+"="+im.Name+"@"+short(im.Digest))
			}
			parts = append(parts, sv.Name+" compose "+strings.Join(imgs, ","))
		case protocol.ServiceImage:
			for _, im := range sv.Images {
				parts = append(parts, sv.Name+" image "+im.Name+"@"+short(im.Digest))
			}
		case protocol.ServiceBinary, protocol.ServiceStatic:
			parts = append(parts, sv.Name+" "+sv.Artifact.Name+" "+short(sv.Artifact.Digest))
		}
	}
	b.WriteString("\nservices: " + strings.Join(parts, "; "))
	return b.String()
}

// projectDeployText is a project's deploy state for inspect: each environment with the
// release it runs and its targets, the repo heads a release is built from (with why one
// cannot be), and the recent deploys.
func (h *Hub) projectDeployText(ctx context.Context, deps *deploy.Service, proj deploy.Project) (string, error) {
	var b strings.Builder
	envs, err := deps.Environments(ctx, proj.ID)
	if err != nil {
		return "", err
	}
	if len(envs) == 0 {
		b.WriteString("environments: none (Settings → Environments)")
	}
	for _, e := range envs {
		v := deps.EnvironmentView(ctx, e)
		approval := "auto"
		if e.RequiresApproval {
			approval = "approval"
		}
		names := make([]string, 0, len(v.Targets))
		for _, t := range v.Targets {
			names = append(names, t.Name)
		}
		where := cmp.Or(strings.Join(names, ","), "no machines")
		if g := e.GitOps; e.Deployer == deploy.DeployerGitOps && g != nil {
			where = "gitops " + cmp.Or(g.Repo, g.URL) + "@" + g.Branch
		}
		fmt.Fprintf(&b, "env %s (%s, %s) on %s: runs %s", e.Name, e.Kind, approval, where, cmp.Or(v.CurrentReleaseSID, "nothing"))
		b.WriteString("\n")
	}
	if heads, err := deps.Heads(ctx, proj.ID); err == nil {
		for _, hd := range heads {
			if hd.DeployFile == "" && hd.Problem == "" {
				continue
			}
			state := protocol.PipelineFailed
			if hd.Passed {
				state = protocol.PipelinePassed
			}
			fmt.Fprintf(&b, "head %s@%s %s (%s)", hd.Repo, gitutil.ShortSHA(hd.SHA), state, hd.RunSID)
			if hd.Problem != "" {
				b.WriteString(": " + textutil.Clip(hd.Problem, 160))
			}
			b.WriteString("\n")
		}
	}
	ds, err := deps.Deploys(ctx, deploy.DeployFilter{ProjectID: proj.ID, Limit: deployListLimit})
	if err != nil {
		return "", err
	}
	if len(ds) > 0 {
		envName := map[string]string{}
		for _, e := range envs {
			envName[e.ID] = e.Name
		}
		b.WriteString("deploys:")
		for _, d := range ds {
			rel := ""
			if r, err := deps.Release(ctx, d.ReleaseID); err == nil {
				rel = r.SID
			}
			fmt.Fprintf(&b, "\n%s %s → %s %s %s", d.SID, rel, envName[d.EnvironmentID], d.State, d.CreatedAt.Local().Format("01-02 15:04"))
		}
	}
	return strings.TrimRight(b.String(), "\n"), nil
}

// deploy is manage_work promote and rollback: it runs the batch's deploy action on the item.
func (b *workBatch) deploy(ctx context.Context, item fleetapi.WorkItemInput) (any, error) {
	return b.svc.deployRequest(ctx, string(b.action), item)
}
