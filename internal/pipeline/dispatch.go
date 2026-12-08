package pipeline

import (
	"cmp"
	"context"
	"encoding/json/v2"
	"fmt"
	"maps"
	"slices"
	"time"

	"github.com/BryanSant/syre/internal/fleet"
	"github.com/BryanSant/syre/internal/protocol"
)

// Running runs on machines through the fleet.Dispatcher: the queue the scheduler places,
// the step reports and results machines send, and the runs a machine lost.

// Schedule places queued runs, oldest first (fleet.Queue).
func (s *Service) Schedule(ctx context.Context, p fleet.Placer) {
	queued, err := s.store.ListRuns(ctx, RunFilter{States: []string{protocol.PipelineQueued}, Limit: 200})
	if err != nil || len(queued) == 0 {
		return
	}
	for i := len(queued) - 1; i >= 0; i-- {
		if ctx.Err() != nil {
			return
		}
		s.place(ctx, p, queued[i])
	}
}

// place places one queued run, or leaves it waiting.
func (s *Service) place(ctx context.Context, p fleet.Placer, run Run) {
	repo, err := s.repos.Repo(ctx, run.RepoID)
	if err != nil {
		return
	}
	proj, err := s.repos.Project(ctx, run.ProjectID)
	if err != nil {
		return
	}
	ask := fleet.Ask{
		Subject: Subject(run.ID), Seed: run.ID, Work: protocol.WorkPipeline,
		Requires: run.Requires, Container: proj.Container != nil || run.Requires.Container, Hold: repo.Name + " pipeline",
		ProjectID: run.ProjectID, RepoID: run.RepoID, Ref: run.Ref,
		Checkout: &fleet.Checkout{RepoID: repo.ID},
		ByPerson: run.Trigger == TriggerManual,
	}
	p.Place(ctx, ask, func(pl fleet.Placement) bool {
		if claimed, err := s.store.ClaimRun(ctx, run.ID, pl.Machine.ID, time.Now().UTC()); err != nil || !claimed {
			return false
		}
		s.markActive(pl.Machine.ID, run.ID)
		if err := s.fleet.Send(pl.Machine.ID, protocol.MsgPipelineRun, protocol.PipelineRun{
			RunID: run.ID, RunSID: run.SID, Project: proj.Name,
			RepoID: repo.ID, RepoName: repo.Name, RemoteURL: pl.RemoteURL, Hosted: repo.Hosted, CheckoutPath: pl.CheckoutPath,
			Ref: run.Ref, SHA: run.SHA, Pipeline: repo.Pipeline, Container: proj.Container,
		}); err != nil {
			if _, rqErr := s.store.RequeueRun(ctx, run.ID, run.Requires, "the machine's link was busy; placed again", 0); rqErr != nil {
				// The run stays claimed by a machine that never got it, until that machine's
				// next link ends what it does not report.
				s.logger.Warn("pipeline run: could not requeue it after its send failed", "run", run.SID, "worker_id", pl.Machine.ID, "send_err", err, "err", rqErr)
			}
			return false
		}
		s.logger.Info("pipeline run placed", "run", run.SID, "repo", repo.Name, "worker_id", pl.Machine.ID, "worker", pl.Machine.Name)
		if cur, err := s.store.GetRun(ctx, run.ID); err == nil {
			s.broadcast(ctx, cur)
		}
		return true
	})
}

// Running lists the running runs: each holds a slot on its machine like an issue run
// (fleet.Queue).
func (s *Service) Running(ctx context.Context) ([]fleet.Slot, error) {
	runs, err := s.store.ListRuns(ctx, RunFilter{States: []string{protocol.PipelineRunning}})
	if err != nil {
		return nil, err
	}
	out := make([]fleet.Slot, 0, len(runs))
	for _, r := range runs {
		out = append(out, fleet.Slot{Machine: r.WorkerID, Subject: Subject(r.ID)})
	}
	return out, nil
}

// runningOn returns the run a machine's message names when it is running on that
// machine (ok false: unknown, ended, or placed elsewhere since; the message is stale).
func (s *Service) runningOn(ctx context.Context, machine, runID string) (Run, bool) {
	run, err := s.store.GetRun(ctx, runID)
	if err != nil || run.State != protocol.PipelineRunning || run.WorkerID != machine {
		return run, false
	}
	return run, true
}

