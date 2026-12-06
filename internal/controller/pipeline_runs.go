package controller

import (
	"cmp"
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"net/http"

	"github.com/BryanSant/syre/internal/blob"
	"github.com/BryanSant/syre/internal/capacity"
	"github.com/BryanSant/syre/internal/gitutil"
	"github.com/BryanSant/syre/internal/ids"
	"github.com/BryanSant/syre/internal/pipeline"
	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/store"
)

// Pipeline runs at a commit (docs/design/factory.md, "Pipeline runs").
//
//   - A merge into a repo's default branch (a direct merge, a PR/MR Syre merged, or one
//     the delivery poll saw merged) queues a run at the merged commit; a person can ask
//     for one at any ref or commit (REST). A branch under syre/ never triggers a run.
//   - The scheduler places queued runs as automatic work of class pipeline through the
//     placement gate (holds, machine policy, caps, admission), on a machine that meets
//     the pipeline's requires and the project's container, and sends pipeline.run.
//   - syred reports each step (pipeline.step) and the outcome (pipeline.result); both are
//     spooled. A machine that does not meet the requires it read from the commit refuses
//     the run and the run is placed again by them.
//   - A passed run's artifacts are already in the blob store when its result arrives
//     (syred uploads them first, hub_blob.go); they are recorded with the run's end.
//   - A failed run on the default branch is a pulse trigger. Later phases hook a run's
//     end in onPipelineRunFinished (F3 builds a release when every bound repo's latest
//     default-branch run passed).

// maxPipelineRefusals is how many machines may refuse a run for its requires before it
// ends in error instead of being placed again.
const maxPipelineRefusals = 3

// pipelineSubject names a run in the placement log.
func pipelineSubject(id string) string { return "pipeline:" + id }

// hintsOfRequires converts a pipeline's requires as syred reported them.
func hintsOfRequires(r protocol.PipelineRequires) store.IssueHints {
	return store.IssueHints{Machine: r.Machine, OS: r.OS, Arch: r.Arch, GPU: r.GPU, MinRAMGB: r.MinRAMGB, Tools: slices.Clone(r.Tools)}
}

// pipelineRequiresFor is what a new run of repo is placed by: the union of the
// hub-stored pipeline's requires, else what a machine last read from the repo's own
// file (the latest run that recorded any). Union across steps: one machine runs every
// step of a run (M1).
func (h *Hub) pipelineRequiresFor(ctx context.Context, repo store.Repo) store.IssueHints {
	if strings.TrimSpace(repo.Pipeline) != "" {
		if p, err := pipeline.Parse([]byte(repo.Pipeline)); err == nil {
			return p.Requires()
		}
		return store.IssueHints{}
	}
	runs, err := h.store.ListPipelineRuns(ctx, store.PipelineRunFilter{RepoID: repo.ID, Limit: 20})
	if err != nil {
		return store.IssueHints{}
	}
	for _, r := range runs {
		if r.State == protocol.PipelinePassed || r.State == protocol.PipelineFailed || r.State == protocol.PipelineCanceled {
			return r.Requires
		}
	}
	return store.IssueHints{}
}

// PipelineRunRequest asks for a run of a repo's pipeline at a ref (branch or tag) or a
// commit.
type PipelineRunRequest struct {
	ProjectID string
	RepoID    string
	Ref       string
	SHA       string
	Trigger   string
	TaskID    string
}

