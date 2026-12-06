package deploy

import (
	"cmp"
	"context"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/BryanSant/syre/internal/blob"
	"github.com/BryanSant/syre/internal/fleet"
	"github.com/BryanSant/syre/internal/protocol"
)

// Applying deploys on machines through the fleet.Dispatcher: each queued target is placed
// on its machine as work of class deploy, gets deploy.apply, and reports deploy.status
// and deploy.result. A deploy ends once every target ended: succeeded when all did;
// otherwise the targets that succeeded are asked to roll back (deploy.rollback), and the
// deploy ends failed (a target could not apply) or rolled_back (a health gate failed).

// applyPeakMB is a deploy's expected peak memory on its target (fetching files and
// starting services; the services themselves are the machine's other load).
const applyPeakMB = 256

// Subject names a deploy's target in the placement log and as a slot holder.
func Subject(deployID, machineID string) string { return "deploy:" + deployID + ":" + machineID }

// Schedule places queued targets, oldest deploy first (fleet.Queue). One deploy applies
// in an environment at a time.
func (s *Service) Schedule(ctx context.Context, p fleet.Placer) {
	queued, err := s.store.ListTargets(ctx, "", protocol.DeployQueued)
	if err != nil || len(queued) == 0 {
		return
	}
	deps := map[string]Deploy{}
	var order []string
	for _, t := range queued {
		if _, ok := deps[t.DeployID]; ok {
			continue
		}
		d, err := s.store.GetDeploy(ctx, t.DeployID)
		if err != nil || d.State.Final() || d.State == protocol.DeployAwaitingApproval {
			continue
		}
		deps[d.ID] = d
		order = append(order, d.ID)
	}
	slices.SortFunc(order, func(a, b string) int { return deps[a].CreatedAt.Compare(deps[b].CreatedAt) })
	busy := map[string]string{} // environment → the deploy applying there
	if live, err := s.store.ListDeploys(ctx, DeployFilter{States: []protocol.DeployState{protocol.DeployApplying, protocol.DeployHealthCheck}}); err == nil {
		for _, d := range live {
			busy[d.EnvironmentID] = d.ID
		}
	}
	for _, id := range order {
		if ctx.Err() != nil {
			return
		}
		d := deps[id]
		if other, ok := busy[d.EnvironmentID]; ok && other != d.ID {
			continue
		}
		busy[d.EnvironmentID] = d.ID
		for _, t := range d.Targets {
			if t.State == protocol.DeployQueued {
				s.place(ctx, p, d, t)
			}
		}
	}
}

// place places one target of d, or leaves it waiting for its machine.
func (s *Service) place(ctx context.Context, p fleet.Placer, d Deploy, t Target) {
	proj, err := s.projects.Project(ctx, d.ProjectID)
	if err != nil {
		return
	}
	ask := fleet.Ask{
		Subject: Subject(d.ID, t.MachineID), Seed: d.ID, Work: protocol.WorkDeploy,
		Requires: fleet.Requires{Machine: t.MachineID}, Hold: proj.Name + " deploy",
		ProjectID: d.ProjectID, PeakMB: applyPeakMB,
	}
	p.Place(ctx, ask, func(pl fleet.Placement) bool {
		if pl.Machine.ID != t.MachineID {
			return false
		}
		return s.start(ctx, d, t.MachineID)
	})
}

// start claims a target and sends it deploy.apply.
func (s *Service) start(ctx context.Context, d Deploy, machine string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := time.Now().UTC()
	if claimed, err := s.store.ClaimTarget(ctx, d.ID, machine, now); err != nil || !claimed {
		return false
	}
	requeue := func(note string) {
		if err := s.store.RequeueTarget(ctx, d.ID, machine, note); err != nil {
			s.logger.Warn("requeue a deploy target failed", "deploy", d.SID, "machine", machine, "err", err)
		}
	}
	if d.StartedAt == nil {
		// The release the environment runs now is the one its targets return to.
		prev, err := s.CurrentRelease(ctx, d.EnvironmentID)
		if err == nil {
			err = s.store.StartDeploy(ctx, d.ID, prev, now)
		}
		if err != nil {
			s.logger.Warn("start a deploy failed", "deploy", d.SID, "err", err)
			requeue("the hub could not record the release the environment runs; placed again")
			return false
		}
	}
	cur, err := s.store.GetDeploy(ctx, d.ID)
	if err != nil {
		requeue("the hub could not read the deploy; placed again")
		return false
	}
	apply, err := s.applyPayload(ctx, cur)
	if err != nil {
		s.endTarget(ctx, cur, Target{DeployID: d.ID, MachineID: machine, State: protocol.DeployFailed, Error: err.Error()})
		return false
	}
	s.markActive(machine, d.ID)
	if err := s.fleet.Send(machine, protocol.MsgDeployApply, apply); err != nil {
		s.forget(machine, d.ID)
		requeue("the machine's link was busy; placed again")
		return false
	}
	s.logger.Info("deploy sent", "deploy", d.SID, "machine", machine, "release", apply.ReleaseSID, "env", apply.Environment)
	s.broadcast(ctx, d.ID)
	return true
}

