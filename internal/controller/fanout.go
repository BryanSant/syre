package controller

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/BryanSant/syre/internal/cause"
	"github.com/BryanSant/syre/internal/fleetapi"
	"github.com/BryanSant/syre/internal/ids"
	"github.com/BryanSant/syre/internal/protocol"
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

	workers, err := s.store.ListWorkers(ctx)
	if err != nil {
		return FanOutResult{}, err
	}
	automatic := cause.IsAutomatic(cause.From(ctx))
	if automatic && kind == FanOutAgentSweep && s.hub.fleetPaused(ctx) {
		return FanOutResult{}, errFleetPaused
	}
	// An Orchestrator chat reaches only its machines (SYR-FJA2T).
	sc := s.hub.chatScope(ctx)
	if err := scopeAllowsSelector(sc, workers, req.WorkerSelector); err != nil {
		return FanOutResult{}, err
	}
	var targets []store.Worker
	var skipped []FanOutMachineOutcome
	for _, w := range workers {
		if !s.hub.IsWorkerConnected(w.ID) {
			continue
		}
		if !sc.in(w.ID) {
			skipped = append(skipped, FanOutMachineOutcome{WorkerID: w.ID, WorkerName: w.Name, Status: FanOutSkipped, Error: "outside this chat's machines (" + sc.label + ")"})
			continue
		}
		// Drained machines accept nothing new; held machines get nothing automatic.
		if w.Drained && kind == FanOutAgentSweep {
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
		if kind == FanOutAgentSweep {
			agentReq = req.Agent
		}
		// Whether each machine may take its task now is the placement gate's answer
		// when the task is dispatched to it (DispatchTask): a full one queues it.
		if workerMatchesSelector(w, req.WorkerSelector, agentReq, permMode) {
			targets = append(targets, w)
		}
	}

	out := FanOutResult{
		Kind:              kind,
		TotalMachines:     len(targets),
		DispatchedTaskIDs: []string{},
		Machines:          make([]FanOutMachineOutcome, len(targets)),
	}
	if len(targets) == 0 {
		out.Machines = append(out.Machines, skipped...)
		return out, nil
	}

	var wg sync.WaitGroup
	var mu sync.Mutex
	for i, wk := range targets {
		wg.Add(1)
		go func(idx int, w store.Worker) {
			defer wg.Done()
			outcome := FanOutMachineOutcome{
				WorkerID:   w.ID,
				WorkerName: w.Name,
			}

			// Step 1: Deterministic daemon pre-scan (zero LLM tokens) when cleanup or precheck requested.
			if kind == FanOutCheckoutCleanup || req.Precheck {
				rpcCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
				env, rErr := s.hub.RequestWorker(rpcCtx, w.ID, protocol.MsgCheckoutScan, protocol.CheckoutScanRequest{
					RootPath: req.RootPath,
					Query:    req.Query,
				})
				cancel()
				if rErr != nil {
					outcome.Status = FanOutError
					outcome.Error = rErr.Error()
					out.Machines[idx] = outcome
					return
				}
				scanRes, dErr := protocol.DecodePayload[protocol.CheckoutScanResult](env)
				if dErr != nil {
					outcome.Status = FanOutError
					outcome.Error = dErr.Error()
					out.Machines[idx] = outcome
					return
				}
				if scanRes.Error != "" {
					outcome.Status = FanOutError
					outcome.Error = scanRes.Error
					out.Machines[idx] = outcome
					return
				}
				outcome.Matches = scanRes.Matches
				if len(scanRes.Matches) == 0 {
					outcome.Status = FanOutNoOp
					mu.Lock()
					out.NoOpMachines++
					mu.Unlock()
					out.Machines[idx] = outcome
					return
				}

				if kind == FanOutCheckoutCleanup {
					cleaned := 0
					if req.Apply {
						for _, m := range scanRes.Matches {
							if !m.Removable {
								continue
							}
							cCtx, cCancel := context.WithTimeout(ctx, 12*time.Second)
							cEnv, cErr := s.hub.RequestWorker(cCtx, w.ID, protocol.MsgGitCheckoutCleanup, protocol.GitCheckoutCleanupRequest{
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
					mu.Lock()
					out.ActedMachines++
					out.TotalMatches += len(scanRes.Matches)
					out.TotalCleaned += cleaned
					mu.Unlock()
					out.Machines[idx] = outcome
					return
				}
			}

			// Step 2: Agent sweep (only reaches here if kind == FanOutAgentSweep and either !Precheck or matches > 0).
			if kind == FanOutAgentSweep {
				if strings.TrimSpace(req.Agent) == "" || strings.TrimSpace(req.Prompt) == "" {
					outcome.Status = FanOutError
					outcome.Error = "agent and prompt are required for agent_sweep"
					out.Machines[idx] = outcome
					return
				}
				repoPath := req.RootPath
				if repoPath == "" && len(outcome.Matches) > 0 {
					repoPath = outcome.Matches[0].Path
				}
				if repoPath == "" {
					repoPath = "~"
				}
				disp, dErr := s.DispatchTask(ctx, fleetapi.DispatchRequest{
					WorkerSelector: fleetapi.WorkerSelector{WorkerID: w.ID},
					Agent:          req.Agent,
					RepoPath:       repoPath,
					Prompt:         req.Prompt,
					Mode:           protocol.TaskModeOneshot,
					Origin:         protocol.TaskOriginOrchestrator,
					PermissionMode: string(permMode),
				})
				if dErr != nil {
					outcome.Status = FanOutError
					outcome.Error = fmt.Sprintf("dispatch failed: %v", dErr)
					out.Machines[idx] = outcome
					return
				}
				outcome.Status = FanOutDispatched
				outcome.DispatchedIDs = []string{disp.TaskID}
				mu.Lock()
				out.ActedMachines++
				out.TotalMatches += len(outcome.Matches)
				out.DispatchedTaskIDs = append(out.DispatchedTaskIDs, disp.TaskID)
				mu.Unlock()
				out.Machines[idx] = outcome
				return
			}

			outcome.Status = FanOutNoOp
			mu.Lock()
			out.NoOpMachines++
			mu.Unlock()
			out.Machines[idx] = outcome
		}(i, wk)
	}
	wg.Wait()
	out.Machines = append(out.Machines, skipped...)
	return out, nil
}