// QueuePipelineRun queues a run. A run of the same repo at the same commit that is still
// queued or running is returned instead of a second one.
func (h *Hub) QueuePipelineRun(ctx context.Context, req PipelineRunRequest) (store.PipelineRun, error) {
	req.Ref, req.SHA = strings.TrimSpace(req.Ref), strings.TrimSpace(req.SHA)
	if req.Ref == "" && req.SHA == "" {
		return store.PipelineRun{}, fmt.Errorf("%w: a pipeline run needs a ref or a commit", store.ErrInvalidWork)
	}
	if req.Ref != "" && !gitutil.ValidRef(req.Ref) {
		return store.PipelineRun{}, fmt.Errorf("%w: %q is not a branch or tag name", store.ErrInvalidWork, req.Ref)
	}
	if req.SHA != "" && !gitutil.ValidSHA(req.SHA) {
		return store.PipelineRun{}, fmt.Errorf("%w: %q is not a commit id", store.ErrInvalidWork, req.SHA)
	}
	repo, err := h.store.GetRepo(ctx, req.RepoID)
	if err != nil {
		return store.PipelineRun{}, err
	}
	if req.ProjectID == "" && len(repo.ProjectIDs) > 0 {
		req.ProjectID = repo.ProjectIDs[0]
	}
	if !repo.HasProject(req.ProjectID) {
		return store.PipelineRun{}, fmt.Errorf("%w: repo %s is not in the project", store.ErrNotFound, repo.Name)
	}
	if req.SHA != "" {
		live, err := h.store.ListPipelineRuns(ctx, store.PipelineRunFilter{RepoID: repo.ID, States: []string{protocol.PipelineQueued, protocol.PipelineRunning}})
		if err == nil {
			for _, r := range live {
				if r.SHA != "" && (strings.HasPrefix(r.SHA, req.SHA) || strings.HasPrefix(req.SHA, r.SHA)) {
					return r, nil
				}
			}
		}
	}
	run, err := h.store.CreatePipelineRun(ctx, store.PipelineRun{
		ProjectID: req.ProjectID, RepoID: repo.ID, Ref: req.Ref, SHA: req.SHA,
		Trigger: cmp.Or(req.Trigger, store.PipelineTriggerManual), TaskID: req.TaskID,
		Requires: h.pipelineRequiresFor(ctx, repo),
	})
	if err != nil {
		return run, err
	}
	h.logger.Info("pipeline run queued", "run", run.SID, "repo", repo.Name, "ref", run.Ref, "sha", run.SHA, "trigger", run.Trigger)
	h.broadcastPipelineRun(ctx, run)
	h.kickScheduler()
	return run, nil
}

// pipelineTriggerBranch reports whether a merge into branch starts a run: it is the
// repo's default branch (the delivery's when the repo names none) and not under syre/.
func pipelineTriggerBranch(repo store.Repo, branch, deliveryDefault string) bool {
	branch = strings.TrimSpace(branch)
	if branch == "" || strings.HasPrefix(branch, "syre/") {
		return false
	}
	return branch == cmp.Or(strings.TrimSpace(repo.DefaultBranch), strings.TrimSpace(deliveryDefault))
}

// onMerged is the delivery event: t's work was merged into branch of repoID at sha. A
// merge into the repo's default branch queues a pipeline run at that commit (at the
// branch's head when the forge did not say which commit). A commit that was not pushed
// is only in the checkouts that have it: placement's locality keeps a repo without a
// remote on those machines.
func (h *Hub) onMerged(ctx context.Context, t store.Task, repoID, branch, deliveryDefault, sha string) {
	if repoID == "" {
		return
	}
	repo, err := h.store.GetRepo(ctx, repoID)
	if err != nil || !pipelineTriggerBranch(repo, branch, deliveryDefault) {
		return
	}
	projectID := t.ProjectID
	if !repo.HasProject(projectID) && len(repo.ProjectIDs) > 0 {
		projectID = repo.ProjectIDs[0]
	}
	if _, err := h.QueuePipelineRun(context.WithoutCancel(ctx), PipelineRunRequest{
		ProjectID: projectID, RepoID: repo.ID, Ref: branch, SHA: sha, Trigger: store.PipelineTriggerMerge, TaskID: t.ID,
	}); err != nil {
		h.logger.Warn("queue pipeline run after merge failed", "task_id", t.ID, "repo", repo.Name, "err", err)
	}
}

// repoOfRemote finds the repo a PR's remote names (the task's own repo first).
func (h *Hub) repoOfRemote(ctx context.Context, t store.Task, remoteURL string) string {
	if t.RepoID != "" {
		if r, err := h.store.GetRepo(ctx, t.RepoID); err == nil && (remoteURL == "" || gitutil.NormalizeRemoteURL(r.RemoteURL) == gitutil.NormalizeRemoteURL(remoteURL)) {
			return r.ID
		}
	}
	if remoteURL == "" {
		return t.RepoID
	}
	if r, err := h.store.GetRepoByRemoteURL(ctx, remoteURL); err == nil {
		return r.ID
	}
	return ""
}

