package fleetupdate

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/BryanSant/syre/internal/fleet"
	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/release"
)

// --- machines ------------------------------------------------------------------------

type busyCount struct{ chats, tasks, jobs int }

func (b busyCount) idle() bool { return b.chats == 0 && b.tasks == 0 && b.jobs == 0 }

// busyByWorker counts, per machine, the running turns, terminal tasks and background
// jobs an update would interrupt.
func (u *Service) busyByWorker(ctx context.Context) map[string]busyCount {
	out := map[string]busyCount{}
	for id, n := range u.sessions.PTYTaskCounts() {
		b := out[id]
		b.tasks = n
		out[id] = b
	}
	if ws, err := u.store.ListWorkers(ctx); err == nil {
		for _, w := range ws {
			sessions, err := u.store.ListChatSessionsByWorker(ctx, w.ID)
			if err != nil {
				continue
			}
			for _, cs := range sessions {
				if cs.Status == protocol.ChatStatusWorking || cs.Status == protocol.ChatStatusAwaitingDecision {
					b := out[w.ID]
					b.chats++
					out[w.ID] = b
				}
			}
		}
	}
	for _, a := range u.sessions.ActivityList() {
		if a.ChatID == "" || a.WorkerID == "" {
			continue
		}
		running := 0
		for _, j := range a.Nodes {
			if j.Kind != protocol.NodeServer && !j.Finished() && j.State != protocol.NodeIdle {
				running++
			}
		}
		if running > 0 {
			b := out[a.WorkerID]
			b.jobs += running
			out[a.WorkerID] = b
		}
	}
	return out
}

// waitingLocked reports whether a machine waits for its turn to update.
func (u *Service) waitingLocked() bool {
	for _, m := range u.machines {
		if m.state == MachineUpdateWaiting {
			return true
		}
	}
	return false
}

// deadline is when busy machines are updated anyway: the update window's start plus the
// configured deadline. It reads (and may start) the window in the store, so the caller
// does not hold u.mu.
func (u *Service) deadline(ctx context.Context, st UpdateSettings) time.Time {
	return u.windowStart(ctx).Add(time.Duration(st.DeadlineMinutes) * time.Minute)
}

// windowStart is when the current update window began: persisted, so a hub restart does
// not postpone the deadline.
func (u *Service) windowStart(ctx context.Context) time.Time {
	window, _, _ := u.store.GetSetting(ctx, updateWindowSetting)
	v, at, ok := strings.Cut(window, " ")
	if ok && v == u.version() {
		if t, err := time.Parse(time.RFC3339, at); err == nil {
			return t
		}
	}
	now := u.now().UTC()
	_ = u.store.SetSettings(ctx, map[string]string{updateWindowSetting: u.version() + " " + now.Format(time.RFC3339)})
	return now
}

// machineOutdated reports whether a connected syred of version must update to the hub's.
func (u *Service) machineOutdated(version string) bool {
	hv := u.version()
	return release.Updatable(u.hubVersion()) && release.Updatable(version) && release.Normalize(version) != hv
}

// OnWorkerHello records the version of a (re)connected syred on machine. It runs on the
// hello path, so it only updates memory; the broadcast goes in the background.
func (u *Service) OnWorkerHello(machine, version string) {
	u.mu.Lock()
	m := u.machines[machine]
	changed := false
	if !u.machineOutdated(version) {
		if m != nil {
			delete(u.machines, machine)
			changed = true
			u.logger.Info("machine is on the hub's version", "worker_id", machine, "version", version)
		}
	} else if m == nil || m.version != u.version() {
		u.machines[machine] = &machineUpdate{state: MachineUpdateWaiting, since: u.now(), version: u.version()}
		changed = true
	} else if m.state == MachineUpdateRestarting || m.state == MachineUpdateUpdating {
		// It came back on the old version: the update did not take.
		m.state, m.detail, m.retryAt = MachineUpdateFailed, "syred came back on "+version+"; the update is retried later", u.now().Add(updateRetryAfter)
		changed = true
	}
	u.mu.Unlock()
	if changed {
		u.bg.Go(func(context.Context) { u.Broadcast() })
	}
}

// OnWorkerCurrent runs once machine's replay is done: on the hub's version it gets what
// waited for it (queued prompts, interrupted chats to resume), in the background.
func (u *Service) OnWorkerCurrent(machine string) {
	id := machine
	u.mu.Lock()
	pending := len(u.queued[id]) > 0
	u.mu.Unlock()
	if !pending && !u.hasNotes() {
		return
	}
	u.bg.Go(func(ctx context.Context) {
		w, err := u.store.GetWorker(ctx, id)
		if err != nil || u.machineOutdated(w.Version) {
			return
		}
		u.resumeInterrupted(ctx, id)
		u.flushQueued(ctx, id)
	})
}

// hasNotes reports whether any chat waits to resume after an update (a cheap check:
// the hello path calls it).
func (u *Service) hasNotes() bool {
	u.mu.Lock()
	defer u.mu.Unlock()
	return u.notesPending
}