// onStep records a step report.
func (s *Service) onStep(ctx context.Context, from fleet.Link, env protocol.Envelope) {
	p, err := protocol.DecodePayload[protocol.PipelineStepReport](env)
	if err != nil {
		return
	}
	run, ok := s.runningOn(ctx, from.Machine, p.RunID)
	if !ok {
		return
	}
	if p.SHA != "" && run.SHA == "" {
		if err := s.store.SetRunSHA(ctx, run.ID, p.SHA); err != nil {
			s.logger.Warn("store pipeline run commit failed", "run", run.SID, "sha", p.SHA, "err", err)
		}
	}
	if err := s.store.UpsertStep(ctx, stepOf(run.ID, p)); err != nil {
		s.logger.Warn("store pipeline step failed", "run", run.SID, "step", p.Name, "err", err)
		return
	}
	if cur, err := s.store.GetRun(ctx, run.ID); err == nil {
		s.broadcast(ctx, cur)
	}
}

func stepOf(runID string, p protocol.PipelineStepReport) Step {
	st := Step{
		RunID: runID, Index: p.Index, Name: p.Name, Run: p.Run, Release: p.Release, State: p.State,
		Exit: p.Exit, DurationMS: p.DurationMS, OutputTail: p.Tail,
	}
	if !p.StartedAt.IsZero() {
		t := p.StartedAt.UTC()
		st.StartedAt = &t
	}
	if !p.FinishedAt.IsZero() {
		t := p.FinishedAt.UTC()
		st.FinishedAt = &t
	}
	if len(st.OutputTail) > protocol.PipelineTailMax {
		st.OutputTail = st.OutputTail[len(st.OutputTail)-protocol.PipelineTailMax:]
	}
	return st
}

// requiresOf converts a pipeline's requires as syred reported them.
func requiresOf(r protocol.PipelineRequires) fleet.Requires {
	return fleet.Requires{Machine: r.Machine, OS: r.OS, Arch: r.Arch, GPU: r.GPU, MinRAMGB: r.MinRAMGB, Tools: slices.Clone(r.Tools),
		Container: r.Container}
}

// onResult records how a run ended. A refusal places the run again by the requires the
// machine read (or ends it after maxRefusals).
func (s *Service) onResult(ctx context.Context, from fleet.Link, env protocol.Envelope) {
	p, err := protocol.DecodePayload[protocol.PipelineResult](env)
	if err != nil {
		return
	}
	s.forget(from.Machine, p.RunID)
	run, ok := s.runningOn(ctx, from.Machine, p.RunID)
	if !ok {
		return
	}
	requires := run.Requires
	if p.Requires != nil {
		requires = requiresOf(*p.Requires)
	}
	if p.State == protocol.PipelineRefused {
		if run.Refusals+1 < maxRefusals {
			// The commit first: a queued run is placed (and read) at once, and is placed
			// with the commit whose requires it now carries.
			if p.SHA != "" {
				if err := s.store.SetRunSHA(ctx, run.ID, p.SHA); err != nil {
					s.logger.Warn("store pipeline run commit failed", "run", run.SID, "sha", p.SHA, "err", err)
				}
			}
			if _, err := s.store.RequeueRun(ctx, run.ID, requires, s.machineLabel(ctx, from.Machine)+" refused it: "+p.Error, 1); err == nil {
				if cur, err := s.store.GetRun(ctx, run.ID); err == nil {
					s.broadcast(ctx, cur)
				}
				s.fleet.Kick()
				return
			}
		}
		p.State, p.Error = protocol.PipelineError, fmt.Sprintf("%d machines refused the run; the last said: %s", run.Refusals+1, p.Error)
	}
	if !protocol.PipelineFinal(p.State) {
		p.State, p.Error = protocol.PipelineError, cmp.Or(p.Error, "the machine reported an unknown state "+p.State)
	}
	if p.Requires != nil {
		if err := s.store.SetRunRequires(ctx, run.ID, requires); err != nil {
			s.logger.Warn("store pipeline run requirements failed", "run", run.SID, "err", err)
		}
	}
	steps := make([]Step, 0, len(p.Steps))
	for _, rep := range p.Steps {
		st := stepOf(run.ID, rep)
		steps = append(steps, st)
		if err := s.store.UpsertStep(ctx, st); err != nil {
			s.logger.Warn("store pipeline step failed", "run", run.SID, "step", rep.Name, "err", err)
		}
	}
	if len(steps) == 0 {
		steps = run.Steps
	}
	digestJSON := ""
	if p.Digest != nil {
		if b, err := json.Marshal(p.Digest, protocol.JSONOptions); err == nil {
			digestJSON = string(b)
		}
	}
	at := p.FinishedAt
	if at.IsZero() {
		at = time.Now()
	}
	deployFile := p.DeployFile
	if len(deployFile) > protocol.DeployFileMax+1 {
		deployFile = deployFile[:protocol.DeployFileMax+1]
	}
	end := RunEnd{ID: run.ID, State: p.State, SHA: p.SHA, Error: p.Error, DigestJSON: digestJSON, At: at.UTC(), DeployFile: deployFile,
		ComposeFiles: composeFiles(p.ComposeFiles), HostFile: cut(p.HostFile, protocol.HostFileMax), HostScripts: hostScripts(p.HostScripts)}
	if p.State == protocol.PipelinePassed && len(p.Artifacts) > 0 {
		arts, err := s.runArtifacts(ctx, p.Artifacts)
		if err != nil {
			end.State, end.Error = protocol.PipelineError, err.Error()+"; run the pipeline again"
		} else {
			end.Artifacts = arts
		}
	}
	if end.State == protocol.PipelinePassed && len(p.Images) > 0 {
		imgs, err := s.runImages(ctx, run, cmp.Or(p.SHA, run.SHA), p.Images)
		if err != nil {
			end.State, end.Error, end.Artifacts = protocol.PipelineError, err.Error()+"; run the pipeline again", nil
		} else {
			end.Images = imgs
		}
	}
	s.finish(ctx, run, steps, end)
}