// schedulePipelineRuns places queued pipeline runs, oldest first. Gate refusals of runs
// it leaves waiting are added to waits.
func (h *Hub) schedulePipelineRuns(ctx context.Context, waits *[]placementWait) {
	queued, err := h.store.ListPipelineRuns(ctx, store.PipelineRunFilter{States: []string{protocol.PipelineQueued}, Limit: 200})
	if err != nil || len(queued) == 0 {
		return
	}
	fleet, err := h.placementFleet(ctx)
	if err != nil {
		return
	}
	for i := len(queued) - 1; i >= 0; i-- {
		if ctx.Err() != nil || h.fleetPaused(ctx) {
			return
		}
		h.placePipelineRun(ctx, &fleet, queued[i], waits)
	}
}

// placePipelineRun places one queued run, or leaves it waiting.
func (h *Hub) placePipelineRun(ctx context.Context, fleet *placementFleet, run store.PipelineRun, waits *[]placementWait) {
	repo, err := h.store.GetRepo(ctx, run.RepoID)
	if err != nil {
		return
	}
	proj, err := h.store.GetProject(ctx, run.ProjectID)
	if err != nil {
		return
	}
	sel := h.hintsSelector(ctx, run.Requires)
	ctr := projectContainer(proj)
	sel.Container = ctr != nil
	subject := pipelineSubject(run.ID)
	gate := h.newGateRun(ctx, fleet, placementAsk{
		automatic: true, work: protocol.WorkPipeline, subject: subject,
		hold: holdCheck{text: repo.Name + " pipeline"}, reserveMB: capacity.UnknownTaskPeakMB,
	})
	locality := func(w store.Worker) (int, bool, bool) {
		if _, ok := h.WorkerCheckoutPath(ctx, w.ID, repo.RemoteURL); ok {
			return 1, true, true
		}
		return 0, false, strings.TrimSpace(repo.RemoteURL) != ""
	}
	popts := h.placementOpts(ctx, h.placementScopeOf(ctx, run.ProjectID, run.RepoID, "", run.Ref, ""), 0, run.ID, locality)
	popts.Gate = gate.check
	// Steps run commands, not an agent: any permission mode will do.
	w, pout, ok := SelectWorkerScored(fleet.workers, fleet.occupied, sel, "", store.PermissionSandboxed, popts)
	if !ok {
		*waits = append(*waits, gate.waits()...)
		h.noteWaiting(ctx, subject, "", pout, placementWorkInfo{})
		return
	}
	wc := h.workerConnFor(w.ID)
	if wc == nil {
		return
	}
	if claimed, err := h.store.ClaimPipelineRun(ctx, run.ID, w.ID, time.Now().UTC()); err != nil || !claimed {
		return
	}
	h.logPlacement(ctx, subject, "", "scheduler", w.ID, pout, placementWorkInfo{})
	h.notePlaced(subject)
	checkout, _ := h.WorkerCheckoutPath(ctx, w.ID, repo.RemoteURL)
	wc.markPipelineActive(run.ID)
	if !h.sendWorkerJSON(wc, protocol.MsgPipelineRun, protocol.PipelineRun{
		RunID: run.ID, RunSID: run.SID, Project: proj.Name,
		RepoName: repo.Name, RemoteURL: repo.RemoteURL, CheckoutPath: checkout,
		Ref: run.Ref, SHA: run.SHA, Pipeline: repo.Pipeline, Container: ctr,
	}) {
		_, _ = h.store.RequeuePipelineRun(ctx, run.ID, run.Requires, "the machine's link was busy; placed again", 0)
		return
	}
	gate.started(w.ID)
	h.logger.Info("pipeline run placed", "run", run.SID, "repo", repo.Name, "worker_id", w.ID, "worker", w.Name)
	if cur, err := h.store.GetPipelineRun(ctx, run.ID); err == nil {
		h.broadcastPipelineRun(ctx, cur)
	}
}

// pipelineRunOn returns the run a worker message names when it is running on wc's
// machine (ok false: unknown, ended, or placed elsewhere since; the message is stale).
func (h *Hub) pipelineRunOn(ctx context.Context, wc *workerConn, runID string) (store.PipelineRun, bool) {
	run, err := h.store.GetPipelineRun(ctx, runID)
	if err != nil || run.State != protocol.PipelineRunning || run.WorkerID != wc.id {
		return run, false
	}
	return run, true
}