// Closed reports whether a machine takes no new work because it is (about to be)
// updating: outdated and connected with an archive for it, updating, or restarting.
func (u *Service) Closed(workerID string) bool {
	u.mu.Lock()
	defer u.mu.Unlock()
	m := u.machines[workerID]
	if m == nil {
		return false
	}
	switch m.state {
	case MachineUpdateWaiting, MachineUpdateUpdating, MachineUpdateRestarting:
		return true
	case MachineUpdateCurrent, MachineUpdateFailed, MachineUpdateUnsupported, MachineUpdateOffline:
	}
	return false
}

// AcceptsNewWork reports whether new work may be placed on a machine: connected, and not
// closed for an update.
func (u *Service) AcceptsNewWork(workerID string) bool {
	return u.links.Linked(workerID) && !u.Closed(workerID)
}

// advanceMachines starts the update of every waiting machine that is idle (or past the
// deadline), retries failed ones, and gives up on machines that did not come back.
func (u *Service) advanceMachines(ctx context.Context) {
	u.mu.Lock()
	if len(u.machines) == 0 {
		u.mu.Unlock()
		return
	}
	ids := make([]string, 0, len(u.machines))
	for id := range u.machines {
		ids = append(ids, id)
	}
	u.mu.Unlock()
	st := u.settings(ctx)
	deadline := u.deadline(ctx, st)
	past := !u.now().Before(deadline)
	busy := u.busyByWorker(ctx)
	changed := false
	for _, id := range ids {
		u.mu.Lock()
		m := u.machines[id]
		if m == nil {
			u.mu.Unlock()
			continue
		}
		state, since, retryAt, force := m.state, m.since, m.retryAt, m.forced
		u.mu.Unlock()
		switch state {
		case MachineUpdateFailed:
			if (force || (!retryAt.IsZero() && u.now().After(retryAt))) && u.links.Linked(id) {
				u.setMachine(id, MachineUpdateWaiting, "", 0, 0)
				changed = true
				if force {
					u.startMachine(ctx, id)
				}
			}
		case MachineUpdateRestarting, MachineUpdateUpdating:
			if u.now().Sub(since) > updateRestartWait && !u.links.Linked(id) {
				u.failMachine(id, "syred did not come back after the update", updateRetryAfter)
				changed = true
			}
		case MachineUpdateWaiting:
			if !u.links.Linked(id) {
				continue
			}
			if !force && !past && !busy[id].idle() {
				continue
			}
			u.startMachine(ctx, id)
			changed = true
		case MachineUpdateCurrent, MachineUpdateUnsupported, MachineUpdateOffline:
		}
	}
	if changed {
		u.Broadcast()
	}
}

// setMachine moves machine id to state (since restarts when the state changes).
func (u *Service) setMachine(id string, state MachineUpdateState, detail string, done, total int64) {
	u.mu.Lock()
	m := u.machines[id]
	if m == nil {
		m = &machineUpdate{version: u.version()}
		u.machines[id] = m
	}
	if m.state != state {
		m.since = u.now()
	}
	m.state, m.detail, m.done, m.total = state, detail, done, total
	u.mu.Unlock()
}

// failMachine marks machine id's update failed (retried after retry; never when 0) and
// sends the prompts that waited for it.
func (u *Service) failMachine(id, why string, retry time.Duration) {
	u.mu.Lock()
	m := u.machines[id]
	if m != nil {
		m.state, m.detail, m.since = MachineUpdateFailed, why, u.now()
		m.retryAt = time.Time{}
		if retry > 0 {
			m.retryAt = u.now().Add(retry)
		}
	}
	u.mu.Unlock()
	u.logger.Warn("machine update failed", "worker_id", id, "reason", why)
	// Its prompts were waiting for an update that is not happening now.
	u.flushQueued(u.hubCtx, id)
}