// composeFiles keeps at most protocol.ComposeFilesMax compose files, each cut one byte
// past protocol.DeployFileMax (the deploy domain refuses one that large).
func composeFiles(in map[string]string) map[string]string {
	if len(in) == 0 {
		return nil
	}
	out := make(map[string]string, min(len(in), protocol.ComposeFilesMax))
	for _, k := range slices.Sorted(maps.Keys(in)) {
		if len(out) == protocol.ComposeFilesMax {
			break
		}
		v := in[k]
		if len(v) > protocol.DeployFileMax+1 {
			v = v[:protocol.DeployFileMax+1]
		}
		out[k] = v
	}
	return out
}

// cut keeps at most one byte past max of s (the receiving domain refuses one that large).
func cut(s string, max int) string {
	if len(s) > max+1 {
		return s[:max+1]
	}
	return s
}

// hostScripts keeps at most one more than protocol.HostScriptsMax runbook scripts and
// tofu files, each cut one byte past protocol.HostFileMax (the runbook domain refuses
// what is past either bound).
func hostScripts(in map[string]string) map[string]string {
	if len(in) == 0 {
		return nil
	}
	out := make(map[string]string, min(len(in), protocol.HostScriptsMax))
	for _, k := range slices.Sorted(maps.Keys(in)) {
		if len(out) > protocol.HostScriptsMax {
			break
		}
		out[k] = cut(in[k], protocol.HostFileMax)
	}
	return out
}

// machineLabel names a machine in a run's error.
func (s *Service) machineLabel(ctx context.Context, id string) string {
	if m, ok := s.fleet.Machine(ctx, id); ok && m.Name != "" {
		return m.Name
	}
	return cmp.Or(id, "(none)")
}

// linked records the runs a machine still runs, from its hello.
func (s *Service) linked(_ context.Context, link fleet.Link, active []string) {
	set := make(map[string]bool, len(active))
	for _, id := range active {
		set[id] = true
	}
	s.mu.Lock()
	s.active[link.Machine] = set
	s.mu.Unlock()
}

// markActive records that runID was sent to machine, so a late catch-up does not take
// it for a run the machine lost.
func (s *Service) markActive(machine, runID string) {
	s.mu.Lock()
	if s.active[machine] == nil {
		s.active[machine] = map[string]bool{}
	}
	s.active[machine][runID] = true
	s.mu.Unlock()
}

func (s *Service) forget(machine, runID string) {
	s.mu.Lock()
	delete(s.active[machine], runID)
	s.mu.Unlock()
}

func (s *Service) isActive(machine, runID string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.active[machine][runID]
}

// failLost ends the runs placed on a machine that it no longer runs (its syred
// restarted), once its spool replayed whatever results it had.
func (s *Service) failLost(ctx context.Context, link fleet.Link) {
	runs, err := s.store.ListRuns(ctx, RunFilter{WorkerID: link.Machine, States: []string{protocol.PipelineRunning}})
	if err != nil {
		return
	}
	for _, r := range runs {
		if s.isActive(link.Machine, r.ID) {
			continue
		}
		full, err := s.store.GetRun(ctx, r.ID)
		if err != nil {
			continue
		}
		s.finish(ctx, full, nil, RunEnd{ID: r.ID, State: protocol.PipelineError,
			Error: "the machine lost the run (syred restarted); it says nothing about the code", At: time.Now().UTC()})
	}
}