// onPipelineStep records a step report.
func (h *Hub) onPipelineStep(ctx context.Context, wc *workerConn, env protocol.Envelope) {
	p, err := protocol.DecodePayload[protocol.PipelineStepReport](env)
	if err != nil {
		return
	}
	run, ok := h.pipelineRunOn(ctx, wc, p.RunID)
	if !ok {
		return
	}
	if p.SHA != "" && run.SHA == "" {
		_ = h.store.SetPipelineRunSHA(ctx, run.ID, p.SHA)
	}
	if err := h.store.UpsertPipelineStep(ctx, pipelineStepOf(run.ID, p)); err != nil {
		h.logger.Warn("store pipeline step failed", "run", run.SID, "step", p.Name, "err", err)
		return
	}
	if cur, err := h.store.GetPipelineRun(ctx, run.ID); err == nil {
		h.broadcastPipelineRun(ctx, cur)
	}
}

func pipelineStepOf(runID string, p protocol.PipelineStepReport) store.PipelineStep {
	st := store.PipelineStep{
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

// onPipelineResult records how a run ended. A refusal places the run again by the
// requires the machine read (or ends it after maxPipelineRefusals).
func (h *Hub) onPipelineResult(ctx context.Context, wc *workerConn, env protocol.Envelope) {
	p, err := protocol.DecodePayload[protocol.PipelineResult](env)
	if err != nil {
		return
	}
	wc.forgetPipeline(p.RunID)
	run, ok := h.pipelineRunOn(ctx, wc, p.RunID)
	if !ok {
		return
	}
	requires := run.Requires
	if p.Requires != nil {
		requires = hintsOfRequires(*p.Requires)
	}
	if p.State == protocol.PipelineRefused {
		if run.Refusals+1 < maxPipelineRefusals {
			if _, err := h.store.RequeuePipelineRun(ctx, run.ID, requires, cmpOr(h.workerLabel(ctx, wc.id), wc.id)+" refused it: "+p.Error, 1); err == nil {
				if p.SHA != "" {
					_ = h.store.SetPipelineRunSHA(ctx, run.ID, p.SHA)
				}
				if cur, err := h.store.GetPipelineRun(ctx, run.ID); err == nil {
					h.broadcastPipelineRun(ctx, cur)
				}
				h.kickScheduler()
				return
			}
		}
		p.State, p.Error = protocol.PipelineError, fmt.Sprintf("%d machines refused the run; the last said: %s", run.Refusals+1, p.Error)
	}
	if !protocol.PipelineFinal(p.State) {
		p.State, p.Error = protocol.PipelineError, cmpOr(p.Error, "the machine reported an unknown state "+p.State)
	}
	if p.Requires != nil {
		_ = h.store.SetPipelineRunRequires(ctx, run.ID, requires)
	}
	for _, s := range p.Steps {
		if err := h.store.UpsertPipelineStep(ctx, pipelineStepOf(run.ID, s)); err != nil {
			h.logger.Warn("store pipeline step failed", "run", run.SID, "step", s.Name, "err", err)
		}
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
	end := store.PipelineRunEnd{ID: run.ID, State: p.State, SHA: p.SHA, Error: p.Error, DigestJSON: digestJSON, At: at.UTC()}
	if p.State == protocol.PipelinePassed && len(p.Artifacts) > 0 {
		arts, err := h.runArtifacts(ctx, p.Artifacts)
		if err != nil {
			end.State, end.Error = protocol.PipelineError, err.Error()+"; run the pipeline again"
		} else {
			end.Artifacts = arts
		}
	}
	h.finishPipelineRun(ctx, end)
}

// runArtifacts checks a passed result's artifacts (each named once, its blob in the
// store) and converts them for the store.
func (h *Hub) runArtifacts(ctx context.Context, in []protocol.PipelineArtifact) ([]store.Artifact, error) {
	st := h.BlobStore()
	if st == nil {
		return nil, errors.New("the run has artifacts but this hub has no blob store")
	}
	seen := map[string]bool{}
	out := make([]store.Artifact, 0, len(in))
	for _, a := range in {
		name := strings.TrimSpace(a.Name)
		if name == "" || strings.ContainsAny(name, "/\\") || seen[name] {
			return nil, fmt.Errorf("artifact name %q is empty, a path or used twice", a.Name)
		}
		seen[name] = true
		dg, err := blob.ParseDigest(a.Digest)
		if err != nil {
			return nil, fmt.Errorf("artifact %s: %w", name, err)
		}
		info, err := st.Stat(ctx, dg)
		if err != nil {
			return nil, fmt.Errorf("artifact %s (%s) is not in the hub's blob store", name, dg)
		}
		out = append(out, store.Artifact{Step: a.Step, Name: name, Path: a.Path, Digest: string(dg), Size: info.Size})
	}
	return out, nil
}

// finishPipelineRun ends a run (once), with its artifacts, and runs what follows a
// run's end.
func (h *Hub) finishPipelineRun(ctx context.Context, end store.PipelineRunEnd) {
	ended, err := h.store.FinishPipelineRun(ctx, end)
	if err != nil {
		h.logger.Warn("finish pipeline run failed", "run_id", end.ID, "err", err)
		return
	}
	if !ended {
		return
	}
	run, err := h.store.GetPipelineRun(ctx, end.ID)
	if err != nil {
		return
	}
	h.logger.Info("pipeline run ended", "run", run.SID, "state", run.State, "sha", run.SHA, "artifacts", len(end.Artifacts), "err", run.Error)
	h.broadcastPipelineRun(ctx, run)
	h.onPipelineRunFinished(ctx, run)
	h.kickScheduler()
}

// onPipelineRunFinished runs once when a run ends (a passed run's artifacts are
// recorded by then): a failed run on the repo's default branch is a pulse trigger. This
// is where later phases hook a run's end (F3: build a release when every bound repo's
// latest default-branch run passed; an artifact is found with store.FindArtifact).
func (h *Hub) onPipelineRunFinished(ctx context.Context, run store.PipelineRun) {
	if run.State != protocol.PipelineFailed {
		return
	}
	repo, err := h.store.GetRepo(ctx, run.RepoID)
	if err != nil || !pipelineTriggerBranch(repo, run.Ref, "") {
		return
	}
	meta := pulseTriggerMeta{Kind: protocol.PulseTriggerPipelineFailed, ProjectID: run.ProjectID, ProjectLevel: true,
		Summary: pipelineFailureSummary(repo.Name, run)}
	if p, err := h.store.GetProject(ctx, run.ProjectID); err == nil {
		meta.ProjectName = p.Name
	}
	h.recordPulseTrigger(ctx, meta, run.WorkerID, "", "")
}

// pipelineFailureSummary names a failed run in a pulse: repo@commit, the failing step
// and the run ("api@1a2b3c4d build (pl7qk3m)").
func pipelineFailureSummary(repo string, run store.PipelineRun) string {
	s := repo
	if run.SHA != "" {
		s += "@" + shortSHA(run.SHA)
	}
	if step := failingStep(run); step != "" {
		s += " " + step
	}
	return s + " (" + run.SID + ")"
}

// failingStep is the name of the run's failing step ("" when none failed).
func failingStep(run store.PipelineRun) string {
	for _, s := range run.Steps {
		if s.State == protocol.StepFailed {
			return s.Name
		}
	}
	if d := pipelineDigest(run); d != nil && d.Verify != nil {
		return d.Verify.Step
	}
	return ""
}

func pipelineDigest(run store.PipelineRun) *protocol.RunDigest {
	if strings.TrimSpace(run.DigestJSON) == "" {
		return nil
	}
	var d protocol.RunDigest
	if json.Unmarshal([]byte(run.DigestJSON), &d, protocol.JSONOptions) != nil {
		return nil
	}
	return &d
}

// CancelPipelineRun stops a run: a queued one ends at once; a running one is stopped on
// its machine, which reports it canceled (or, when the machine is offline, it ends now
// and the machine's later report is ignored).
func (h *Hub) CancelPipelineRun(ctx context.Context, runID string) (store.PipelineRun, error) {
	run, err := h.store.GetPipelineRun(ctx, runID)
	if err != nil {
		return run, err
	}
	switch run.State {
	case protocol.PipelineQueued:
		h.finishPipelineRun(ctx, store.PipelineRunEnd{ID: run.ID, State: protocol.PipelineCanceled, At: time.Now().UTC()})
	case protocol.PipelineRunning:
		if wc := h.workerConnFor(run.WorkerID); wc != nil && h.sendWorkerJSON(wc, protocol.MsgPipelineCancel, protocol.PipelineCancel{RunID: run.ID}) {
			return run, nil
		}
		h.finishPipelineRun(ctx, store.PipelineRunEnd{ID: run.ID, State: protocol.PipelineCanceled,
			Error: "the machine was offline when the run was canceled", At: time.Now().UTC()})
	default:
		return run, fmt.Errorf("%w: run %s already ended (%s)", store.ErrInvalidWork, run.SID, run.State)
	}
	return h.store.GetPipelineRun(ctx, run.ID)
}

// failLostPipelineRuns ends the runs placed on wc's machine that it no longer runs (its
// syred restarted), once its spool replayed whatever results it had.
func (h *Hub) failLostPipelineRuns(ctx context.Context, wc *workerConn) {
	runs, err := h.store.ListPipelineRuns(ctx, store.PipelineRunFilter{WorkerID: wc.id, States: []string{protocol.PipelineRunning}})
	if err != nil {
		return
	}
	for _, r := range runs {
		if wc.isPipelineActive(r.ID) {
			continue
		}
		h.finishPipelineRun(ctx, store.PipelineRunEnd{ID: r.ID, State: protocol.PipelineError,
			Error: "the machine lost the run (syred restarted); it says nothing about the code", At: time.Now().UTC()})
	}
}

// pipelineSlotHolders adds the running pipeline runs to the machines' slot holders: a
// run occupies a slot like an issue run.
func (h *Hub) pipelineSlotHolders(ctx context.Context, add func(workerID, id string)) {
	runs, err := h.store.ListPipelineRuns(ctx, store.PipelineRunFilter{States: []string{protocol.PipelineRunning}})
	if err != nil {
		return
	}
	for _, r := range runs {
		add(r.WorkerID, pipelineSubject(r.ID))
	}
}

// markPipelineActive records that runID was sent on this connection, so a late
// finishReplay does not take it for a run the machine lost.
func (wc *workerConn) markPipelineActive(runID string) {
	wc.mu.Lock()
	if wc.activePipelines == nil {
		wc.activePipelines = map[string]bool{}
	}
	wc.activePipelines[runID] = true
	wc.mu.Unlock()
}

func (wc *workerConn) forgetPipeline(runID string) {
	wc.mu.Lock()
	delete(wc.activePipelines, runID)
	wc.mu.Unlock()
}

func (wc *workerConn) isPipelineActive(runID string) bool {
	wc.mu.Lock()
	defer wc.mu.Unlock()
	return wc.activePipelines[runID]
}

// --- views -------------------------------------------------------------------------

// PipelineRunView is a run as the REST API, the web app and fleet updates show it: the
// run with its repo's and machine's names, and its digest as text.
type PipelineRunView struct {
	store.PipelineRun
	Repo       string `json:"repo"`
	Machine    string `json:"machine,omitempty"`
	DigestText string `json:"digest_text,omitempty"`
	// Artifacts are a passed run's artifacts, by name (GET /api/blobs/{digest} serves
	// each).
	Artifacts []store.Artifact `json:"artifacts,omitempty"`
}

// pipelineRunView decorates run; tails drops the steps' output tails (the step tail
// endpoint serves them).
func (h *Hub) pipelineRunView(ctx context.Context, run store.PipelineRun, tails bool) PipelineRunView {
	v := PipelineRunView{PipelineRun: run}
	v.DigestJSON = ""
	if repo, err := h.store.GetRepo(ctx, run.RepoID); err == nil {
		v.Repo = repo.Name
	}
	if run.WorkerID != "" {
		if w, err := h.store.GetWorker(ctx, run.WorkerID); err == nil {
			v.Machine = w.Name
		}
	}
	if d := pipelineDigest(run); d != nil && run.State == protocol.PipelineFailed {
		v.DigestText = d.Text()
	}
	if run.State == protocol.PipelinePassed {
		if arts, err := h.store.ListArtifacts(ctx, store.ArtifactFilter{RunID: run.ID}); err == nil {
			slices.SortFunc(arts, func(a, b store.Artifact) int { return strings.Compare(a.Name, b.Name) })
			v.Artifacts = arts
		}
	}
	if !tails && len(run.Steps) > 0 {
		v.Steps = slices.Clone(run.Steps)
		for i := range v.Steps {
			v.Steps[i].OutputTail = ""
		}
	}
	return v
}

// broadcastPipelineRun tells browsers about a run (its steps without output tails).
func (h *Hub) broadcastPipelineRun(ctx context.Context, run store.PipelineRun) {
	if run.Steps == nil {
		if full, err := h.store.GetPipelineRun(ctx, run.ID); err == nil {
			run = full
		}
	}
	h.broadcastFleetUpdate("pipeline_run", h.pipelineRunView(ctx, run, false))
}

// resolvePipelineRun finds a run by id or sid.
func (h *Hub) resolvePipelineRun(ctx context.Context, ref string) (store.PipelineRun, error) {
	id, err := h.store.ResolveID(ctx, ids.PipelineRun, strings.TrimSpace(ref))
	if err != nil {
		return store.PipelineRun{}, err
	}
	return h.store.GetPipelineRun(ctx, id)
}

// --- inspect kind=pipeline -----------------------------------------------------------

// pipelineListLimit bounds the runs inspect lists.
const pipelineListLimit = 50

// inspectPipeline answers inspect kind=pipeline: one run (target a run's id or sid) with
// its steps and, for a failed run, the failing step's digest; else the recent runs of a
// project (target a project), a repo (target a repo, or repo= within the project), or
// the whole hub (no target), newest first.
func (s *FleetService) inspectPipeline(ctx context.Context, req InspectRequest) (InspectResult, error) {
	res := InspectResult{Target: req.Target, Kind: req.Kind, Repo: req.Repo}
	if req.Target != "" {
		if run, err := s.hub.resolvePipelineRun(ctx, req.Target); err == nil {
			applyPage(&res, protocol.PageText(s.hub.pipelineRunText(ctx, run), req.MaxLines, req.Offset))
			return res, nil
		}
	}
	f := store.PipelineRunFilter{Limit: pipelineListLimit}
	if req.Target != "" {
		if p, err := s.hub.resolveProject(ctx, req.Target); err == nil {
			f.ProjectID = p.ID
		} else if id, err := s.store.ResolveID(ctx, ids.Repo, req.Target); err == nil {
			f.RepoID = id
		} else {
			return InspectResult{}, &inspectFailure{Status: http.StatusNotFound, Msg: "no pipeline run, project or repo " + req.Target}
		}
	}
	if req.Repo != "" {
		repo, err := s.resolveRepoInProject(ctx, f.ProjectID, req.Repo)
		if err != nil {
			return InspectResult{}, &inspectFailure{Status: http.StatusNotFound, Msg: "no repo " + req.Repo}
		}
		res.Repo, f.RepoID = repo.Name, repo.ID
	}
	runs, err := s.store.ListPipelineRuns(ctx, f)
	if err != nil {
		return InspectResult{}, err
	}
	if len(runs) == 0 {
		res.MaxLines, res.Offset, res.Note = protocol.ClampInspectMaxLines(req.MaxLines), req.Offset, "no pipeline runs"
		return res, nil
	}
	names := s.hub.pipelineNames(ctx)
	lines := make([]string, 0, len(runs))
	for _, r := range runs {
		lines = append(lines, pipelineRunLine(r, names))
	}
	applyPage(&res, protocol.PageText(strings.Join(lines, "\n"), req.MaxLines, req.Offset))
	return res, nil
}

// pipelineNameIndex names repos and machines for run lines.
type pipelineNameIndex struct{ repos, machines map[string]string }

func (h *Hub) pipelineNames(ctx context.Context) pipelineNameIndex {
	ix := pipelineNameIndex{repos: map[string]string{}, machines: map[string]string{}}
	if repos, err := h.store.ListRepos(ctx, ""); err == nil {
		for _, r := range repos {
			ix.repos[r.ID] = r.Name
		}
	}
	if ws, err := h.store.ListWorkers(ctx); err == nil {
		for _, w := range ws {
			ix.machines[w.ID] = w.Name
		}
	}
	return ix
}

// pipelineRunLine is one run in a list: "pl7qk3m api main@1a2b3c4d5e6f failed (build) on
// node-01 12-06 14:02".
func pipelineRunLine(r store.PipelineRun, ix pipelineNameIndex) string {
	var b strings.Builder
	b.WriteString(r.SID + " " + cmpOr(ix.repos[r.RepoID], r.RepoID) + " " + pipelineAt(r) + " " + r.State)
	if step := failingStep(r); step != "" && r.State == protocol.PipelineFailed {
		b.WriteString(" (" + step + ")")
	}
	if m := ix.machines[r.WorkerID]; m != "" {
		b.WriteString(" on " + m)
	}
	b.WriteString(" " + r.CreatedAt.Local().Format("01-02 15:04"))
	return b.String()
}

// pipelineAt is "ref@commit" (either may be missing).
func pipelineAt(r store.PipelineRun) string {
	switch {
	case r.Ref != "" && r.SHA != "":
		return r.Ref + "@" + shortSHA(r.SHA)
	case r.SHA != "":
		return shortSHA(r.SHA)
	}
	return r.Ref
}

// pipelineRunText is one run for inspect: what and where, its steps, and the failing
// step's digest (at most protocol.DigestMaxTokens).
func (h *Hub) pipelineRunText(ctx context.Context, run store.PipelineRun) string {
	v := h.pipelineRunView(ctx, run, false)
	var b strings.Builder
	fmt.Fprintf(&b, "run: %s %s %s (%s", run.SID, v.Repo, pipelineAt(run), run.Trigger)
	if run.TaskID != "" {
		if t, err := h.store.GetTask(ctx, run.TaskID); err == nil {
			fmt.Fprintf(&b, " of %s", t.SID)
		}
	}
	b.WriteString(")\nstate: " + run.State)
	if v.Machine != "" {
		b.WriteString(" on " + v.Machine)
	}
	if run.StartedAt != nil && run.FinishedAt != nil {
		b.WriteString(" in " + run.FinishedAt.Sub(*run.StartedAt).Round(time.Second).String())
	}
	if len(run.Steps) > 0 {
		parts := make([]string, 0, len(run.Steps))
		for _, s := range run.Steps {
			p := s.Name + " " + s.State
			if s.State == protocol.StepFailed {
				p += fmt.Sprintf(" exit %d", s.Exit)
			}
			if s.DurationMS > 0 {
				p += " " + (time.Duration(s.DurationMS) * time.Millisecond).Round(time.Second).String()
			}
			parts = append(parts, p)
		}
		b.WriteString("\nsteps: " + strings.Join(parts, "; "))
	}
	if len(v.Artifacts) > 0 {
		b.WriteString("\nartifacts: " + artifactsLine(v.Artifacts))
	}
	if run.Error != "" {
		b.WriteString("\nerror: " + oneLine(run.Error, 300))
	}
	if v.DigestText != "" {
		b.WriteString("\ndigest:\n" + v.DigestText)
	}
	return b.String()
}

// maxInspectArtifacts bounds the artifacts a run's inspect text names.
const maxInspectArtifacts = 8

// artifactsLine names a run's artifacts for inspect: "api-linux-amd64 12.3 MiB
// sha256:1a2b3c4d5e6f (build); …", at most maxInspectArtifacts and how many more.
func artifactsLine(arts []store.Artifact) string {
	parts := make([]string, 0, min(len(arts), maxInspectArtifacts)+1)
	for i, a := range arts {
		if i == maxInspectArtifacts {
			parts = append(parts, fmt.Sprintf("+%d more", len(arts)-i))
			break
		}
		dg := a.Digest
		if len(dg) > len("sha256:")+12 {
			dg = dg[:len("sha256:")+12]
		}
		parts = append(parts, fmt.Sprintf("%s %s %s (%s)", a.Name, humanBytes(a.Size), dg, a.Step))
	}
	return strings.Join(parts, "; ")
}
