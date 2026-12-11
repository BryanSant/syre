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
	"github.com/BryanSant/syre/internal/routing"
	"github.com/BryanSant/syre/internal/store"
	"github.com/BryanSant/syre/internal/textutil"
)

// Fleet commands (docs/design/fleet-exec.md): the Orchestrator's fleet_exec tool runs a
// shell command on the machines that match, through syred, with no agent on the machine.
// The hub keeps no record of a command: its id names its machine, and syred returns the
// asking chat with the command's end, so a hub restart loses nothing.
const (
	// fleetExecInlineWait is how long a fleet_exec call waits for a command. One that
	// ends in that time returns its result in the call; a longer one returns as running
	// and its end comes as a pulse. Short of the tool-call timeout agents are given.
	fleetExecInlineWait = 45 * time.Second
	// fleetExecEndMargin is added to a short command's limit for the wait, so a command
	// killed at its limit returns as timed_out in the call, not as running.
	fleetExecEndMargin = 5 * time.Second
	// fleetExecRPCMargin is the hub's allowance over syred's own wait for the reply.
	fleetExecRPCMargin = 15 * time.Second
	// fleetExecControlTimeout bounds a status or cancel request.
	fleetExecControlTimeout = 20 * time.Second
	// fleetExecMaxIDs bounds the commands one status or cancel call names.
	fleetExecMaxIDs = 64

	execIDPrefix = "x-"
)

// newExecID names a command on the machine with short id sid: "x-<sid>-<8 hex>".
func newExecID(sid string) string { return execIDPrefix + sid + "-" + ids.Token() }

// execIDMachine is the short id of the machine an exec id names ("" when it is not one).
func execIDMachine(id string) string {
	rest, ok := strings.CutPrefix(id, execIDPrefix)
	if !ok {
		return ""
	}
	sid, tail, ok := strings.Cut(rest, "-")
	if !ok || sid == "" || tail == "" {
		return ""
	}
	return sid
}

// FleetExec implements fleetapi.ExecBackend.
func (s *FleetService) FleetExec(ctx context.Context, in fleetapi.FleetExecInput) (fleetapi.FleetExecResult, error) {
	if s == nil || s.hub == nil {
		return fleetapi.FleetExecResult{}, errors.New("hub is not available")
	}
	switch in.Action {
	case "", fleetapi.ExecActionRun:
		return s.fleetExecRun(ctx, in)
	case fleetapi.ExecActionStatus, fleetapi.ExecActionCancel:
		return s.fleetExecControl(ctx, in)
	default:
		return fleetapi.FleetExecResult{}, fmt.Errorf("unknown fleet_exec action %q (run, status, cancel)", in.Action)
	}
}