// applyPayload is a deploy's deploy.apply: the release's services with their secret
// values, decrypted now for this apply only.
func (s *Service) applyPayload(ctx context.Context, d Deploy) (protocol.DeployApply, error) {
	rel, err := s.store.GetRelease(ctx, d.ReleaseID)
	if err != nil {
		return protocol.DeployApply{}, err
	}
	e, err := s.store.GetEnvironment(ctx, d.EnvironmentID)
	if err != nil {
		return protocol.DeployApply{}, err
	}
	proj, err := s.projects.Project(ctx, d.ProjectID)
	if err != nil {
		return protocol.DeployApply{}, err
	}
	out := protocol.DeployApply{DeployID: d.ID, DeploySID: d.SID, Project: cmp.Or(proj.Name, d.ProjectID), Environment: e.Name,
		ReleaseID: rel.ID, ReleaseSID: rel.SID, ReleaseDir: rel.SID}
	if d.PreviousReleaseID != "" {
		if prev, err := s.store.GetRelease(ctx, d.PreviousReleaseID); err == nil {
			out.Previous = &protocol.DeployPrevious{ReleaseID: prev.ID, ReleaseSID: prev.SID, ReleaseDir: prev.SID}
		}
	}
	opened := map[string]protocol.SecretValues{}
	for _, sv := range rel.Services {
		if sv.Kind != protocol.ServiceBinary {
			return out, fmt.Errorf("service %s is a %s service, which syred does not deploy yet", sv.Name, sv.Kind)
		}
		if sv.SecretSet != "" {
			vals, ok := opened[sv.SecretSet]
			if !ok {
				set, err := s.store.GetSecretSet(ctx, e.ID, sv.SecretSet)
				if err != nil {
					return out, fmt.Errorf("service %s reads secret set %s, which %s does not have (Settings → Environments)", sv.Name, sv.SecretSet, e.Name)
				}
				m, err := s.openSet(set)
				if err != nil {
					return out, err
				}
				vals = protocol.SecretValues(m)
				opened[sv.SecretSet] = vals
			}
			sv.Secrets = vals
		}
		out.Services = append(out.Services, sv)
	}
	return out, nil
}

// Running lists the targets applying on machines: each holds a slot on its machine
// (fleet.Queue).
func (s *Service) Running(ctx context.Context) ([]fleet.Slot, error) {
	ts, err := s.store.ListTargets(ctx, "", protocol.DeployApplying, protocol.DeployHealthCheck)
	if err != nil {
		return nil, err
	}
	out := make([]fleet.Slot, 0, len(ts))
	for _, t := range ts {
		out = append(out, fleet.Slot{Machine: t.MachineID, Subject: Subject(t.DeployID, t.MachineID)})
	}
	return out, nil
}

// targetOn returns a deploy and its target on machine (ok false: unknown, or the
// deploy is not on that machine).
func (s *Service) targetOn(ctx context.Context, machine, deployID string) (Deploy, Target, bool) {
	d, err := s.store.GetDeploy(ctx, deployID)
	if err != nil {
		return d, Target{}, false
	}
	i := slices.IndexFunc(d.Targets, func(t Target) bool { return t.MachineID == machine })
	if i < 0 {
		return d, Target{}, false
	}
	return d, d.Targets[i], true
}

