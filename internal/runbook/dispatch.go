package runbook

import (
	"cmp"
	"context"
	"fmt"
	"slices"
	"time"

	"github.com/BryanSant/syre/internal/fleet"
	"github.com/BryanSant/syre/internal/protocol"
)

// Running proofs and applications on machines through the fleet.Dispatcher. A queued
// proof is placed on a machine that reports a proof backend, as work of class pipeline
// (it runs a repo's code, in a guest; serving machines never take one). A queued target
// is placed on its machine as work of class deploy (it changes a host of an environment,
// as a deploy does). Each holds a slot while it runs.

// Peak memory of a proof (a guest and what the runbook installs in it) and of an apply.
const (
	provePeakMB = 2048
	applyPeakMB = 256
)

// MaxRefusals is how many machines may refuse a proof before it ends in error.
const MaxRefusals = 3

// ProofSubject and TargetSubject name work in the placement log and as slot holders.
func ProofSubject(id string) string { return "runbook-proof:" + id }

func TargetSubject(appID, machine string) string { return "runbook:" + appID + ":" + machine }

// Schedule places queued proofs, then queued targets, oldest first (fleet.Queue). One
// application applies in an environment at a time.
func (s *Service) Schedule(ctx context.Context, p fleet.Placer) {
	s.scheduleProofs(ctx, p)
	s.scheduleTargets(ctx, p)
}

func (s *Service) scheduleProofs(ctx context.Context, p fleet.Placer) {
	queued, err := s.store.ListProofs(ctx, "", protocol.ProofQueued)
	if err != nil || len(queued) == 0 {
		return
	}
	provers, err := s.machines.Provers(ctx)
	if err != nil {
		return
	}
	for _, pr := range queued {
		if ctx.Err() != nil {
			return
		}
		proj, err := s.projects.Project(ctx, pr.ProjectID)
		if err != nil {
			continue
		}
		for _, m := range provers {
			if pr.Arch != "" && m.Arch != pr.Arch {
				continue
			}
			ask := fleet.Ask{Subject: ProofSubject(pr.ID), Seed: pr.ID, Work: protocol.WorkPipeline,
				Requires: fleet.Requires{Machine: m.ID, Arch: pr.Arch}, Hold: proj.Name + " runbook proof",
				ProjectID: pr.ProjectID, RepoID: pr.RepoID, PeakMB: provePeakMB}
			placed := p.Place(ctx, ask, func(pl fleet.Placement) bool {
				if pl.Machine.ID != m.ID {
					return false
				}
				return s.startProof(ctx, pr, m.ID)
			})
			if placed {
				break
			}
		}
	}
}

// startProof claims a proof and sends it runbook.prove.
func (s *Service) startProof(ctx context.Context, pr Proof, machine string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	rev, err := s.store.GetRevision(ctx, pr.RevisionID)
	if err != nil {
		return false
	}
	if ok, err := s.store.ClaimProof(ctx, pr.ID, machine, time.Now().UTC()); err != nil || !ok {
		return false
	}
	msg := protocol.RunbookProve{ProofID: pr.ID, ProofSID: pr.SID, Image: pr.Image, Arch: pr.Arch, Digest: pr.Digest,
		Steps: rev.Steps, Scripts: wireScripts(rev.Scripts)}
	s.markActive(ProofActiveKind, machine, pr.ID)
	if err := s.fleet.Send(machine, protocol.MsgRunbookProve, msg); err != nil {
		s.forget(ProofActiveKind, machine, pr.ID)
		if err := s.store.RequeueProof(ctx, pr.ID, false); err != nil {
			s.logger.Warn("requeue a runbook proof failed", "proof", pr.SID, "err", err)
		}
		return false
	}
	s.logger.Info("runbook proof sent", "proof", pr.SID, "machine", machine, "image", pr.Image)
	s.broadcastProof(ctx, pr.ID)
	return true
}