func (s *FleetService) fleetExecRun(ctx context.Context, in fleetapi.FleetExecInput) (fleetapi.FleetExecResult, error) {
	out := fleetapi.FleetExecResult{Action: fleetapi.ExecActionRun}
	cmd := strings.TrimSpace(in.Command)
	if err := validateFleetExecRun(cmd, in); err != nil {
		return out, err
	}
	// A paused fleet starts nothing automatic; the user's own request still runs.
	automatic := cause.IsAutomatic(cause.From(ctx))
	if automatic && s.hub.fleetPaused(ctx) {
		return out, errFleetPaused
	}
	workers, err := s.store.ListWorkers(ctx)
	if err != nil {
		return out, err
	}
	targets, skipped, err := s.fleetExecTargets(ctx, workers, in, cmd, automatic)
	if err != nil {
		return out, err
	}
	if len(targets) == 0 && len(skipped) == 0 {
		return out, errors.New("no connected machine matches: check fleet_status detail=machines")
	}

	origin, _ := cause.ChatOriginFrom(ctx)
	wait := fleetExecInlineWait
	if in.TimeoutSeconds > 0 {
		wait = min(time.Duration(in.TimeoutSeconds)*time.Second+fleetExecEndMargin, wait)
	}
	results := make([]fleetapi.FleetExecMachineResult, len(targets))
	var wg sync.WaitGroup
	for i, w := range targets {
		wg.Add(1)
		go func() {
			defer wg.Done()
			p := protocol.ExecRunPayload{
				ExecID: newExecID(w.SID), Command: cmd, Dir: strings.TrimSpace(in.Dir), Shell: strings.TrimSpace(in.Shell), Env: in.Env,
				TimeoutSeconds: in.TimeoutSeconds, IdleTimeoutSeconds: in.IdleTimeoutSeconds, CheckIntervalSeconds: in.CheckIntervalSeconds,
				WaitSeconds: int(wait / time.Second), OutputBytes: in.MaxOutputBytes, OriginChatID: origin.ID,
			}
			rctx, cancel := context.WithTimeout(ctx, wait+fleetExecRPCMargin)
			defer cancel()
			results[i] = s.execRequest(rctx, w.ID, w.Name, protocol.MsgExecRun, p.ExecID, p)
		}()
	}
	wg.Wait()

	names := make([]string, 0, len(targets))
	running := 0
	for i, w := range targets {
		names = append(names, w.Name)
		if results[i].Status == protocol.ExecStatusRunning {
			running++
		}
	}
	out.Results = append(results, skipped...)
	if running > 0 {
		out.Note = fmt.Sprintf("%d still running: Syre pulses you when each ends (exec finished). Do not poll; action=status reads output so far, action=cancel kills.", running)
		if in.CheckIntervalSeconds > 0 {
			out.Note += fmt.Sprintf(" Every %s Syre also pulses you a check-in (exec check-in): judge from it whether the command is healthy, and cancel it if it is hung. Nothing kills it for you%s.",
				time.Duration(in.CheckIntervalSeconds)*time.Second, map[bool]string{true: " before its limit", false: ""}[in.TimeoutSeconds > 0])
		}
	}
	if len(targets) > 0 {
		s.hub.recordFleetEvent(ctx, store.FleetEvent{
			Kind: store.EventKindAction, Action: "fleet_exec", ChatID: origin.ID,
			Summary: fmt.Sprintf("Ran a command on %s: %s", strings.Join(names, ", "), textutil.EllipsizeRunes(textutil.FirstLine(cmd), 120)),
		})
	}
	return out, nil
}

// validateFleetExecRun checks a run's command, machines and limits.
func validateFleetExecRun(cmd string, in fleetapi.FleetExecInput) error {
	switch {
	case cmd == "":
		return errors.New("command is required for fleet_exec action=run")
	case protocol.ExecLimitsError(in.TimeoutSeconds, in.IdleTimeoutSeconds, in.CheckIntervalSeconds) != "":
		return errors.New(protocol.ExecLimitsError(in.TimeoutSeconds, in.IdleTimeoutSeconds, in.CheckIntervalSeconds))
	case in.MaxOutputBytes < 0 || in.MaxOutputBytes > protocol.ExecMaxOutputBytes:
		return fmt.Errorf("max_output_bytes must be 0..%d; redirect longer output to a file on the machine", protocol.ExecMaxOutputBytes)
	}
	sel := fleetExecSelector(in)
	if !in.All && len(cleanRefs(in.Machines)) == 0 && !routing.HasSelectorConstraints(sel) {
		return errors.New("name the machines: machines=[...], all=true, or a filter (group, os, arch, virtualization, tools, gpu)")
	}
	return nil
}

// fleetExecSelector is the machine filter of a run.
func fleetExecSelector(in fleetapi.FleetExecInput) fleetapi.WorkerSelector {
	sel := fleetapi.WorkerSelector{
		HostGroup: strings.TrimSpace(in.Group), OS: strings.TrimSpace(in.OS), Arch: strings.TrimSpace(in.Arch),
		Virtualization: protocol.Virtualization(strings.ToLower(strings.TrimSpace(in.Virtualization))), GPU: in.GPU,
	}
	for _, t := range cleanRefs(in.Tools) {
		if sel.RequiredTools == nil {
			sel.RequiredTools = map[string]string{}
		}
		sel.RequiredTools[t] = ""
	}
	return sel
}

func cleanRefs(refs []string) []string {
	var out []string
	for _, r := range refs {
		if r = strings.TrimSpace(r); r != "" {
			out = append(out, r)
		}
	}
	return out
}

