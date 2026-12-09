package controller

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/BryanSant/syre/internal/cause"
	"github.com/BryanSant/syre/internal/fleetapi"
	"github.com/BryanSant/syre/internal/ids"
	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/routing"
	"github.com/BryanSant/syre/internal/store"
)

// FanOutKind is a fleet-wide operation (FanOutRequest.Kind).
type FanOutKind string

const (
	FanOutCheckoutCleanup FanOutKind = "checkout_cleanup" // remove matching Syre checkouts
	FanOutAgentSweep      FanOutKind = "agent_sweep"      // dispatch an agent to every matching machine
)

// FanOutStatus is what a fan-out did on one machine (FanOutMachineOutcome.Status).
type FanOutStatus string

const (
	FanOutNoOp       FanOutStatus = "no_op"
	FanOutMatched    FanOutStatus = "matched"
	FanOutCleaned    FanOutStatus = "cleaned"
	FanOutDispatched FanOutStatus = "dispatched"
	FanOutSkipped    FanOutStatus = "skipped" // outside the chat's machines, or drained
	FanOutHeld       FanOutStatus = "held"
	FanOutError      FanOutStatus = "error"
)

// FanOutRequest controls a fleet-wide parallel operation with deterministic daemon pre-checking
// so machines without relevant work are short-circuited at zero agent LLM token cost.
type FanOutRequest struct {
	Kind           FanOutKind              `json:"kind"`
	WorkerSelector fleetapi.WorkerSelector `json:"worker_selector,omitzero"`
	Query          string                  `json:"query,omitempty"`     // substring match (e.g. "epic-123")
	RootPath       string                  `json:"root_path,omitempty"` // optional root to inspect per host
	Apply          bool                    `json:"apply,omitzero"`      // for checkout_cleanup: actually delete removable matches
	Agent          string                  `json:"agent,omitempty"`     // for agent_sweep
	Prompt         string                  `json:"prompt,omitempty"`    // for agent_sweep
	Precheck       bool                    `json:"precheck,omitzero"`   // if true for agent_sweep, skip machines with 0 deterministic matches
	PermissionMode string                  `json:"permission_mode,omitempty"`
}

type FanOutMachineOutcome struct {
	WorkerID      string                       `json:"worker_id"`
	WorkerName    string                       `json:"worker_name"`
	Status        FanOutStatus                 `json:"status"`
	Matches       []protocol.CheckoutScanMatch `json:"matches,omitempty"`
	CleanedCount  int                          `json:"cleaned_count,omitzero"`
	DispatchedIDs []string                     `json:"dispatched_task_ids,omitempty"`
	Error         string                       `json:"error,omitempty"`
}

type FanOutResult struct {
	Kind              FanOutKind             `json:"kind"`
	TotalMachines     int                    `json:"total_machines"`
	NoOpMachines      int                    `json:"no_op_machines"`
	ActedMachines     int                    `json:"acted_machines"`
	TotalMatches      int                    `json:"total_matches"`
	TotalCleaned      int                    `json:"total_cleaned"`
	DispatchedTaskIDs []string               `json:"dispatched_task_ids,omitempty"`
	Machines          []FanOutMachineOutcome `json:"machines"`
}

// FanOutFleet executes a parallel operation across all online machines matching selector.
// Machines with no work are short-circuited deterministically by syred without invoking any coding agent.
func (s *FleetService) FanOutFleet(ctx context.Context, req FanOutRequest) (FanOutResult, error) {
	kind := FanOutKind(strings.ToLower(strings.TrimSpace(string(req.Kind))))
	switch kind {
	case "":
		kind = FanOutCheckoutCleanup
	case FanOutCheckoutCleanup, FanOutAgentSweep:
	default:
		return FanOutResult{}, fmt.Errorf("unknown fan-out kind %q", req.Kind)
	}
	req.WorkerSelector.WorkerID = ids.Resolve(ctx, s.store, ids.Machine, req.WorkerSelector.WorkerID)
	permMode := store.PermissionMode(req.PermissionMode)
	if permMode == "" {
		permMode = store.PermissionFullAccess
	}
	f := &fanOut{s: s, req: req, kind: kind, permMode: permMode}
	targets, skipped, err := f.targets(ctx)
	if err != nil {
		return FanOutResult{}, err
	}

	f.out = FanOutResult{
		Kind:              kind,
		TotalMachines:     len(targets),
		DispatchedTaskIDs: []string{},
		Machines:          make([]FanOutMachineOutcome, len(targets)),
	}
	if len(targets) == 0 {
		f.out.Machines = append(f.out.Machines, skipped...)
		return f.out, nil
	}

	var wg sync.WaitGroup
	for i, wk := range targets {
		wg.Add(1)
		go func(idx int, w store.Worker) {
			defer wg.Done()
			f.out.Machines[idx] = f.runMachine(ctx, w)
		}(i, wk)
	}
	wg.Wait()
	f.out.Machines = append(f.out.Machines, skipped...)
	return f.out, nil
}

