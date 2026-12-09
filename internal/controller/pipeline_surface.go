package controller

import (
	"cmp"
	"context"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/BryanSant/syre/internal/events"
	"github.com/BryanSant/syre/internal/fleetapi"
	"github.com/BryanSant/syre/internal/gitutil"
	"github.com/BryanSant/syre/internal/ids"
	"github.com/BryanSant/syre/internal/pipeline"
	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/textutil"
)

// The Orchestrator's surface of the pipeline domain (internal/pipeline): inspect
// kind=pipeline and the pipeline_failed pulse trigger. Both only call the domain's
// Service and read its events; the runs themselves are the domain's.

// onPipelineRunFinished subscribes to pipeline.RunFinished: a failed run on the repo's
// default branch is a pulse trigger. A redelivered event records the trigger again; the
// pulse shows it once more, which is harmless.
func (h *Hub) onPipelineRunFinished(ctx context.Context, _ events.Meta, ev pipeline.RunFinished) error {
	if ev.State != protocol.PipelineFailed || !ev.DefaultBranch {
		return nil
	}
	h.recordProjectPulse(ctx, protocol.PulseTriggerPipelineFailed, ev.ProjectID, ev.MachineID, pipelineFailureSummary(ev))
	return nil
}

// pipelineFailureSummary names a failed run in a pulse: repo@commit, the failing step
// and the run ("api@1a2b3c4d build (pl7qk3m)").
func pipelineFailureSummary(ev pipeline.RunFinished) string {
	s := ev.Repo
	if ev.SHA != "" {
		s += "@" + gitutil.ShortSHA(ev.SHA)
	}
	if ev.FailedStep != "" {
		s += " " + ev.FailedStep
	}
	return s + " (" + ev.RunSID + ")"
}

// pipelineListLimit bounds the runs inspect lists.
const pipelineListLimit = 50

// inspectPipeline answers inspect kind=pipeline: one run (target a run's id or sid) with
// its steps and, for a failed run, the failing step's digest; else the recent runs of a
// project (target a project), a repo (target a repo, or repo= within the project), or
// the whole hub (no target), newest first.
func (s *FleetService) inspectPipeline(ctx context.Context, req fleetapi.InspectRequest) (fleetapi.InspectResult, error) {
	pipes := s.hub.mods.pipelines
	if pipes == nil {
		return fleetapi.InspectResult{}, &fleetapi.InspectFailure{Status: http.StatusServiceUnavailable, Msg: "this hub runs no pipelines"}
	}
	res := fleetapi.InspectResult{Target: req.Target, Kind: req.Kind, Repo: req.Repo}
	if req.Target != "" {
		if run, err := pipes.Get(ctx, req.Target); err == nil {
			fleetapi.ApplyPage(&res, protocol.PageText(s.hub.pipelineRunText(ctx, run), req.MaxLines, req.Offset))
			return res, nil
		}
	}
	f := pipeline.RunFilter{Limit: pipelineListLimit}
	if req.Target != "" {
		if p, err := s.hub.resolveProject(ctx, req.Target); err == nil {
			f.ProjectID = p.ID
		} else if id, err := s.store.ResolveID(ctx, ids.Repo, req.Target); err == nil {
			f.RepoID = id
		} else {
			return fleetapi.InspectResult{}, &fleetapi.InspectFailure{Status: http.StatusNotFound, Msg: "no pipeline run, project or repo " + req.Target}
		}
	}
	if req.Repo != "" {
		repo, err := s.resolveRepoInProject(ctx, f.ProjectID, req.Repo)
		if err != nil {
			return fleetapi.InspectResult{}, &fleetapi.InspectFailure{Status: http.StatusNotFound, Msg: "no repo " + req.Repo}
		}
		res.Repo, f.RepoID = repo.Name, repo.ID
	}
	runs, err := pipes.List(ctx, f)
	if err != nil {
		return fleetapi.InspectResult{}, err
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
	fleetapi.ApplyPage(&res, protocol.PageText(strings.Join(lines, "\n"), req.MaxLines, req.Offset))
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
func pipelineRunLine(r pipeline.Run, ix pipelineNameIndex) string {
	var b strings.Builder
	b.WriteString(r.SID + " " + cmp.Or(ix.repos[r.RepoID], r.RepoID) + " " + pipelineAt(r) + " " + r.State)
	if step := pipeline.FailingStep(r); step != "" && r.State == protocol.PipelineFailed {
		b.WriteString(" (" + step + ")")
	}
	if m := ix.machines[r.WorkerID]; m != "" {
		b.WriteString(" on " + m)
	}
	b.WriteString(" " + r.CreatedAt.Local().Format("01-02 15:04"))
	return b.String()
}

// pipelineAt is "ref@commit" (either may be missing).
func pipelineAt(r pipeline.Run) string {
	switch {
	case r.Ref != "" && r.SHA != "":
		return r.Ref + "@" + gitutil.ShortSHA(r.SHA)
	case r.SHA != "":
		return gitutil.ShortSHA(r.SHA)
	}
	return r.Ref
}

// pipelineRunText is one run for inspect: what and where, its steps, and the failing
// step's digest (at most protocol.DigestMaxTokens).
func (h *Hub) pipelineRunText(ctx context.Context, run pipeline.Run) string {
	v := h.mods.pipelines.View(ctx, run, false)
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
	if len(v.Images) > 0 {
		parts := make([]string, 0, len(v.Images))
		for i, im := range v.Images {
			if i == maxInspectArtifacts {
				parts = append(parts, fmt.Sprintf("+%d more", len(v.Images)-i))
				break
			}
			dg := im.Digest
			if len(dg) > len("sha256:")+12 {
				dg = dg[:len("sha256:")+12]
			}
			parts = append(parts, fmt.Sprintf("%s %s %s", im.Name, textutil.HumanBytes(im.Size), dg))
		}
		b.WriteString("\nimages: " + strings.Join(parts, "; "))
	}
	if run.Error != "" {
		b.WriteString("\nerror: " + textutil.Clip(run.Error, 300))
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
func artifactsLine(arts []pipeline.Artifact) string {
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
		parts = append(parts, fmt.Sprintf("%s %s %s (%s)", a.Name, textutil.HumanBytes(a.Size), dg, a.Step))
	}
	return strings.Join(parts, "; ")
}
