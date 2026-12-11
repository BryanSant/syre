package controller

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/BryanSant/syre/internal/cause"
	"github.com/BryanSant/syre/internal/fleetapi"
	"github.com/BryanSant/syre/internal/ids"
	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/store"
	"github.com/BryanSant/syre/internal/textutil"
)

const (
	fleetExecMinTimeoutSeconds = 1
	fleetExecMaxTimeoutSeconds = 3600
	fleetExecMinCheckSeconds   = 30
	fleetExecMaxCheckSeconds   = 86400
	fleetExecRPCMargin         = 15 * time.Second
)

// execRegistry tracks active supervised fleet_exec commands so status/keepalive/cancel
// and async exec.event check-ins route to the right worker and spawning chat.
type execRegistry struct {
	mu   sync.RWMutex
	runs map[string]execTrack
}

type execTrack struct {
	ExecID       string
	WorkerID     string
	WorkerName   string
	WorkerSID    string
	ParentChatID string
	Command      string
}

func (r *execRegistry) Put(t execTrack) {
	r.mu.Lock()
	if r.runs == nil {
		r.runs = make(map[string]execTrack)
	}
	r.runs[t.ExecID] = t
	r.mu.Unlock()
}

func (r *execRegistry) Get(execID string) (execTrack, bool) {
	r.mu.RLock()
	t, ok := r.runs[execID]
	r.mu.RUnlock()
	return t, ok
}

func (r *execRegistry) Delete(execID string) {
	r.mu.Lock()
	delete(r.runs, execID)
	r.mu.Unlock()
}

// FleetExec implements fleetapi.ExecBackend: Tier 1 deterministic remote execution on
// matched fleet machines via syred with mandatory timeout or liveness supervision.
func (s *FleetService) FleetExec(ctx context.Context, in fleetapi.FleetExecInput) (fleetapi.FleetExecResult, error) {
	if s == nil || s.hub == nil {
		return fleetapi.FleetExecResult{}, errors.New("hub is not available")
	}
	action := in.Action
	if action == "" {
		action = fleetapi.ExecActionRun
	}
	switch action {
	case fleetapi.ExecActionRun:
		return s.fleetExecRun(ctx, in)
	case fleetapi.ExecActionStatus:
		return s.fleetExecControl(ctx, action, in.ExecIDs, in.ExtendSeconds)
	case fleetapi.ExecActionKeepalive:
		return s.fleetExecControl(ctx, action, in.ExecIDs, in.ExtendSeconds)
	case fleetapi.ExecActionCancel:
		return s.fleetExecControl(ctx, action, in.ExecIDs, in.ExtendSeconds)
	default:
		return fleetapi.FleetExecResult{}, fmt.Errorf("unknown fleet_exec action %q", action)
	}
}