// startMachine sends worker.update to a machine, staging its platform's archive first.
func (u *Service) startMachine(ctx context.Context, id string) {
	u.mu.Lock()
	if m := u.machines[id]; m != nil {
		m.forced = false
	}
	u.mu.Unlock()
	w, err := u.store.GetWorker(ctx, id)
	if err != nil {
		return
	}
	plat := release.Platform{OS: w.OS, Arch: w.Arch}
	if !plat.Supported() {
		u.setMachine(id, MachineUpdateUnsupported, "Syre releases have no build for "+plat.String(), 0, 0)
		u.flushQueued(ctx, id)
		return
	}
	u.mu.Lock()
	s := u.staged
	u.mu.Unlock()
	if s == nil || s.version != u.version() || s.archives[plat.String()] == "" {
		u.setMachine(id, MachineUpdateUpdating, "Downloading Syre "+u.version()+" for "+plat.String(), 0, 0)
		u.Broadcast()
		ns, err := u.stage(ctx, u.version(), false)
		if err == nil && ns.archives[plat.String()] == "" {
			err = fmt.Errorf("the release has no build for %s", plat)
		}
		if err != nil {
			u.failMachine(id, "Could not download the update: "+err.Error(), updateRetryAfter)
			return
		}
		s = ns
	}
	archive := s.archives[plat.String()]
	fi, err := os.Stat(archive)
	if err != nil {
		u.failMachine(id, err.Error(), updateRetryAfter)
		return
	}
	if !u.links.Linked(id) {
		return
	}
	u.setMachine(id, MachineUpdateUpdating, "Starting the update", 0, fi.Size())
	err = u.links.Send(id, protocol.MsgWorkerUpdate, protocol.WorkerUpdate{
		Version: s.version, Archive: filepath.Base(archive), Size: fi.Size(),
		Sums: string(s.sums.Raw), SumsSig: s.sums.Sig,
	})
	if errors.Is(err, fleet.ErrNoLink) {
		return // the link ended since: the machine is not updating
	}
	if err != nil {
		u.failMachine(id, "the machine's send queue is full", time.Minute)
		return
	}
	u.logger.Info("updating machine", "worker_id", id, "name", w.Name, "from", w.Version, "to", s.version)
}

// UpdateNow skips the wait for idle machines (the dialog's Update now) and, when the
// hub itself is behind, checks and applies at once.
func (u *Service) UpdateNow(ctx context.Context) {
	u.mu.Lock()
	for _, m := range u.machines {
		if m.state == MachineUpdateWaiting || m.state == MachineUpdateFailed {
			m.forced = true
		}
	}
	u.mu.Unlock()
	u.CheckNow()
	u.advanceMachines(ctx)
}

// OnChunkRequest serves archive bytes to a syred pulling its update, replying on the
// link the request came on.
func (u *Service) OnChunkRequest(from fleet.Link, env protocol.Envelope) {
	req, err := protocol.DecodePayload[protocol.WorkerUpdateChunkRequest](env)
	if err != nil {
		return
	}
	reply := protocol.WorkerUpdateChunk{Version: req.Version, Archive: req.Archive, Offset: req.Offset}
	u.mu.Lock()
	s := u.staged
	u.mu.Unlock()
	path := ""
	if s != nil && s.version == req.Version {
		for _, p := range s.archives {
			if filepath.Base(p) == req.Archive {
				path = p
				break
			}
		}
	}
	if path == "" {
		reply.Error = "the hub has no staged " + req.Archive
		_ = u.links.SendOn(from, protocol.MsgWorkerUpdateChunk, reply)
		return
	}
	n := req.Length
	if n <= 0 || n > ChunkMax {
		n = ChunkMax
	}
	f, err := os.Open(path)
	if err != nil {
		reply.Error = err.Error()
		_ = u.links.SendOn(from, protocol.MsgWorkerUpdateChunk, reply)
		return
	}
	defer f.Close()
	buf := make([]byte, n)
	got, rerr := f.ReadAt(buf, req.Offset)
	reply.Data = buf[:got]
	if errors.Is(rerr, io.EOF) {
		reply.EOF = true
	} else if rerr != nil {
		reply.Error = rerr.Error()
	}
	if fi, err := f.Stat(); err == nil && req.Offset+int64(got) >= fi.Size() {
		reply.EOF = true
	}
	_ = u.links.SendOn(from, protocol.MsgWorkerUpdateChunk, reply)
}

// OnStatus applies the update report of the syred on link from.
func (u *Service) OnStatus(ctx context.Context, from fleet.Link, env protocol.Envelope) {
	st, err := protocol.DecodePayload[protocol.WorkerUpdateStatus](env)
	if err != nil {
		return
	}
	id := from.Machine
	switch st.State {
	case protocol.UpdateStateDownloading:
		u.setMachine(id, MachineUpdateUpdating, "Downloading", st.Done, st.Total)
		u.broadcastProgress()
		return
	case protocol.UpdateStateVerifying:
		u.setMachine(id, MachineUpdateUpdating, "Verifying", st.Total, st.Total)
	case protocol.UpdateStateStopping:
		u.recordInterrupted(ctx, id, st)
		u.setMachine(id, MachineUpdateUpdating, "Stopping its sessions", 0, 0)
	case protocol.UpdateStateRestarting:
		u.recordInterrupted(ctx, id, st)
		if w, err := u.store.GetWorker(ctx, id); err == nil && !u.machineOutdated(w.Version) {
			return // a replayed report from before the restart: already current
		}
		u.setMachine(id, MachineUpdateRestarting, "Restarting on "+st.Version, 0, 0)
	case protocol.UpdateStateUnsupported:
		u.setMachine(id, MachineUpdateUnsupported, st.Error, 0, 0)
		u.flushQueued(ctx, id)
	case protocol.UpdateStateFailed:
		retry := updateRetryAfter
		if st.RolledBack {
			// That version does not start there: only Update now tries it again.
			retry = 0
		}
		u.failMachine(id, st.Error, retry)
	}
	u.Broadcast()
}
