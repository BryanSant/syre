package worker

import (
	"cmp"
	"time"

	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/worker/chat"
	"github.com/BryanSant/syre/internal/worker/shells"
)

// Stall handling (docs/design/stall-handling.md): every heartbeat carries what syred saw
// of each hosted chat's progress. The chat manager knows the agent's stream (its last
// event, the last tool call it completed, the running command); the shells tracker,
// sampling the process table once a second, knows the CPU and I/O of the commands under
// it; the activity publisher knows its jobs. Nothing here decides: the hub does.

// foregroundSkew is how much earlier than its tool call a command's shell may start
// (clock and event latency) and still be the call's process.
const foregroundSkew = 2 * time.Second

// sessionProgress assembles the progress of every hosted chat for the heartbeat.
func (d *Daemon) sessionProgress() []protocol.SessionProgress {
	if d.chat == nil {
		return nil
	}
	var out []protocol.SessionProgress
	for id, cp := range d.chat.Progress() {
		key := "chat:" + id
		sp, _ := d.shells.Progress(key)
		out = append(out, buildProgress(id, cp, sp, d.activity.Nodes(key)))
	}
	return out
}

// buildProgress joins a chat's stream progress, its shells' activity and the nodes of its
// tree it may wait on (servers run for the agent itself: not those).
func buildProgress(chatID string, cp chat.ChatProgress, sp shells.Progress, jobs []protocol.ActivityNode) protocol.SessionProgress {
	p := protocol.SessionProgress{ChatID: chatID, StreamAt: cp.StreamAt, ToolDoneAt: cp.ToolDoneAt, TurnActive: cp.TurnActive}
	byPID := make(map[int]shells.ProcProgress, len(sp.Shells))
	p.CPUKnown, p.IOKnown = len(sp.Shells) > 0, len(sp.Shells) > 0
	for _, sh := range sp.Shells {
		byPID[sh.PID] = sh
		p.CPUAt = protocol.Latest(p.CPUAt, sh.CPUAt)
		p.IOAt = protocol.Latest(p.IOAt, sh.IOAt)
		p.CPUKnown = p.CPUKnown && sh.CPUKnown
		p.IOKnown = p.IOKnown && sh.IOKnown
	}
	fgPID := 0
	if fg := cp.Foreground; fg != nil {
		c := &protocol.CommandProgress{ToolCallID: fg.ToolCallID, Command: fg.Command, StartedAt: fg.StartedAt}
		c.OutputAt = fg.OutputAt
		claimed := map[int]bool{}
		for _, j := range jobs {
			if j.Background && j.PID > 0 {
				claimed[j.PID] = true
			}
		}
		// The command's shell: the newest live shell started with the call, not a
		// background job's.
		var best *shells.ProcProgress
		for i := range sp.Shells {
			sh := &sp.Shells[i]
			if claimed[sh.PID] || sh.Dangling || sh.StartedAt.Before(fg.StartedAt.Add(-foregroundSkew)) {
				continue
			}
			if best == nil || sh.StartedAt.After(best.StartedAt) {
				best = sh
			}
		}
		if best != nil {
			fgPID = best.PID
			c.PID, c.CPUAt, c.IOAt, c.CPUKnown, c.IOKnown = best.PID, best.CPUAt, best.IOAt, best.CPUKnown, best.IOKnown
		} else {
			// Its shell already exited while the call still runs.
			for _, ex := range sp.Exited {
				if !ex.StartedAt.Before(fg.StartedAt.Add(-foregroundSkew)) {
					c.PID, c.ExitedAt, c.CPUKnown, c.IOKnown = ex.PID, ex.At, true, true
				}
			}
		}
		p.OutputAt = protocol.Latest(p.OutputAt, c.OutputAt)
		p.Foreground = c
	}
	for _, j := range jobs {
		p.JobAt = protocol.Latest(p.JobAt, jobChangedAt(j))
		if j.Kind == protocol.NodeServer || j.Finished() || (fgPID > 0 && j.PID == fgPID) || len(p.Jobs) >= protocol.MaxNodes {
			continue
		}
		jp := protocol.JobProgress{ID: j.ID, Kind: j.Kind, State: j.State, Command: cmp.Or(j.Command, j.Title),
			AgentTaskID: j.AgentTaskID, ToolCallID: j.ToolCallID, StartedAt: j.StartedAt, Since: j.Since}
		if sh, ok := byPID[j.PID]; ok && j.PID > 0 {
			jp.PID, jp.CPUAt, jp.IOAt, jp.CPUKnown, jp.IOKnown = sh.PID, sh.CPUAt, sh.IOAt, sh.CPUKnown, sh.IOKnown
		}
		p.Jobs = append(p.Jobs, jp)
	}
	return p
}

// jobChangedAt is the last change of a job that is progress: it started, it finished, or
// (a job the agent reports, with no process of its own) it changed state. A process's
// running and idle are read off the process table, where a loop that polls looks idle in
// the instant between two probes: those flips say nothing happened, so they are not
// counted, or a session polling forever would never go quiet.
func jobChangedAt(j protocol.ActivityNode) time.Time {
	if j.PID > 0 {
		return protocol.Latest(j.StartedAt, j.EndedAt)
	}
	return protocol.Latest(j.StartedAt, j.Since, j.EndedAt)
}

// keepChatOpen keeps an idle chat engine open while its commands still run (closing the
// engine ends its process group, and with it a job a declared wait may wait on).
func (d *Daemon) keepChatOpen(chatID string) bool {
	sp, ok := d.shells.Progress("chat:" + chatID)
	if !ok {
		return false
	}
	for _, sh := range sp.Shells {
		if sh.Busy && !sh.Dangling {
			return true
		}
	}
	return false
}