// fanOut is one FanOutFleet run: the normalized request and the result its
// machines' goroutines fill (the totals under mu, each its own Machines slot).
type fanOut struct {
	s        *FleetService
	req      FanOutRequest
	kind     FanOutKind
	permMode store.PermissionMode
	mu       sync.Mutex
	out      FanOutResult
}

// targets returns the connected machines the fan-out runs on, and the outcomes of
// those it skips: outside the chat's machines, drained (for a sweep) or held (for
// automatic work).
func (f *fanOut) targets(ctx context.Context) (targets []store.Worker, skipped []FanOutMachineOutcome, err error) {
	s, req := f.s, f.req
	workers, err := s.store.ListWorkers(ctx)
	if err != nil {
		return nil, nil, err
	}
	automatic := cause.IsAutomatic(cause.From(ctx))
	if automatic && f.kind == FanOutAgentSweep && s.hub.fleetPaused(ctx) {
		return nil, nil, errFleetPaused
	}
	// An Orchestrator chat reaches only its machines (SYR-FJA2T).
	sc := s.hub.chatScope(ctx)
	if err := scopeAllowsSelector(sc, workers, req.WorkerSelector); err != nil {
		return nil, nil, err
	}
	for _, w := range workers {
		if !s.hub.IsWorkerConnected(w.ID) {
			continue
		}
		if !sc.in(w.ID) {
			skipped = append(skipped, FanOutMachineOutcome{WorkerID: w.ID, WorkerName: w.Name, Status: FanOutSkipped, Error: "outside this chat's machines (" + sc.label + ")"})
			continue
		}
		// Drained machines accept nothing new; held machines get nothing automatic.
		if w.Drained && f.kind == FanOutAgentSweep {
			skipped = append(skipped, FanOutMachineOutcome{WorkerID: w.ID, WorkerName: w.Name, Status: FanOutSkipped, Error: "machine is drained"})
			continue
		}
		if automatic {
			if hold, held := s.hub.holdBlocking(ctx, holdCheck{workerID: w.ID, text: req.Prompt + " " + req.Query}); held {
				skipped = append(skipped, FanOutMachineOutcome{WorkerID: w.ID, WorkerName: w.Name, Status: FanOutHeld, Error: holdError(hold, w.Name).Error()})
				continue
			}
		}
		agentReq := ""
		if f.kind == FanOutAgentSweep {
			agentReq = req.Agent
		}
		// Whether each machine may take its task now is the placement gate's answer
		// when the task is dispatched to it (DispatchTask): a full one queues it.
		if routing.MatchesSelector(w, req.WorkerSelector, agentReq, f.permMode) {
			targets = append(targets, w)
		}
	}
	return targets, skipped, nil
}

// tally updates the result's totals under the fan-out's lock.
func (f *fanOut) tally(update func(out *FanOutResult)) {
	f.mu.Lock()
	update(&f.out)
	f.mu.Unlock()
}

// runMachine runs the fan-out on machine w: the deterministic daemon pre-scan
// (zero LLM tokens) when cleanup or precheck asks for it, then the cleanup or the
// agent sweep.
func (f *fanOut) runMachine(ctx context.Context, w store.Worker) FanOutMachineOutcome {
	outcome := FanOutMachineOutcome{
		WorkerID:   w.ID,
		WorkerName: w.Name,
	}
	if f.kind == FanOutCheckoutCleanup || f.req.Precheck {
		matches, err := f.scan(ctx, w)
		if err != nil {
			outcome.Status = FanOutError
			outcome.Error = err.Error()
			return outcome
		}
		outcome.Matches = matches
		if len(matches) == 0 {
			outcome.Status = FanOutNoOp
			f.tally(func(out *FanOutResult) { out.NoOpMachines++ })
			return outcome
		}
		if f.kind == FanOutCheckoutCleanup {
			return f.cleanup(ctx, w, outcome)
		}
	}
	// Only reaches here for an agent sweep with no precheck or with matches.
	if f.kind == FanOutAgentSweep {
		return f.sweep(ctx, w, outcome)
	}
	outcome.Status = FanOutNoOp
	f.tally(func(out *FanOutResult) { out.NoOpMachines++ })
	return outcome
}