func (s *FleetService) fleetExecRun(ctx context.Context, in fleetapi.FleetExecInput) (fleetapi.FleetExecResult, error) {
	cmd := strings.TrimSpace(in.Command)
	if cmd == "" {
		return fleetapi.FleetExecResult{}, errors.New("command is required for fleet_exec action=run")
	}
	if err := validateFleetExecGuard(in); err != nil {
		return fleetapi.FleetExecResult{}, err
	}

	fs, err := s.FleetStatus(ctx)
	if err != nil {
		return fleetapi.FleetExecResult{}, err
	}
	targets, err := selectExecTargets(fs.Workers, in)
	if err != nil {
		return fleetapi.FleetExecResult{}, err
	}

	parentChatID := ""
	if origin, ok := cause.ChatOriginFrom(ctx); ok {
		parentChatID = origin.ID
	}

	rpcTimeout := 30 * time.Second
	if in.CheckIntervalSeconds == 0 {
		rpcTimeout = time.Duration(in.TimeoutSeconds)*time.Second + fleetExecRPCMargin
	}

	results := make([]fleetapi.FleetExecMachineResult, len(targets))
	var wg sync.WaitGroup
	for i, w := range targets {
		wg.Add(1)
		go func(idx int, worker fleetapi.WorkerStatusView) {
			defer wg.Done()
			execID := "ex-" + ids.UUID()[:8]
			payload := protocol.ExecRunPayload{
				ExecID:               execID,
				Command:              cmd,
				Dir:                  strings.TrimSpace(in.Dir),
				Shell:                strings.TrimSpace(in.Shell),
				Env:                  in.Env,
				TimeoutSeconds:       in.TimeoutSeconds,
				CheckIntervalSeconds: in.CheckIntervalSeconds,
				MaxSilentIntervals:   in.MaxSilentIntervals,
				CheckMode:            in.CheckMode,
				CheckinGraceSeconds:  in.CheckinGraceSeconds,
			}

			if in.CheckIntervalSeconds > 0 {
				s.hub.execRuns.Put(execTrack{
					ExecID:       execID,
					WorkerID:     worker.ID,
					WorkerName:   worker.Name,
					WorkerSID:    worker.SID,
					ParentChatID: parentChatID,
					Command:      cmd,
				})
			}

			rctx, cancel := context.WithTimeout(ctx, rpcTimeout)
			defer cancel()
			env, reqErr := s.hub.RequestWorker(rctx, worker.ID, protocol.MsgExecRun, payload)
			if reqErr != nil {
				if in.CheckIntervalSeconds > 0 {
					s.hub.execRuns.Delete(execID)
				}
				results[idx] = fleetapi.FleetExecMachineResult{
					Machine:    worker.Name,
					MachineSID: worker.SID,
					ExecID:     execID,
					Status:     protocol.ExecStatusFailed,
					Error:      reqErr.Error(),
				}
				return
			}
			res, decErr := protocol.DecodePayload[protocol.ExecRunResult](env)
			if decErr != nil {
				if in.CheckIntervalSeconds > 0 {
					s.hub.execRuns.Delete(execID)
				}
				results[idx] = fleetapi.FleetExecMachineResult{
					Machine:    worker.Name,
					MachineSID: worker.SID,
					ExecID:     execID,
					Status:     protocol.ExecStatusFailed,
					Error:      decErr.Error(),
				}
				return
			}
			if res.Status != protocol.ExecStatusRunning && in.CheckIntervalSeconds > 0 {
				s.hub.execRuns.Delete(execID)
			}
			results[idx] = fleetapi.FleetExecMachineResult{
				Machine:              worker.Name,
				MachineSID:           worker.SID,
				ExecID:               res.ExecID,
				Status:               res.Status,
				ExitCode:             res.ExitCode,
				DurationMS:           res.DurationMS,
				LastOutputAgeSeconds: res.LastOutputAgeSeconds,
				StdoutTail:           res.StdoutTail,
				StderrTail:           res.StderrTail,
				Truncated:            res.Truncated,
				Error:                res.Error,
			}
		}(i, w)
	}
	wg.Wait()

	// Record a concise audit/fleet event for observability.
	names := make([]string, 0, len(targets))
	for _, w := range targets {
		names = append(names, w.Name)
	}
	s.hub.recordFleetEvent(ctx, store.FleetEvent{
		Kind:    store.EventKindAction,
		Action:  "fleet_exec",
		ChatID:  parentChatID,
		Summary: fmt.Sprintf("fleet_exec on [%s]: %s", strings.Join(names, ", "), textutil.EllipsizeRunes(cmd, 80)),
	})

	return fleetapi.FleetExecResult{
		Action:  fleetapi.ExecActionRun,
		Results: results,
	}, nil
}