// withSecrets is steps with each tofu step's secret set's values, decrypted now for one
// runbook.apply (copies: the revision never holds a value).
func (s *Service) withSecrets(ctx context.Context, a Application, steps []protocol.RunbookStep) ([]protocol.RunbookStep, error) {
	out := slices.Clone(steps)
	for i, st := range out {
		if st.Kind != protocol.RunbookStepTofu || st.Tofu == nil || st.Tofu.SecretSet == "" {
			continue
		}
		vals, err := s.envs.SecretValues(ctx, a.EnvironmentID, st.Tofu.SecretSet)
		if err != nil {
			return nil, fmt.Errorf("step %s reads secret set %s: %w", st.Name, st.Tofu.SecretSet, err)
		}
		t := *st.Tofu
		t.Secrets = protocol.SecretValues(vals)
		out[i].Tofu = &t
	}
	return out, nil
}

func wireScripts(in []Script) []protocol.RunbookScript {
	out := make([]protocol.RunbookScript, len(in))
	for i, sc := range in {
		out[i] = protocol.RunbookScript{Path: sc.Path, Digest: sc.Digest, Content: sc.Content}
	}
	return out
}

func (s *Service) scheduleTargets(ctx context.Context, p fleet.Placer) {
	queued, err := s.store.ListTargets(ctx, "", TargetQueued)
	if err != nil || len(queued) == 0 {
		return
	}
	apps := map[string]Application{}
	var order []string
	for _, t := range queued {
		if _, ok := apps[t.ApplicationID]; ok {
			continue
		}
		a, err := s.store.GetApplication(ctx, t.ApplicationID)
		if err != nil || (a.State != StateQueued && a.State != StateApplying && a.State != StatePlanning) {
			continue
		}
		apps[a.ID] = a
		order = append(order, a.ID)
	}
	slices.SortFunc(order, func(a, b string) int { return apps[a].CreatedAt.Compare(apps[b].CreatedAt) })
	busy := map[string]string{} // environment → the application applying there
	if live, err := s.store.ListApplications(ctx, ApplicationFilter{States: []State{StateApplying}}); err == nil {
		for _, a := range live {
			busy[a.EnvironmentID] = a.ID
		}
	}
	for _, id := range order {
		if ctx.Err() != nil {
			return
		}
		a := apps[id]
		if other, ok := busy[a.EnvironmentID]; ok && other != a.ID {
			continue
		}
		busy[a.EnvironmentID] = a.ID
		proj, err := s.projects.Project(ctx, a.ProjectID)
		if err != nil {
			continue
		}
		for _, t := range a.Targets {
			if t.State != TargetQueued {
				continue
			}
			ask := fleet.Ask{Subject: TargetSubject(a.ID, t.MachineID), Seed: a.ID, Work: protocol.WorkDeploy,
				Requires: fleet.Requires{Machine: t.MachineID}, Hold: proj.Name + " runbook", ProjectID: a.ProjectID, PeakMB: applyPeakMB}
			p.Place(ctx, ask, func(pl fleet.Placement) bool {
				if pl.Machine.ID != t.MachineID {
					return false
				}
				return s.startTarget(ctx, a, t.MachineID)
			})
		}
	}
}

// startTarget claims a target and sends it runbook.apply.
func (s *Service) startTarget(ctx context.Context, a Application, machine string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	rev, err := s.store.GetRevision(ctx, a.RevisionID)
	if err != nil {
		return false
	}
	if ok, err := s.store.ClaimTarget(ctx, a.ID, machine, time.Now().UTC()); err != nil || !ok {
		return false
	}
	projName := a.ProjectID
	if proj, err := s.projects.Project(ctx, a.ProjectID); err == nil {
		projName = cmp.Or(proj.Name, a.ProjectID)
	}
	steps, err := s.withSecrets(ctx, a, rev.Steps)
	if err != nil {
		s.endTarget(ctx, a, Target{ApplicationID: a.ID, MachineID: machine, State: TargetFailed, Error: err.Error()})
		return false
	}
	msg := protocol.RunbookApply{ApplicationID: a.ID, ApplicationSID: a.SID, Project: projName, Repo: rev.Repo, SHA: rev.SHA,
		Digest: rev.Digest, Steps: steps, Scripts: wireScripts(rev.Scripts), Plan: a.State == StatePlanning}
	s.markActive(ActiveKind, machine, a.ID)
	if err := s.fleet.Send(machine, protocol.MsgRunbookApply, msg); err != nil {
		s.forget(ActiveKind, machine, a.ID)
		if err := s.store.RequeueTarget(ctx, a.ID, machine); err != nil {
			s.logger.Warn("requeue a runbook target failed", "application", a.SID, "machine", machine, "err", err)
		}
		return false
	}
	s.logger.Info("runbook sent", "application", a.SID, "machine", machine, "repo", rev.Repo, "sha", shortSHA(rev.SHA))
	s.broadcast(ctx, a.ID)
	return true
}