// fleetExecTargets returns the machines a run goes to, by name, and an entry for each
// machine it names but does not reach, saying why: unknown, offline, outside the chat's
// machines, sandboxed, not matching the filter, or on hold. A machine the filters alone
// leave out is not listed.
func (s *FleetService) fleetExecTargets(ctx context.Context, workers []store.Worker, in fleetapi.FleetExecInput, cmd string, automatic bool) ([]store.Worker, []fleetapi.FleetExecMachineResult, error) {
	sel := fleetExecSelector(in)
	sc := s.hub.chatScope(ctx)
	var skipped []fleetapi.FleetExecMachineResult
	skip := func(name, why string) {
		skipped = append(skipped, fleetapi.FleetExecMachineResult{Machine: name, Status: protocol.ExecStatusSkipped, Error: why})
	}
	named := map[string]bool{}
	for _, ref := range cleanRefs(in.Machines) {
		found := false
		for _, w := range workers {
			if w.ID == ref || strings.EqualFold(w.SID, ref) || strings.EqualFold(w.Name, ref) {
				named[w.ID], found = true, true
			}
		}
		if !found {
			skip(ref, "no machine has this name or id")
		}
	}
	var targets []store.Worker
	for _, w := range workers {
		explicit := named[w.ID]
		if len(named) > 0 && !explicit {
			continue
		}
		// Running a command as syred's user is full access: a sandboxed machine refuses it.
		why := routing.SelectorMismatch(w, sel, "", protocol.PermissionFullAccess)
		switch {
		case why == "" && !s.hub.IsWorkerConnected(w.ID):
			why = "offline"
		case why == "" && !sc.in(w.ID):
			why = (&errOutOfScope{machine: w.Name, sc: sc}).Error()
		}
		if why == "" && automatic {
			if hold, held := s.hub.holdBlocking(ctx, holdCheck{workerID: w.ID, text: cmd}); held {
				why = holdError(hold, w.Name).Error()
				explicit = true // a hold is always said: the user put it there
			}
		}
		if why != "" {
			if explicit {
				skip(w.Name, why)
			}
			continue
		}
		targets = append(targets, w)
	}
	sort.Slice(targets, func(i, j int) bool { return targets[i].Name < targets[j].Name })
	sort.SliceStable(skipped, func(i, j int) bool { return skipped[i].Machine < skipped[j].Machine })
	return targets, skipped, nil
}

// fleetExecControl reads (status) or kills (cancel) commands by id.
func (s *FleetService) fleetExecControl(ctx context.Context, in fleetapi.FleetExecInput) (fleetapi.FleetExecResult, error) {
	out := fleetapi.FleetExecResult{Action: in.Action}
	execIDs := cleanRefs(in.ExecIDs)
	switch {
	case len(execIDs) == 0:
		return out, fmt.Errorf("exec_ids is required for fleet_exec action=%s", in.Action)
	case len(execIDs) > fleetExecMaxIDs:
		return out, fmt.Errorf("at most %d exec_ids per call", fleetExecMaxIDs)
	case in.MaxOutputBytes < 0 || in.MaxOutputBytes > protocol.ExecMaxOutputBytes:
		return out, fmt.Errorf("max_output_bytes must be 0..%d", protocol.ExecMaxOutputBytes)
	}
	msgType := protocol.MsgExecStatus
	if in.Action == fleetapi.ExecActionCancel {
		msgType = protocol.MsgExecCancel
	}
	sc := s.hub.chatScope(ctx)
	out.Results = make([]fleetapi.FleetExecMachineResult, len(execIDs))
	var wg sync.WaitGroup
	for i, id := range execIDs {
		wg.Add(1)
		go func() {
			defer wg.Done()
			res := fleetapi.FleetExecMachineResult{ExecID: id, Status: protocol.ExecStatusUnknown}
			w, err := s.store.GetWorker(ctx, ids.Resolve(ctx, s.store, ids.Machine, execIDMachine(id)))
			switch {
			case execIDMachine(id) == "" || err != nil:
				res.Error = "not a fleet_exec id of a machine in this fleet"
			case !sc.in(w.ID):
				res.Machine, res.Error = w.Name, (&errOutOfScope{machine: w.Name, sc: sc}).Error()
			case !s.hub.IsWorkerConnected(w.ID):
				res.Machine, res.Error = w.Name, "the machine is offline: its commands keep running under their limits, and each end reaches you as a pulse when it reconnects"
			default:
				rctx, cancel := context.WithTimeout(ctx, fleetExecControlTimeout)
				defer cancel()
				res = s.execRequest(rctx, w.ID, w.Name, msgType, id, protocol.ExecControlPayload{ExecID: id, OutputBytes: in.MaxOutputBytes})
			}
			out.Results[i] = res
		}()
	}
	wg.Wait()
	return out, nil
}