// scan asks machine w's daemon for the checkouts matching the request.
func (f *fanOut) scan(ctx context.Context, w store.Worker) ([]protocol.CheckoutScanMatch, error) {
	rpcCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	env, err := f.s.hub.RequestWorker(rpcCtx, w.ID, protocol.MsgCheckoutScan, protocol.CheckoutScanRequest{
		RootPath: f.req.RootPath,
		Query:    f.req.Query,
	})
	cancel()
	if err != nil {
		return nil, err
	}
	scanRes, err := protocol.DecodePayload[protocol.CheckoutScanResult](env)
	if err != nil {
		return nil, err
	}
	if scanRes.Error != "" {
		return nil, errors.New(scanRes.Error)
	}
	return scanRes.Matches, nil
}

// cleanup removes the removable matches on machine w when the request applies, and
// otherwise reports them matched.
func (f *fanOut) cleanup(ctx context.Context, w store.Worker, outcome FanOutMachineOutcome) FanOutMachineOutcome {
	cleaned := 0
	if f.req.Apply {
		for _, m := range outcome.Matches {
			if !m.Removable {
				continue
			}
			cCtx, cCancel := context.WithTimeout(ctx, 12*time.Second)
			cEnv, cErr := f.s.hub.RequestWorker(cCtx, w.ID, protocol.MsgGitCheckoutCleanup, protocol.GitCheckoutCleanupRequest{
				Workdir: m.Path,
			})
			cCancel()
			if cErr == nil {
				if cRes, err := protocol.DecodePayload[protocol.GitCheckoutCleanupResult](cEnv); err == nil && cRes.OK {
					cleaned++
				}
			}
		}
		outcome.CleanedCount = cleaned
		outcome.Status = FanOutCleaned
	} else {
		outcome.Status = FanOutMatched
	}
	f.tally(func(out *FanOutResult) {
		out.ActedMachines++
		out.TotalMatches += len(outcome.Matches)
		out.TotalCleaned += cleaned
	})
	return outcome
}

// sweep dispatches the request's agent and prompt to machine w as a one-shot task,
// in the root path or the first match.
func (f *fanOut) sweep(ctx context.Context, w store.Worker, outcome FanOutMachineOutcome) FanOutMachineOutcome {
	req := f.req
	if strings.TrimSpace(req.Agent) == "" || strings.TrimSpace(req.Prompt) == "" {
		outcome.Status = FanOutError
		outcome.Error = "agent and prompt are required for agent_sweep"
		return outcome
	}
	repoPath := req.RootPath
	if repoPath == "" && len(outcome.Matches) > 0 {
		repoPath = outcome.Matches[0].Path
	}
	if repoPath == "" {
		repoPath = "~"
	}
	disp, dErr := f.s.DispatchTask(ctx, fleetapi.DispatchRequest{
		WorkerSelector: fleetapi.WorkerSelector{WorkerID: w.ID},
		Agent:          req.Agent,
		RepoPath:       repoPath,
		Prompt:         req.Prompt,
		Mode:           protocol.TaskModeOneshot,
		Origin:         protocol.TaskOriginOrchestrator,
		PermissionMode: string(f.permMode),
	})
	if dErr != nil {
		outcome.Status = FanOutError
		outcome.Error = fmt.Sprintf("dispatch failed: %v", dErr)
		return outcome
	}
	outcome.Status = FanOutDispatched
	outcome.DispatchedIDs = []string{disp.TaskID}
	f.tally(func(out *FanOutResult) {
		out.ActedMachines++
		out.TotalMatches += len(outcome.Matches)
		out.DispatchedTaskIDs = append(out.DispatchedTaskIDs, disp.TaskID)
	})
	return outcome
}
