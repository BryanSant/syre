package pipeline

import (
	"context"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/BryanSant/syre/internal/gitutil"
	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/worker/guard"
	"github.com/BryanSant/syre/internal/worker/hublink"
	"github.com/BryanSant/syre/internal/worker/launch"
	"github.com/BryanSant/syre/internal/worker/spool"
)

// The pipeline domain's syred side (docs/design/factory.md, "Pipeline runs";
// docs/design/modules.md): pipeline runs at a commit on this machine, the run itself
// being RunAtCommit. It registers with the daemon's hublink.Registry: pipeline.run
// starts a run in the background, pipeline.cancel stops it; its step reports and result
// are spooled, so a run that ends while the hub is away is reported when it is back; the
// runs in progress are listed in worker.hello. A passed run's artifacts are uploaded
// over the link first (Host.Upload): the run stays active, its checkout in place, until
// the hub confirmed them.

// Host is what the module needs of the daemon.
type Host interface {
	hublink.Sender
	// Refusal is why this machine refuses new work of class work now (directives, the
	// machine policy); "" admits it.
	Refusal(work string) string
	// WorkdirRoot is where runs' checkouts and clones go, and the roots syred may use.
	WorkdirRoot() (root string, allowed []string, err error)
	// Machine is this machine as a pipeline's requires see it.
	Machine() Machine
	// Upload puts a passed run's hashed artifacts into the hub's blob store, returning
	// once the hub confirmed every one.
	Upload(ctx context.Context, runID string, arts []Artifact) error
	// Clone clones remoteURL into dir, or brings a clone there up to date (hosted: the
	// hub hosts the repo, and the clone asks syred for the machine credential).
	Clone(ctx context.Context, remoteURL, dir string, hosted bool) error
}

// cloneTimeout bounds cloning a repo that has no checkout here.
const cloneTimeout = 10 * time.Minute

// Module runs pipeline runs for the hub.
type Module struct {
	host   Host
	logger *slog.Logger
	runs   pipelineRuns
}

// NewModule returns the module, registered with r.
func NewModule(r *hublink.Registry, host Host, logger *slog.Logger) *Module {
	if logger == nil {
		logger = slog.Default()
	}
	m := &Module{host: host, logger: logger}
	r.Handle(protocol.MsgPipelineRun, m.onRun)
	r.Handle(protocol.MsgPipelineCancel, m.onCancel)
	r.Handle(protocol.MsgPipelineGate, m.onGate)
	r.Spool(protocol.MsgPipelineStep, spool.ClassTaskEvent)
	r.Spool(protocol.MsgPipelineResult, spool.ClassFinalStatus)
	r.ReportActive(ActiveKind, m.runs.ids)
	return m
}

// ActiveKind keys the runs in progress in worker.hello (the hub's pipeline.ActiveKind).
const ActiveKind = "pipeline"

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

// onRun handles pipeline.run.
func (m *Module) onRun(ctx context.Context, env protocol.Envelope) {
	p, err := protocol.DecodePayload[protocol.PipelineRun](env)
	if err != nil || p.RunID == "" {
		m.logger.Warn("decode pipeline.run failed", "err", err)
		return
	}
	m.start(ctx, p)
}

// onCancel handles pipeline.cancel.
func (m *Module) onCancel(_ context.Context, env protocol.Envelope) {
	p, err := protocol.DecodePayload[protocol.PipelineCancel](env)
	if err != nil {
		return
	}
	if !m.runs.cancel(p.RunID) {
		// Not running here (it ended, or syred restarted): say so, so the hub does not
		// wait for a result that will never come.
		m.host.Send(protocol.MsgPipelineResult, protocol.PipelineResult{RunID: p.RunID, State: protocol.PipelineCanceled, FinishedAt: time.Now().UTC()})
	}
}

