package worker

import (
	"context"
	"fmt"
	"runtime"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/BryanSant/syre/internal/gitutil"
	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/worker/guard"
	"github.com/BryanSant/syre/internal/worker/launch"
	"github.com/BryanSant/syre/internal/worker/pipeline"
)

// Pipeline runs at a commit on this machine (docs/design/factory.md, "Pipeline runs";
// the run itself is internal/worker/pipeline RunAtCommit). pipeline.run starts one in
// the background, pipeline.cancel stops it; its step reports and result go through the
// spool, so a run that ends while the hub is away is reported when it is back. A passed
// run's artifacts are uploaded over the link first (daemon_blob.go): the run stays
// active, its worktree in place, until the hub confirmed them.

// pipelineRuns are the runs in progress here.
type pipelineRuns struct {
	mu     sync.Mutex
	active map[string]*activePipelineRun
}

type activePipelineRun struct {
	cancel context.CancelFunc
	// canceled is set when the hub asked to stop the run (not when syred is stopping).
	canceled bool
}

// add records a run; false when it is already running (a repeated pipeline.run).
func (p *pipelineRuns) add(runID string, cancel context.CancelFunc) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.active == nil {
		p.active = map[string]*activePipelineRun{}
	}
	if _, ok := p.active[runID]; ok {
		return false
	}
	p.active[runID] = &activePipelineRun{cancel: cancel}
	return true
}

// remove forgets a run and reports whether the hub canceled it.
func (p *pipelineRuns) remove(runID string) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	r := p.active[runID]
	delete(p.active, runID)
	return r != nil && r.canceled
}

// cancel stops a run; false when it is not running here.
func (p *pipelineRuns) cancel(runID string) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	r := p.active[runID]
	if r == nil {
		return false
	}
	r.canceled = true
	r.cancel()
	return true
}

// ids lists the runs in progress (worker.hello).
func (p *pipelineRuns) ids() []string {
	p.mu.Lock()
	defer p.mu.Unlock()
	out := make([]string, 0, len(p.active))
	for id := range p.active {
		out = append(out, id)
	}
	slices.Sort(out)
	return out
}

// handlePipelineMessage handles pipeline.run and pipeline.cancel; it reports whether env
// was one.
func (d *Daemon) handlePipelineMessage(ctx context.Context, env protocol.Envelope) bool {
	switch env.Type {
	case protocol.MsgPipelineRun:
		p, err := protocol.DecodePayload[protocol.PipelineRun](env)
		if err != nil || p.RunID == "" {
			d.logger.Warn("decode pipeline.run failed", "err", err)
			return true
		}
		d.startPipelineRun(ctx, p)
	case protocol.MsgPipelineCancel:
		p, err := protocol.DecodePayload[protocol.PipelineCancel](env)
		if err != nil {
			return true
		}
		if !d.pipelines.cancel(p.RunID) {
			// Not running here (it ended, or syred restarted): say so, so the hub does not
			// wait for a result that will never come.
			d.sendJSON(protocol.MsgPipelineResult, protocol.PipelineResult{RunID: p.RunID, State: protocol.PipelineCanceled, FinishedAt: time.Now().UTC()})
		}
	default:
		return false
	}
	return true
}

// startPipelineRun admits a run (directives and the machine policy, as for any new
// work) and runs it in the background.
func (d *Daemon) startPipelineRun(daemonCtx context.Context, p protocol.PipelineRun) {
	if msg := d.admissionRefusal(protocol.WorkPipeline, ""); msg != "" {
		d.logger.Info("refused a pipeline run", "run", p.RunSID, "reason", msg)
		d.sendJSON(protocol.MsgPipelineResult, protocol.PipelineResult{RunID: p.RunID, SHA: p.SHA, State: protocol.PipelineRefused, Error: msg, FinishedAt: time.Now().UTC()})
		return
	}
	ctx, cancel := context.WithCancel(daemonCtx)
	if !d.pipelines.add(p.RunID, cancel) {
		cancel()
		return
	}
	d.logger.Info("pipeline run started", "run", p.RunSID, "repo", p.RepoName, "ref", p.Ref, "sha", p.SHA)
	go func() {
		defer cancel()
		res := d.runPipeline(ctx, p)
		if hubCanceled := d.pipelines.remove(p.RunID); res.State == protocol.PipelineCanceled && !hubCanceled {
			// syred is stopping, not the hub's cancel: the run was lost, not canceled.
			res.State, res.Error = protocol.PipelineError, "syred stopped during the run"
		}
		d.logger.Info("pipeline run ended", "run", p.RunSID, "state", res.State, "err", res.Error)
		d.sendJSON(protocol.MsgPipelineResult, res)
	}()
}