// Running lists the proofs and targets running on machines: each holds a slot.
func (s *Service) Running(ctx context.Context) ([]fleet.Slot, error) {
	proofs, err := s.store.ListProofs(ctx, "", protocol.ProofRunning)
	if err != nil {
		return nil, err
	}
	ts, err := s.store.ListTargets(ctx, "", TargetApplying)
	if err != nil {
		return nil, err
	}
	out := make([]fleet.Slot, 0, len(proofs)+len(ts))
	for _, p := range proofs {
		out = append(out, fleet.Slot{Machine: p.MachineID, Subject: ProofSubject(p.ID)})
	}
	for _, t := range ts {
		out = append(out, fleet.Slot{Machine: t.MachineID, Subject: TargetSubject(t.ApplicationID, t.MachineID)})
	}
	return out, nil
}

// targetOn returns an application and its target on machine (ok false: unknown, or not
// on that machine).
func (s *Service) targetOn(ctx context.Context, machine, appID string) (Application, Target, bool) {
	a, err := s.store.GetApplication(ctx, appID)
	if err != nil {
		return a, Target{}, false
	}
	i := slices.IndexFunc(a.Targets, func(t Target) bool { return t.MachineID == machine })
	if i < 0 {
		return a, Target{}, false
	}
	return a, a.Targets[i], true
}