// start admits a run (directives and the machine policy, as for any new work) and runs
// it in the background.
func (m *Module) start(daemonCtx context.Context, p protocol.PipelineRun) {
	if msg := m.host.Refusal(protocol.WorkPipeline); msg != "" {
		m.logger.Info("refused a pipeline run", "run", p.RunSID, "reason", msg)
		m.host.Send(protocol.MsgPipelineResult, protocol.PipelineResult{RunID: p.RunID, SHA: p.SHA, State: protocol.PipelineRefused, Error: msg, FinishedAt: time.Now().UTC()})
		return
	}
	ctx, cancel := context.WithCancel(daemonCtx)
	if !m.runs.add(p.RunID, cancel) {
		cancel()
		return
	}
	m.logger.Info("pipeline run started", "run", p.RunSID, "repo", p.RepoName, "ref", p.Ref, "sha", p.SHA)
	go func() {
		defer cancel()
		res := m.run(ctx, p)
		if hubCanceled := m.runs.remove(p.RunID); res.State == protocol.PipelineCanceled && !hubCanceled {
			// syred is stopping, not the hub's cancel: the run was lost, not canceled.
			res.State, res.Error = protocol.PipelineError, "syred stopped during the run"
		}
		m.logger.Info("pipeline run ended", "run", p.RunSID, "state", res.State, "err", res.Error)
		m.host.Send(protocol.MsgPipelineResult, res)
	}()
}

// Active lists the runs in progress.
func (m *Module) Active() []string { return m.runs.ids() }

// run finds the repo's checkout (or clones it) and runs p at its commit.
func (m *Module) run(ctx context.Context, p protocol.PipelineRun) protocol.PipelineResult {
	fail := func(err error) protocol.PipelineResult {
		return protocol.PipelineResult{RunID: p.RunID, SHA: p.SHA, State: protocol.PipelineError, Error: err.Error(), FinishedAt: time.Now().UTC()}
	}
	for _, seg := range []string{p.RunSID, p.RepoName} {
		if err := gitutil.ValidatePathSegment(seg); err != nil {
			return fail(err)
		}
	}
	root, allowed, err := m.host.WorkdirRoot()
	if err != nil {
		return fail(fmt.Errorf("workdir root: %w", err))
	}
	repoRoot, err := checkout(ctx, root, allowed, p, m.host.Clone)
	if err != nil {
		return fail(err)
	}
	return RunAtCommit(ctx, CommitRun{
		Run:      p,
		RepoRoot: repoRoot,
		Workdir:  gitutil.PipelineWorkdir(root, p.RunSID),
		Machine:  m.host.Machine(),
		Guard: &launch.Spec{
			Owner: "pipeline:" + p.RunID, Kind: "pipeline", Priority: guard.PriorityIssue, Headless: true,
			Agent: "pipeline", Container: p.Container,
		},
		Upload: func(ctx context.Context, arts []Artifact) error {
			return m.host.Upload(ctx, p.RunID, arts)
		},
	}, func(r protocol.PipelineStepReport) { m.host.Send(protocol.MsgPipelineStep, r) })
}

// checkout is the repository a run's checkout is added to: the checkout the hub named,
// else a clone of the remote under <workdir root>/.syre/clones (shared with issue runs,
// fetched when it is there already).
func checkout(ctx context.Context, workdirRoot string, allowedRoots []string, p protocol.PipelineRun,
	clone func(ctx context.Context, remoteURL, dir string, hosted bool) error) (string, error) {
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
	key, err := gitutil.RepoDirKey(p.RepoID)
	if err != nil {
		return "", fmt.Errorf("clone %s: %w", p.RepoName, err)
	}
	dir := gitutil.CloneDir(workdirRoot, key)
	cctx, cancel := context.WithTimeout(ctx, cloneTimeout)
	defer cancel()
	if err := clone(cctx, p.RemoteURL, dir, p.Hosted); err != nil {
		return "", err
	}
	top, ok := gitutil.IsGitRepo(ctx, dir)
	if !ok {
		return "", fmt.Errorf("clone %s of %s is not a git repository", dir, p.RepoName)
	}
	return top, nil
}