// runPipeline finds the repo's checkout (or clones it) and runs p at its commit.
func (d *Daemon) runPipeline(ctx context.Context, p protocol.PipelineRun) protocol.PipelineResult {
	fail := func(err error) protocol.PipelineResult {
		return protocol.PipelineResult{RunID: p.RunID, SHA: p.SHA, State: protocol.PipelineError, Error: err.Error(), FinishedAt: time.Now().UTC()}
	}
	for _, seg := range []string{p.RunSID, p.RepoName} {
		if err := gitutil.ValidatePathSegment(seg); err != nil {
			return fail(err)
		}
	}
	root, err := resolveWorkdirRoot("", d.cfg.AllowedRoots)
	if err != nil {
		return fail(fmt.Errorf("workdir root: %w", err))
	}
	repoRoot, err := pipelineCheckout(ctx, root, d.cfg.AllowedRoots, p)
	if err != nil {
		return fail(err)
	}
	return pipeline.RunAtCommit(ctx, pipeline.CommitRun{
		Run:      p,
		RepoRoot: repoRoot,
		Workdir:  gitutil.PipelineWorkdir(root, p.RunSID),
		Machine:  d.pipelineMachine(),
		Guard: &launch.Spec{
			Owner: "pipeline:" + p.RunID, Kind: "pipeline", Priority: guard.PriorityIssue, Headless: true,
			Agent: "pipeline", Container: p.Container,
		},
		Upload: func(ctx context.Context, arts []pipeline.Artifact) error {
			return d.uploadArtifacts(ctx, p.RunID, arts)
		},
	}, func(r protocol.PipelineStepReport) { d.sendJSON(protocol.MsgPipelineStep, r) })
}

// pipelineCheckout is the repository a run's worktree is added to: the checkout the hub
// named, else a clone of the remote under <workdir root>/.syre/clones (shared with issue
// runs, fetched when it is there already).
func pipelineCheckout(ctx context.Context, workdirRoot string, allowedRoots []string, p protocol.PipelineRun) (string, error) {
	if c := strings.TrimSpace(p.CheckoutPath); c != "" {
		dir, err := gitutil.ValidateWorkdir(c, allowedRoots)
		if err != nil {
			return "", fmt.Errorf("checkout of %s: %w", p.RepoName, err)
		}
		top, ok := gitutil.IsGitRepo(ctx, dir)
		if !ok {
			return "", fmt.Errorf("checkout %s of %s is not a git repository", dir, p.RepoName)
		}
		return top, nil
	}
	if strings.TrimSpace(p.RemoteURL) == "" {
		return "", fmt.Errorf("no checkout of %s here and no remote to clone it from", p.RepoName)
	}
	dir := gitutil.CloneDir(workdirRoot, p.RepoName)
	cctx, cancel := context.WithTimeout(ctx, migrateGitTimeout)
	defer cancel()
	if err := gitutil.CloneRepo(cctx, p.RemoteURL, dir); err != nil {
		return "", err
	}
	top, ok := gitutil.IsGitRepo(ctx, dir)
	if !ok {
		return "", fmt.Errorf("clone %s of %s is not a git repository", dir, p.RepoName)
	}
	return top, nil
}

// pipelineMachine is this machine as a pipeline's requires see it.
func (d *Daemon) pipelineMachine() pipeline.Machine {
	m := pipeline.Machine{ID: d.cfg.WorkerID, Name: d.cfg.Name, HostGroup: d.cfg.HostGroup, OS: runtime.GOOS, Arch: runtime.GOARCH}
	if f, ok := d.cachedFacts(); ok {
		m.RAMMB, m.Tools = f.RAMTotalMB, f.Tools
		for _, g := range f.GPUs {
			if !g.Integrated {
				m.GPU = true
			}
		}
	}
	return m
}