// onStatus records a target's progress.
func (s *Service) onStatus(ctx context.Context, from fleet.Link, env protocol.Envelope) {
	p, err := protocol.DecodePayload[protocol.DeployStatus](env)
	if err != nil {
		return
	}
	switch p.State {
	case protocol.DeployApplying, protocol.DeployHealthCheck:
	case protocol.DeployAwaitingApproval, protocol.DeployQueued, protocol.DeploySucceeded, protocol.DeployFailed,
		protocol.DeployRolledBack, protocol.DeployCanceled:
		return // not progress: the outcome comes as deploy.result
	default:
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	d, t, ok := s.targetOn(ctx, from.Machine, p.DeployID)
	if !ok || (t.State != protocol.DeployApplying && t.State != protocol.DeployHealthCheck) {
		return
	}
	if err := s.store.UpdateTarget(ctx, d.ID, t.MachineID, p.State, s.Redactor(ctx, d.EnvironmentID, d.ReleaseID)(oneLine(p.Note))); err != nil {
		s.logger.Warn("record deploy progress failed", "deploy", d.SID, "machine", t.MachineID, "err", err)
		return
	}
	cur, err := s.store.GetDeploy(ctx, d.ID)
	if err != nil {
		return
	}
	// The deploy is in health_check once no target is still applying or queued.
	state := protocol.DeployHealthCheck
	for _, tt := range cur.Targets {
		if tt.State == protocol.DeployQueued || tt.State == protocol.DeployApplying {
			state = protocol.DeployApplying
		}
	}
	if state != cur.State && !cur.State.Final() {
		if err := s.store.SetDeployState(ctx, d.ID, state); err != nil {
			s.logger.Warn("record deploy state failed", "deploy", d.SID, "err", err)
		}
	}
	s.broadcast(ctx, d.ID)
}

// onResult records how a deploy (or a rollback the hub asked for) ended on a machine.
func (s *Service) onResult(ctx context.Context, from fleet.Link, env protocol.Envelope) {
	p, err := protocol.DecodePayload[protocol.DeployResult](env)
	if err != nil {
		return
	}
	s.forget(from.Machine, p.DeployID)
	s.mu.Lock()
	defer s.mu.Unlock()
	d, t, ok := s.targetOn(ctx, from.Machine, p.DeployID)
	if !ok {
		return
	}
	switch p.State {
	case protocol.DeploySucceeded, protocol.DeployFailed, protocol.DeployRolledBack:
	case protocol.DeployAwaitingApproval, protocol.DeployQueued, protocol.DeployApplying, protocol.DeployHealthCheck,
		protocol.DeployCanceled:
		p.State, p.Error = protocol.DeployFailed, cmp.Or(p.Error, "the machine reported the deploy "+string(p.State)+" as its outcome")
	default:
		p.State, p.Error = protocol.DeployFailed, cmp.Or(p.Error, "the machine reported an unknown state "+string(p.State))
	}
	if t.Rollback && t.State == protocol.DeploySucceeded && p.State == protocol.DeploySucceeded {
		return // the answer to the apply, not to the rollback
	}
	tail := p.LogTail
	if len(tail) > protocol.DeployTailMax {
		tail = tail[len(tail)-protocol.DeployTailMax:]
	}
	// syred redacts what it sends; a service that prints a secret value is redacted here
	// too, before anything is stored where an agent can read it.
	redact := s.Redactor(ctx, d.EnvironmentID, d.ReleaseID)
	s.endTarget(ctx, d, Target{DeployID: d.ID, MachineID: t.MachineID, State: p.State, Health: p.Health,
		RolledBack: p.RolledBack || p.State == protocol.DeployRolledBack, Error: redact(p.Error), LogTail: redact(tail)})
}

// Redacted replaces a secret value in a machine's report.
const Redacted = "[redacted]"

// Redactor returns a func that replaces, in what a machine reports, the values of the
// secret sets of environment envID that release releaseID reads, or of every secret set
// of the environment when the release is unknown (values shorter than 4 bytes are left:
// they would redact ordinary text). The incident domain scrubs check reports with it.
func (s *Service) Redactor(ctx context.Context, envID, releaseID string) func(string) string {
	var sets []SecretSet
	if rel, err := s.store.GetRelease(ctx, releaseID); err == nil {
		seen := map[string]bool{}
		for _, sv := range rel.Services {
			if sv.SecretSet == "" || seen[sv.SecretSet] {
				continue
			}
			seen[sv.SecretSet] = true
			if set, err := s.store.GetSecretSet(ctx, envID, sv.SecretSet); err == nil {
				sets = append(sets, set)
			}
		}
	} else if all, err := s.store.ListSecretSets(ctx, envID); err == nil {
		sets = all
	}
	var values []string
	for _, set := range sets {
		m, err := s.openSet(set)
		if err != nil {
			continue
		}
		for _, v := range m {
			if len(v) >= 4 {
				values = append(values, v)
			}
		}
	}
	// Longest first, so a value that contains another is redacted whole.
	slices.SortFunc(values, func(a, b string) int { return len(b) - len(a) })
	return func(text string) string {
		for _, v := range values {
			text = strings.ReplaceAll(text, v, Redacted)
		}
		return text
	}
}

// endTarget records a target's end and ends the deploy once every target ended. A
// target that failed has the others that succeeded roll back. Callers hold s.mu.
func (s *Service) endTarget(ctx context.Context, d Deploy, t Target) {
	ok, err := s.store.FinishTarget(ctx, t, time.Now().UTC())
	if err != nil {
		s.logger.Warn("record deploy target failed", "deploy", d.SID, "machine", t.MachineID, "err", err)
		return
	}
	if !ok {
		return
	}
	s.logger.Info("deploy target ended", "deploy", d.SID, "machine", t.MachineID, "state", t.State, "health", t.Health, "err", t.Error)
	cur, err := s.store.GetDeploy(ctx, d.ID)
	if err != nil {
		return
	}
	failed := slices.ContainsFunc(cur.Targets, func(x Target) bool {
		return x.State == protocol.DeployFailed || x.State == protocol.DeployRolledBack
	})
	if failed {
		// The release failed somewhere: every target returns to the previous release.
		for _, x := range cur.Targets {
			switch x.State {
			case protocol.DeploySucceeded:
				if x.Rollback {
					continue
				}
				if err := s.store.SetTargetRollback(ctx, cur.ID, x.MachineID); err != nil {
					s.logger.Warn("record a rollback request failed", "deploy", cur.SID, "machine", x.MachineID, "err", err)
					continue
				}
				if err := s.fleet.Send(x.MachineID, protocol.MsgDeployRollback, protocol.DeployRollback{DeployID: cur.ID,
					Reason: "another target of the deploy failed"}); err != nil {
					s.logger.Warn("ask a deploy target to roll back failed; it is asked again when it links", "deploy", cur.SID, "machine", x.MachineID, "err", err)
				}
			case protocol.DeployQueued:
				// Never started: nothing to roll back.
				if _, err := s.store.FinishTarget(ctx, Target{DeployID: cur.ID, MachineID: x.MachineID, State: protocol.DeployCanceled,
					Error: "another target of the deploy failed first"}, time.Now().UTC()); err != nil {
					s.logger.Warn("cancel a deploy target failed", "deploy", cur.SID, "machine", x.MachineID, "err", err)
				}
			case protocol.DeployApplying, protocol.DeployHealthCheck:
				// Still applying: its own gate or failure answers; once it ends it is asked
				// to roll back too if it succeeded.
			case protocol.DeployFailed, protocol.DeployRolledBack, protocol.DeployCanceled, protocol.DeployAwaitingApproval:
				// Back on its previous release already, or never started.
			}
		}
		cur, err = s.store.GetDeploy(ctx, d.ID)
		if err != nil {
			return
		}
	}
	for _, x := range cur.Targets {
		if !x.State.Final() || (x.Rollback && x.State == protocol.DeploySucceeded) {
			s.broadcast(ctx, cur.ID)
			return
		}
	}
	s.finish(ctx, cur, s.outcomeOf(ctx, cur))
}

// outcomeOf is how a deploy whose targets all ended ended: failed when a target could
// not apply the release, rolled back when a health gate failed, else succeeded.
func (s *Service) outcomeOf(ctx context.Context, d Deploy) Outcome {
	var failed, rolledBack string
	anyRolledBack := false
	for _, x := range d.Targets {
		why := s.machineLabel(ctx, x.MachineID) + ": " + x.Error
		switch x.State {
		case protocol.DeployFailed:
			failed = cmp.Or(failed, why)
		case protocol.DeployRolledBack:
			anyRolledBack = true
			if x.Error != "" && !x.Rollback {
				rolledBack = cmp.Or(rolledBack, why)
			}
		case protocol.DeploySucceeded, protocol.DeployCanceled, protocol.DeployAwaitingApproval, protocol.DeployQueued,
			protocol.DeployApplying, protocol.DeployHealthCheck:
		}
	}
	switch {
	case failed != "":
		return Failed{Error: failed}
	case anyRolledBack:
		return RolledBack{Reason: cmp.Or(rolledBack, "the health gate failed; the targets run the previous release")}
	}
	return Succeeded{}
}

// machineLabel names a machine in a deploy's error.
func (s *Service) machineLabel(ctx context.Context, id string) string {
	if m, ok := s.fleet.Machine(ctx, id); ok && m.Name != "" {
		return m.Name
	}
	return cmp.Or(id, "(none)")
}

// linked records the deploys a machine still applies, from its hello.
func (s *Service) linked(_ context.Context, link fleet.Link, active []string) {
	set := make(map[string]bool, len(active))
	for _, id := range active {
		set[id] = true
	}
	s.amu.Lock()
	s.active[link.Machine] = set
	s.amu.Unlock()
}

func (s *Service) markActive(machine, deployID string) {
	s.amu.Lock()
	if s.active[machine] == nil {
		s.active[machine] = map[string]bool{}
	}
	s.active[machine][deployID] = true
	s.amu.Unlock()
}

func (s *Service) forget(machine, deployID string) {
	s.amu.Lock()
	delete(s.active[machine], deployID)
	s.amu.Unlock()
}

func (s *Service) isActive(machine, deployID string) bool {
	s.amu.Lock()
	defer s.amu.Unlock()
	return s.active[machine][deployID]
}

// current runs once a machine's spool replayed: a target it was applying that it no
// longer applies and did not report was lost (its syred restarted mid-apply); a rollback
// it still owes is asked for again.
func (s *Service) current(ctx context.Context, link fleet.Link) {
	ts, err := s.store.ListTargets(ctx, link.Machine, protocol.DeployApplying, protocol.DeployHealthCheck, protocol.DeploySucceeded)
	if err != nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, t := range ts {
		switch {
		case t.State == protocol.DeploySucceeded:
			if t.Rollback {
				if err := s.fleet.Send(t.MachineID, protocol.MsgDeployRollback, protocol.DeployRollback{DeployID: t.DeployID,
					Reason: "another target of the deploy failed"}); err != nil {
					s.logger.Warn("ask a deploy target to roll back failed; it is asked again when it links", "deploy_id", t.DeployID, "machine", t.MachineID, "err", err)
				}
			}
		case !s.isActive(link.Machine, t.DeployID):
			d, err := s.store.GetDeploy(ctx, t.DeployID)
			if err != nil {
				continue
			}
			s.endTarget(ctx, d, Target{DeployID: t.DeployID, MachineID: t.MachineID, State: protocol.DeployFailed,
				Error: "the machine lost the deploy (syred restarted while applying it); check what it runs"})
		}
	}
}

// --- what other domains ask of deploys ------------------------------------------------

// AcceptsDownload reports whether machine may fetch blob d for scope: scope is a deploy
// applying on that machine whose release pins d (blob.DownloadScope).
func (s *Service) AcceptsDownload(ctx context.Context, machine, scope string, d blob.Digest) bool {
	dep, t, ok := s.targetOn(ctx, machine, scope)
	if !ok || (t.State != protocol.DeployApplying && t.State != protocol.DeployHealthCheck && !t.Rollback) {
		return false
	}
	for _, id := range []string{dep.ReleaseID, dep.PreviousReleaseID} {
		if id == "" {
			continue
		}
		rel, err := s.store.GetRelease(ctx, id)
		if err != nil {
			continue
		}
		for _, sv := range rel.Services {
			if sv.Artifact.Digest == string(d) {
				return true
			}
		}
	}
	return false
}

// ReferencedDigests names the blobs live releases pin (blob.Referrer): every project's
// latest release, each environment's current and previous release, and the releases of
// deploys that have not ended (and what they return to).
func (s *Service) ReferencedDigests(ctx context.Context) ([]blob.Digest, error) {
	live := map[string]bool{}
	rels, err := s.store.ListReleases(ctx, "", 0)
	if err != nil {
		return nil, err
	}
	latest := map[string]bool{}
	for _, r := range rels { // newest first
		if !latest[r.ProjectID] {
			latest[r.ProjectID] = true
			live[r.ID] = true
		}
	}
	envs, err := s.store.ListEnvironments(ctx, "")
	if err != nil {
		return nil, err
	}
	for _, e := range envs {
		ds, err := s.store.ListDeploys(ctx, DeployFilter{EnvironmentID: e.ID, States: []protocol.DeployState{protocol.DeploySucceeded}, Limit: 50})
		if err != nil {
			return nil, err
		}
		ran := map[string]bool{} // the current release, then the one before it
		for _, d := range ds {
			if len(ran) == 2 {
				break
			}
			ran[d.ReleaseID] = true
			live[d.ReleaseID] = true
		}
	}
	open, err := s.store.ListDeploys(ctx, DeployFilter{States: []protocol.DeployState{protocol.DeployAwaitingApproval, protocol.DeployQueued,
		protocol.DeployApplying, protocol.DeployHealthCheck}})
	if err != nil {
		return nil, err
	}
	for _, d := range open {
		live[d.ReleaseID] = true
		if d.PreviousReleaseID != "" {
			live[d.PreviousReleaseID] = true
		}
	}
	var out []blob.Digest
	for _, r := range rels {
		if !live[r.ID] {
			continue
		}
		for _, sv := range r.Services {
			if d := strings.TrimSpace(sv.Artifact.Digest); d != "" {
				out = append(out, blob.Digest(d))
			}
		}
	}
	slices.Sort(out)
	return slices.Compact(out), nil
}