func (s *FleetService) fleetExecControl(ctx context.Context, action fleetapi.ExecAction, execIDs []string, extendSeconds int) (fleetapi.FleetExecResult, error) {
	if len(execIDs) == 0 {
		return fleetapi.FleetExecResult{}, fmt.Errorf("exec_ids is required for fleet_exec action=%s", action)
	}

	results := make([]fleetapi.FleetExecMachineResult, len(execIDs))
	var wg sync.WaitGroup
	for i, rawID := range execIDs {
		execID := strings.TrimSpace(rawID)
		wg.Add(1)
		go func(idx int, id string) {
			defer wg.Done()
			track, ok := s.hub.execRuns.Get(id)
			if !ok {
				results[idx] = fleetapi.FleetExecMachineResult{
					ExecID: id,
					Status: protocol.ExecStatusRejected,
					Error:  "exec_id not found among active supervised executions",
				}
				return
			}
			rctx, cancel := context.WithTimeout(ctx, 15*time.Second)
			defer cancel()

			payload := protocol.ExecControlPayload{ExecID: id, ExtendSeconds: extendSeconds}
			switch action {
			case fleetapi.ExecActionStatus:
				env, err := s.hub.RequestWorker(rctx, track.WorkerID, protocol.MsgExecStatus, payload)
				if err != nil {
					results[idx] = fleetapi.FleetExecMachineResult{Machine: track.WorkerName, MachineSID: track.WorkerSID, ExecID: id, Status: protocol.ExecStatusFailed, Error: err.Error()}
					return
				}
				res, err := protocol.DecodePayload[protocol.ExecRunResult](env)
				if err != nil {
					results[idx] = fleetapi.FleetExecMachineResult{Machine: track.WorkerName, MachineSID: track.WorkerSID, ExecID: id, Status: protocol.ExecStatusFailed, Error: err.Error()}
					return
				}
				results[idx] = fleetapi.FleetExecMachineResult{
					Machine:              track.WorkerName,
					MachineSID:           track.WorkerSID,
					ExecID:               res.ExecID,
					Status:               res.Status,
					ExitCode:             res.ExitCode,
					DurationMS:           res.DurationMS,
					LastOutputAgeSeconds: res.LastOutputAgeSeconds,
					StdoutTail:           res.StdoutTail,
					StderrTail:           res.StderrTail,
					Truncated:            res.Truncated,
					Error:                res.Error,
				}
			case fleetapi.ExecActionKeepalive, fleetapi.ExecActionCancel:
				msgType := protocol.MsgExecKeepalive
				if action == fleetapi.ExecActionCancel {
					msgType = protocol.MsgExecCancel
				}
				env, err := s.hub.RequestWorker(rctx, track.WorkerID, msgType, payload)
				if err != nil {
					results[idx] = fleetapi.FleetExecMachineResult{Machine: track.WorkerName, MachineSID: track.WorkerSID, ExecID: id, Status: protocol.ExecStatusFailed, Error: err.Error()}
					return
				}
				res, err := protocol.DecodePayload[protocol.ExecControlResult](env)
				if err != nil {
					results[idx] = fleetapi.FleetExecMachineResult{Machine: track.WorkerName, MachineSID: track.WorkerSID, ExecID: id, Status: protocol.ExecStatusFailed, Error: err.Error()}
					return
				}
				if action == fleetapi.ExecActionCancel && res.OK {
					s.hub.execRuns.Delete(id)
				}
				results[idx] = fleetapi.FleetExecMachineResult{
					Machine:    track.WorkerName,
					MachineSID: track.WorkerSID,
					ExecID:     res.ExecID,
					Status:     res.Status,
					Error:      res.Error,
				}
			case fleetapi.ExecActionRun:
				// unreachable
			}
		}(i, execID)
	}
	wg.Wait()

	return fleetapi.FleetExecResult{Action: action, Results: results}, nil
}

// validateFleetExecGuard enforces the strict timeout / supervision contract.
func validateFleetExecGuard(in fleetapi.FleetExecInput) error {
	if in.TimeoutSeconds <= 0 && in.CheckIntervalSeconds <= 0 {
		return errors.New("fleet_exec requires either timeout_seconds (1..3600) or check_interval_seconds (30..86400) to prevent dangling commands")
	}
	if in.TimeoutSeconds < 0 || (in.TimeoutSeconds > 0 && in.CheckIntervalSeconds == 0 && (in.TimeoutSeconds < fleetExecMinTimeoutSeconds || in.TimeoutSeconds > fleetExecMaxTimeoutSeconds)) {
		return fmt.Errorf("timeout_seconds must be between %d and %d (for longer commands, use check_interval_seconds)", fleetExecMinTimeoutSeconds, fleetExecMaxTimeoutSeconds)
	}
	if in.CheckIntervalSeconds != 0 && (in.CheckIntervalSeconds < fleetExecMinCheckSeconds || in.CheckIntervalSeconds > fleetExecMaxCheckSeconds) {
		return fmt.Errorf("check_interval_seconds must be between %d and %d", fleetExecMinCheckSeconds, fleetExecMaxCheckSeconds)
	}
	if in.CheckMode != "" {
		switch in.CheckMode {
		case protocol.ExecCheckLocal, protocol.ExecCheckOrchestrator:
		default:
			return fmt.Errorf("invalid check_mode %q: must be local or orchestrator", in.CheckMode)
		}
	}
	return nil
}