// execRequest sends one exec request to a machine and returns its answer as a result
// entry; a request that got no answer is an unknown outcome, never a guessed one.
func (s *FleetService) execRequest(ctx context.Context, workerID, machine, msgType, execID string, payload any) fleetapi.FleetExecMachineResult {
	res := fleetapi.FleetExecMachineResult{Machine: machine, ExecID: execID}
	env, err := s.hub.RequestWorker(ctx, workerID, msgType, payload)
	if err == nil {
		var r protocol.ExecRunResult
		if r, err = protocol.DecodePayload[protocol.ExecRunResult](env); err == nil {
			res.Status, res.ExitCode, res.DurationMS, res.IdleSeconds = r.Status, r.ExitCode, r.DurationMS, r.IdleSeconds
			res.Stdout, res.Stderr, res.Truncated, res.Error = r.Stdout, r.Stderr, r.Truncated, r.Error
			return res
		}
	}
	res.Status = protocol.ExecStatusUnknown
	res.Error = "no answer from the machine (" + err.Error() + "): the command may be running; read it with action=status"
	return res
}

// handleExecEvent turns what syred reports of a command that outlived its fleet_exec
// call into a pulse for the chat that ran it (or external MCP subscribers only when
// OriginChatID is empty): its end, or a check-in while it runs.
func (h *Hub) handleExecEvent(workerID string, ev protocol.ExecEventPayload) {
	kind := protocol.PulseTriggerExecFinished
	if !ev.Status.Ended() {
		if ev.Status != protocol.ExecStatusRunning {
			return
		}
		kind = protocol.PulseTriggerExecCheckin
	}
	h.recordPulseTrigger(h.ctx, pulseTriggerMeta{
		Kind: kind, Summary: execEventSummary(h.workerLabel(h.ctx, workerID), ev),
	}, workerID, "", ev.OriginChatID)
}

// execEventSummary is the pulse line of a command. Ended: which, where, how, and the
// last line it wrote when it did not complete. A check-in: how long it has run, how long
// since it last wrote anything (what tells a hung command from a busy one) and its last
// line.
func execEventSummary(machine string, ev protocol.ExecEventPayload) string {
	var b strings.Builder
	ran := (time.Duration(ev.DurationMS) * time.Millisecond).Round(time.Second)
	if ev.Status == protocol.ExecStatusRunning {
		fmt.Fprintf(&b, "%s on %s still running after %s, ", ev.ExecID, machine, ran)
		if ev.OutputTail == "" {
			b.WriteString("no output yet")
		} else {
			fmt.Fprintf(&b, "last output %s ago", time.Duration(ev.IdleSeconds)*time.Second)
		}
	} else {
		fmt.Fprintf(&b, "%s on %s → %s", ev.ExecID, machine, ev.Status)
		if ev.ExitCode != nil && *ev.ExitCode != 0 {
			fmt.Fprintf(&b, " (exit %d)", *ev.ExitCode)
		}
		fmt.Fprintf(&b, " after %s", ran)
	}
	if ev.Command != "" {
		fmt.Fprintf(&b, ": %s", ev.Command)
	}
	if ev.Status != protocol.ExecStatusCompleted {
		detail := ev.Error
		if last := lastLine(ev.OutputTail); last != "" {
			detail = strings.TrimPrefix(strings.TrimSpace(detail+" · "+last), "· ")
		}
		if detail != "" {
			b.WriteString(" — " + textutil.EllipsizeRunes(detail, 160))
		}
	}
	return b.String()
}

// lastLine is the last non-blank line of s.
func lastLine(s string) string {
	lines := strings.Split(strings.TrimRight(s, "\r\n \t"), "\n")
	return strings.TrimSpace(lines[len(lines)-1])
}