// onStep records a step of an applying target.
func (s *Service) onStep(ctx context.Context, from fleet.Link, env protocol.Envelope) {
	p, err := protocol.DecodePayload[protocol.RunbookStepReport](env)
	if err != nil || p.ApplicationID == "" {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	a, t, ok := s.targetOn(ctx, from.Machine, p.ApplicationID)
	if !ok || t.State != TargetApplying {
		return
	}
	p.Tail = clipTail(p.Tail)
	p.ApplicationID = ""
	if err := s.store.PutTargetStep(ctx, a.ID, t.MachineID, p); err != nil {
		s.logger.Warn("record a runbook step failed", "application", a.SID, "machine", t.MachineID, "err", err)
		return
	}
	s.broadcast(ctx, a.ID)
}

func clipTail(tail string) string {
	if len(tail) > protocol.RunbookTailMax {
		return tail[len(tail)-protocol.RunbookTailMax:]
	}
	return tail
}

// onResult records how an application ended on a machine.
func (s *Service) onResult(ctx context.Context, from fleet.Link, env protocol.Envelope) {
	p, err := protocol.DecodePayload[protocol.RunbookResult](env)
	if err != nil || p.ApplicationID == "" {
		return
	}
	s.forget(ActiveKind, from.Machine, p.ApplicationID)
	s.mu.Lock()
	defer s.mu.Unlock()
	a, t, ok := s.targetOn(ctx, from.Machine, p.ApplicationID)
	if !ok || t.State.Final() {
		return
	}
	state := TargetFailed
	switch p.Outcome {
	case protocol.RunbookSucceeded:
		state = TargetSucceeded
	case protocol.RunbookFailed:
	}
	for i := range p.Steps {
		p.Steps[i].Tail = clipTail(p.Steps[i].Tail)
		p.Steps[i].ApplicationID = ""
	}
	errMsg := p.Error
	if state == TargetFailed && errMsg == "" {
		errMsg = "the machine reported the runbook " + string(p.Outcome)
	}
	if a.State == StatePlanning && state == TargetSucceeded {
		s.planned(ctx, a, t.MachineID, p.Steps)
		return
	}
	s.endTarget(ctx, a, Target{ApplicationID: a.ID, MachineID: t.MachineID, State: state, Steps: p.Steps, Error: errMsg})
}

// planned records a target's plan pass; once every target planned, the application goes
// to a person (who sees the plans on its card). Callers hold s.mu.
func (s *Service) planned(ctx context.Context, a Application, machine string, steps []protocol.RunbookStepReport) {
	for i := range steps {
		steps[i].Plan = clipPlan(steps[i].Plan)
	}
	if err := s.store.PlanTarget(ctx, a.ID, machine, steps); err != nil {
		s.logger.Warn("record a runbook plan failed", "application", a.SID, "machine", machine, "err", err)
		return
	}
	s.logger.Info("runbook target planned", "application", a.SID, "machine", machine)
	cur, err := s.store.GetApplication(ctx, a.ID)
	if err != nil {
		return
	}
	for _, t := range cur.Targets {
		if t.State != TargetPlanned {
			s.broadcast(ctx, a.ID)
			return
		}
	}
	s.advance(ctx, a.ID)
}

func clipPlan(plan string) string {
	if len(plan) > protocol.RunbookPlanMax {
		return plan[len(plan)-protocol.RunbookPlanMax:]
	}
	return plan
}

// endTarget records a target's end and ends the application once every target ended.
// A failed target cancels the targets that have not started. Callers hold s.mu.
func (s *Service) endTarget(ctx context.Context, a Application, t Target) {
	ok, err := s.store.FinishTarget(ctx, t, time.Now().UTC())
	if err != nil || !ok {
		if err != nil {
			s.logger.Warn("record a runbook target failed", "application", a.SID, "machine", t.MachineID, "err", err)
		}
		return
	}
	s.logger.Info("runbook target ended", "application", a.SID, "machine", t.MachineID, "state", t.State, "err", t.Error)
	cur, err := s.store.GetApplication(ctx, a.ID)
	if err != nil {
		return
	}
	failed := ""
	for _, x := range cur.Targets {
		if x.State == TargetFailed {
			failed = cmp.Or(failed, s.machineLabel(ctx, x.MachineID)+": "+x.Error)
		}
	}
	if failed != "" {
		for _, x := range cur.Targets {
			if x.State == TargetQueued {
				if _, err := s.store.FinishTarget(ctx, Target{ApplicationID: cur.ID, MachineID: x.MachineID, State: TargetCanceled,
					Error: "another target of the application failed first"}, time.Now().UTC()); err != nil {
					s.logger.Warn("cancel a runbook target failed", "application", cur.SID, "machine", x.MachineID, "err", err)
				}
			}
		}
		if cur, err = s.store.GetApplication(ctx, a.ID); err != nil {
			return
		}
	}
	for _, x := range cur.Targets {
		if !x.State.Final() {
			s.broadcast(ctx, cur.ID)
			return
		}
	}
	if failed != "" {
		s.finish(ctx, cur, StateFailed, failed)
		return
	}
	s.finish(ctx, cur, StateSucceeded, "")
}

// onProof records how a proof ended, and moves on the applications that wait for it.
func (s *Service) onProof(ctx context.Context, from fleet.Link, env protocol.Envelope) {
	p, err := protocol.DecodePayload[protocol.RunbookProof](env)
	if err != nil || p.ProofID == "" {
		return
	}
	s.forget(ProofActiveKind, from.Machine, p.ProofID)
	s.mu.Lock()
	defer s.mu.Unlock()
	pr, err := s.store.GetProof(ctx, p.ProofID)
	if err != nil || pr.State != protocol.ProofRunning || pr.MachineID != from.Machine {
		return
	}
	if p.Refused {
		s.refuseProof(ctx, pr, p.Error)
		return
	}
	switch p.State {
	case protocol.ProofPassed, protocol.ProofFailed, protocol.ProofError, protocol.ProofUnavailable:
	case protocol.ProofQueued, protocol.ProofRunning:
		p.State, p.Error = protocol.ProofError, cmp.Or(p.Error, "the machine reported the proof "+string(p.State)+" as its outcome")
	default:
		p.State, p.Error = protocol.ProofError, cmp.Or(p.Error, "the machine reported an unknown state "+string(p.State))
	}
	for i := range p.First {
		p.First[i].Tail = clipTail(p.First[i].Tail)
	}
	for i := range p.Second {
		p.Second[i].Tail = clipTail(p.Second[i].Tail)
	}
	pr.State, pr.Backend, pr.Error, pr.First, pr.Second = p.State, p.Backend, p.Error, p.First, p.Second
	s.endProof(ctx, pr)
}

// refuseProof puts a refused proof back in the queue, or ends it after MaxRefusals.
// Callers hold s.mu.
func (s *Service) refuseProof(ctx context.Context, pr Proof, why string) {
	if pr.Refusals+1 >= MaxRefusals {
		pr.State, pr.Error = protocol.ProofError, fmt.Sprintf("machines refused it %d times; the last said: %s", MaxRefusals, why)
		s.endProof(ctx, pr)
		return
	}
	if err := s.store.RequeueProof(ctx, pr.ID, true); err != nil {
		s.logger.Warn("requeue a refused runbook proof failed", "proof", pr.SID, "err", err)
	}
	s.broadcastProof(ctx, pr.ID)
	s.fleet.Kick()
}

// endProof records a proof's end and advances the applications of its digest. Callers
// hold s.mu.
func (s *Service) endProof(ctx context.Context, pr Proof) {
	ok, err := s.store.FinishProof(ctx, pr, time.Now().UTC())
	if err != nil || !ok {
		if err != nil {
			s.logger.Warn("record a runbook proof failed", "proof", pr.SID, "err", err)
		}
		return
	}
	s.logger.Info("runbook proof ended", "proof", pr.SID, "state", pr.State, "backend", pr.Backend, "err", pr.Error)
	s.broadcastProof(ctx, pr.ID)
	apps, err := s.store.ListApplications(ctx, ApplicationFilter{States: []State{StateProving}})
	if err != nil {
		return
	}
	for _, a := range apps {
		if a.Digest == pr.Digest {
			s.advance(ctx, a.ID)
		}
	}
}

// machineLabel names a machine in an error.
func (s *Service) machineLabel(ctx context.Context, id string) string {
	if m, ok := s.fleet.Machine(ctx, id); ok && m.Name != "" {
		return m.Name
	}
	return cmp.Or(id, "(none)")
}

// linked records the work of kind a machine still runs, from its hello.
func (s *Service) linked(kind string) func(context.Context, fleet.Link, []string) {
	return func(_ context.Context, link fleet.Link, active []string) {
		set := make(map[string]bool, len(active))
		for _, id := range active {
			set[id] = true
		}
		s.amu.Lock()
		if s.active[kind] == nil {
			s.active[kind] = map[string]map[string]bool{}
		}
		s.active[kind][link.Machine] = set
		s.amu.Unlock()
	}
}

func (s *Service) markActive(kind, machine, id string) {
	s.amu.Lock()
	defer s.amu.Unlock()
	if s.active[kind] == nil {
		s.active[kind] = map[string]map[string]bool{}
	}
	if s.active[kind][machine] == nil {
		s.active[kind][machine] = map[string]bool{}
	}
	s.active[kind][machine][id] = true
}

func (s *Service) forget(kind, machine, id string) {
	s.amu.Lock()
	delete(s.active[kind][machine], id)
	s.amu.Unlock()
}

func (s *Service) isActive(kind, machine, id string) bool {
	s.amu.Lock()
	defer s.amu.Unlock()
	return s.active[kind][machine][id]
}

// currentTargets runs once a machine's spool replayed: a target it was applying that it
// no longer runs and did not report was lost (syred restarted mid-apply).
func (s *Service) currentTargets(ctx context.Context, link fleet.Link) {
	ts, err := s.store.ListTargets(ctx, link.Machine, TargetApplying)
	if err != nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, t := range ts {
		if s.isActive(ActiveKind, link.Machine, t.ApplicationID) {
			continue
		}
		a, err := s.store.GetApplication(ctx, t.ApplicationID)
		if err != nil {
			continue
		}
		s.endTarget(ctx, a, Target{ApplicationID: a.ID, MachineID: t.MachineID, State: TargetFailed, Steps: t.Steps,
			Error: "the machine lost the runbook (syred restarted while applying it); check the machine, then apply it again"})
	}
}

// currentProofs ends the proofs a machine lost the same way.
func (s *Service) currentProofs(ctx context.Context, link fleet.Link) {
	ps, err := s.store.ListProofs(ctx, "", protocol.ProofRunning)
	if err != nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, p := range ps {
		if p.MachineID != link.Machine || s.isActive(ProofActiveKind, link.Machine, p.ID) {
			continue
		}
		p.State, p.Error = protocol.ProofError, "the machine lost the proof (syred restarted while running it)"
		s.endProof(ctx, p)
	}
}
