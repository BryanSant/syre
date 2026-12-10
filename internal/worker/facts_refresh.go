package worker

import (
	"context"
	"os"
	"sync"
	"time"

	"github.com/BryanSant/syre/internal/protocol"
)

// factsRefreshBudget backstops one facts refresh. Every probe in it has its own hard
// deadline (executil.Probe) and they run in parallel, so a refresh normally ends within
// the slowest single probe; the budget only caps a pathological sum.
const factsRefreshBudget = 30 * time.Second

func (d *Daemon) prober() Prober {
	if d.Prober != nil {
		return d.Prober
	}
	return defaultProber
}

// baseFacts are the facts worker.hello carries when none are cached: the prober's base
// facts (CPU, RAM, OS, virtualization from local files) plus the daemon's own. No
// external command runs, so the hello goes out at once whatever the host's tools do.
func (d *Daemon) baseFacts(ctx context.Context) protocol.MachineFacts {
	f := d.prober().BaseFacts(ctx)
	d.annotateLocalFacts(&f)
	return f
}

// annotateLocalFacts adds what the daemon knows itself: its workdir root and guardrails.
func (d *Daemon) annotateLocalFacts(f *protocol.MachineFacts) {
	if f.WorkdirRoot == "" && d.runner != nil {
		if root, err := d.runner.peekWorkdirRoot(); err == nil {
			f.WorkdirRoot = root
		}
	}
	d.annotateGuardFacts(f)
}

// refreshFacts collects the full machine facts and caches them for the next reconnect.
// One refresh runs at a time: a caller arriving while one is in flight waits for that one
// (or for its own ctx) instead of starting another, so a slow host never piles up
// probes. The refresh is detached from the caller's ctx, so a dropped connection does not
// cut it short and cache partial facts; it is bounded by its probes' deadlines. When ctx
// ends first, the last cached facts (possibly none) are returned.
func (d *Daemon) refreshFacts(ctx context.Context) protocol.MachineFacts {
	d.factsMu.Lock()
	run := d.factsRun
	if run == nil {
		run = make(chan struct{})
		d.factsRun = run
		go func() {
			f := d.collectFacts()
			d.factsMu.Lock()
			d.lastFacts = &f
			d.factsRun = nil
			d.factsMu.Unlock()
			close(run)
		}()
	}
	d.factsMu.Unlock()
	select {
	case <-run:
	case <-ctx.Done():
	}
	f, _ := d.cachedFacts()
	return f
}

// collectFacts runs one full collection: base facts, then the bounded probes, the
// config's declared probes, the checkout scan and the home survey, all at once.
func (d *Daemon) collectFacts() protocol.MachineFacts {
	ctx, cancel := context.WithTimeout(context.Background(), factsRefreshBudget)
	defer cancel()
	p := d.prober()
	f := p.BaseFacts(ctx)

	var wg sync.WaitGroup
	declared := protocol.MachineFacts{Tools: map[string]string{}}
	var checkouts []protocol.ReportedCheckout
	var homeFolders, workspaceRoots []protocol.HomeFolder
	var agentUse []protocol.AgentUse
	wg.Go(func() { agentUse = d.agentUse(ctx) })
	wg.Go(func() { p.ProbeFacts(ctx, &f) })
	wg.Go(func() { runDeclaredProbes(ctx, d.cfg.Probes, &declared) })
	wg.Go(func() { checkouts = d.collectCheckouts(ctx, false) })
	wg.Go(func() {
		home, err := os.UserHomeDir()
		if err != nil {
			return
		}
		homeFolders = surveyHome(home, d.checkoutRoots())
		probeCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
		workspaceRoots = probeWorkspaceRoots(probeCtx, home, d.checkoutRoots())
		cancel()
	})
	wg.Wait()

	if len(declared.Tools) > 0 {
		if f.Tools == nil {
			f.Tools = map[string]string{}
		}
		for k, v := range declared.Tools {
			f.Tools[k] = v
		}
	}
	if len(f.Checkouts) == 0 {
		f.Checkouts = checkouts
	}
	if len(f.HomeFolders) == 0 {
		f.HomeFolders = homeFolders
	}
	if len(f.WorkspaceRoots) == 0 {
		f.WorkspaceRoots = workspaceRoots
	}
	f.AgentUse = agentUse
	d.annotateLocalFacts(&f)
	return f
}