func selectExecTargets(workers []fleetapi.WorkerStatusView, in fleetapi.FleetExecInput) ([]fleetapi.WorkerStatusView, error) {
	hasSelector := in.All || len(in.Machines) > 0 ||
		strings.TrimSpace(in.OS) != "" ||
		strings.TrimSpace(in.Arch) != "" ||
		strings.TrimSpace(in.Virtualization) != "" ||
		len(in.Tools) > 0 ||
		in.GPU
	if !hasSelector {
		return nil, errors.New("fleet_exec requires at least one target selector (machines, all=true, os, arch, virtualization, tools, or gpu)")
	}

	var matched []fleetapi.WorkerStatusView
	for _, w := range workers {
		if w.Status != store.WorkerOnline {
			continue
		}
		if !matchesExecSelector(w, in) {
			continue
		}
		matched = append(matched, w)
	}
	if len(matched) == 0 {
		return nil, errors.New("no connected machines match the fleet_exec selector")
	}
	sort.Slice(matched, func(i, j int) bool { return matched[i].Name < matched[j].Name })
	return matched, nil
}

func matchesExecSelector(w fleetapi.WorkerStatusView, in fleetapi.FleetExecInput) bool {
	if len(in.Machines) > 0 {
		found := false
		for _, m := range in.Machines {
			m = strings.TrimSpace(m)
			if m != "" && (w.ID == m || w.SID == m || strings.EqualFold(w.Name, m)) {
				found = true
				break
			}
		}
		if !found {
			return false
		}
	}
	if osWant := strings.ToLower(strings.TrimSpace(in.OS)); osWant != "" {
		if !strings.EqualFold(w.OS, osWant) {
			return false
		}
	}
	if archWant := strings.ToLower(strings.TrimSpace(in.Arch)); archWant != "" {
		if !strings.EqualFold(w.Arch, archWant) {
			return false
		}
	}
	if virtWant := strings.ToLower(strings.TrimSpace(in.Virtualization)); virtWant != "" {
		if !matchesVirtualization(w.Facts, virtWant) {
			return false
		}
	}
	if in.GPU && (w.Facts == nil || len(w.Facts.GPUs) == 0) {
		return false
	}
	for _, tool := range in.Tools {
		tool = strings.TrimSpace(tool)
		if tool == "" {
			continue
		}
		if w.Facts == nil {
			return false
		}
		if _, ok := w.Facts.Tools[tool]; !ok {
			return false
		}
	}
	return true
}

func matchesVirtualization(f *protocol.MachineFacts, want string) bool {
	if f == nil {
		return false
	}
	if strings.EqualFold(string(f.Virtualization), want) {
		return true
	}
	switch want {
	case "wsl":
		return f.IsWSL
	case "container", "docker":
		return f.IsContainer || f.IsMacContainer
	case "vm":
		return f.IsVM
	default:
		return false
	}
}

// handleExecEvent processes asynchronous check-in and terminal notifications from syred
// for long-running supervised fleet_exec commands, routing a pulse to the spawning chat.
func (h *Hub) handleExecEvent(workerID string, ev protocol.ExecEventPayload) {
	track, ok := h.execRuns.Get(ev.ExecID)
	machineName := workerID
	parentChatID := ""
	if ok {
		machineName = track.WorkerName
		parentChatID = track.ParentChatID
	}

	var kind, summary string
	switch ev.Kind {
	case protocol.ExecEventCheckin:
		kind = protocol.PulseTriggerExecCheckin
		summary = fmt.Sprintf("%s on %s running %ds (silent %ds, %d interval(s)): send fleet_exec action=keepalive or cancel",
			ev.ExecID, machineName, ev.ElapsedSeconds, ev.LastOutputAgeSeconds, ev.SilentIntervals)
	case protocol.ExecEventFinished:
		h.execRuns.Delete(ev.ExecID)
		kind = protocol.PulseTriggerExecFinished
		summary = fmt.Sprintf("%s on %s → %s (%ds)", ev.ExecID, machineName, ev.Status, ev.ElapsedSeconds)
		if ev.ExitCode != nil {
			summary += fmt.Sprintf(" exit=%d", *ev.ExitCode)
		}
		if ev.Error != "" {
			summary += ": " + textutil.EllipsizeRunes(ev.Error, 80)
		}
	default:
		return
	}

	h.recordPulseTrigger(h.ctx, pulseTriggerMeta{
		Kind:    kind,
		Summary: summary,
	}, workerID, "", parentChatID)
}
