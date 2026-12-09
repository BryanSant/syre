package worker

import (
	"cmp"
	"context"
	"time"

	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/worker/activity"
	"github.com/BryanSant/syre/internal/worker/observe"
	"github.com/BryanSant/syre/internal/worker/ownership"
)

// jobLook is a running sub-agent job whose transcript is due a look.
type jobLook struct {
	sj *sessionJobs
	j  *observedJob
}

// jobPoll is a running shell whose agent's poller reads its output file for the end.
type jobPoll struct {
	jobLook
	agent, file string
	job         protocol.ActivityNode
}

// jobPolled is what an agent's poller said about one shell job.
type jobPolled struct {
	state protocol.JobState
	exit  *int
	ok    bool
}

// subagentPoll is one sub-agent look, copied under the lock so it can run outside it.
type subagentPoll struct {
	agent, sessionPath, altPath, sessionID string
	job                                    protocol.ActivityNode
	prevVersion                            int64
}

// jobsTick is one tickJobs pass: the jobs it looks at, collected under the lock and
// worked on outside it.
type jobsTick struct {
	now   time.Time
	looks []jobLook
	// paths are the looks' transcript paths, read under the lock.
	paths []string
	polls []jobPoll
	// metas are the conversations whose sub-agents may have sub-agents of their own.
	metas      []*sessionJobs
	metaPaths  []string
	metaAgents []string
}

// tickJobs refreshes sub-agents from their transcripts and shells from their agent's
// poller, ends jobs of rows that ended, drops finished jobs once they lingered, and
// sends each row's tree that changed.
func (o *observedSessions) tickJobs(send func(protocol.ExternalSessionNodes)) {
	t := o.collectJobLooks(o.now())

	// Sub-agents started by sub-agents: only their agent's store lists them (claude's
	// meta.json names the parent).
	listed := make([][]observe.SubagentEntry, len(t.metas))
	for i := range t.metas {
		listed[i] = observe.ListSubagents(t.metaAgents[i], t.metaPaths[i])
	}
	// Shells: poll outside the lock, apply under it.
	pollResults := make([]jobPolled, len(t.polls))
	for i, p := range t.polls {
		r := &pollResults[i]
		r.state, r.exit, r.ok = observe.PollJob(p.agent, p.job, p.file)
	}
	o.mu.Lock()
	o.applyShellPollsLocked(t, pollResults)
	o.addNestedSubagentsLocked(t, listed)
	o.mu.Unlock()

	results := o.pollSubagents(t)

	o.mu.Lock()
	o.applySubagentSnapsLocked(t, results)
	o.dropStaleJobsLocked(t.now)
	out := o.rowTreesLocked(t.now)
	o.mu.Unlock()
	for _, m := range out {
		send(m)
	}
}

// collectJobLooks marks each conversation live or not (ending the jobs of one whose agent
// is gone) and collects the sub-agents due a look, the shells due a poll and the
// conversations due a listing of nested sub-agents. It takes the lock.
func (o *observedSessions) collectJobLooks(now time.Time) *jobsTick {
	t := &jobsTick{now: now}
	o.mu.Lock()
	defer o.mu.Unlock()
	for _, sj := range o.jobs {
		// A conversation's jobs run while its row does (its process holds it, or held it
		// before a /clear): they go with the process.
		_, inRow := o.convRow[sj.conv]
		sj.live = inRow || o.rows == nil && o.rowStateOf(sj.conv) != nil
		runningAgent := false
		for _, id := range sj.order {
			j := sj.jobs[id]
			if j.job.Finished() {
				continue
			}
			if !sj.live {
				// The agent is gone: its jobs went with it (a shell that outlived it still
				// shows as a dangling shell).
				activity.Finish(&j.job, protocol.NodeKilled, nil, now)
				sj.dirty = true
				continue
			}
			if j.job.Kind == protocol.NodeSubagent {
				runningAgent = true
				if now.Sub(j.lookedAt) >= subagentLookEvery {
					j.lookedAt = now
					t.looks = append(t.looks, jobLook{sj, j})
				}
			}
			if j.job.Kind == protocol.NodeShell && j.outputFile != "" && now.Sub(j.lookedAt) >= jobPollEvery && observe.HasJobPoller(sj.agent) {
				j.lookedAt = now
				t.polls = append(t.polls, jobPoll{jobLook{sj, j}, sj.agent, j.outputFile, j.job})
			}
		}
		if runningAgent && !sj.continued && now.Sub(sj.metasAt) >= subagentLookEvery {
			sj.metasAt = now
			t.metas = append(t.metas, sj)
		}
	}
	t.paths = make([]string, len(t.looks))
	for i, l := range t.looks {
		t.paths[i] = l.sj.path
	}
	t.metaPaths = make([]string, len(t.metas))
	t.metaAgents = make([]string, len(t.metas))
	for i, sj := range t.metas {
		t.metaPaths[i], t.metaAgents[i] = sj.path, sj.agent
	}
	return t
}

// applyShellPollsLocked ends the shell jobs their poller saw end. The caller holds o.mu.
func (o *observedSessions) applyShellPollsLocked(t *jobsTick, pollResults []jobPolled) {
	for i, p := range t.polls {
		r, j := pollResults[i], p.j
		j.pollRunning = r.ok && r.state == protocol.JobRunning
		if !r.ok || j.job.Finished() {
			continue
		}
		if st := finishedJobState(r.state); st != "" {
			activity.Finish(&j.job, st, r.exit, t.now)
			p.sj.dirty = true
		}
	}
}

// addNestedSubagentsLocked adds the running sub-agents of sub-agents that the agent's
// store listed (listed[i] for t.metas[i]). The caller holds o.mu.
func (o *observedSessions) addNestedSubagentsLocked(t *jobsTick, listed [][]observe.SubagentEntry) {
	now := t.now
	for i, sj := range t.metas {
		for _, e := range listed[i] {
			if e.ParentAgentID == "" || e.Finished || sj.jobs[e.ToolUseID] != nil || len(sj.order) >= protocol.MaxNodes {
				continue
			}
			sj.jobs[e.ToolUseID] = &observedJob{job: protocol.ActivityNode{ID: e.ToolUseID, ParentID: e.ParentAgentID,
				Kind: protocol.NodeSubagent, Title: e.Title, AgentType: e.AgentType, Background: e.Background,
				State: protocol.NodeThinking, StartedAt: e.StartedAt.UTC(), Since: now.UTC(), ToolCallID: e.ToolUseID,
				AgentTaskID: e.AgentID, HasOutput: true, Source: protocol.NodeSourceAgent}}
			sj.byTask[e.AgentID] = e.ToolUseID
			sj.order = append(sj.order, e.ToolUseID)
			sj.dirty = true
		}
	}
}

// pollSubagents reads each looked-at sub-agent's transcript with its agent's
// SubagentReader: from the row's current conversation first when the row moved on (a
// /clear), else from the sub-agent's own. It copies what it needs under the lock and
// polls outside it.
func (o *observedSessions) pollSubagents(t *jobsTick) []observe.SubagentSnap {
	subPolls := make([]subagentPoll, len(t.looks))
	o.mu.Lock()
	for i, l := range t.looks {
		var altPath string
		if rs := o.out[o.rowKeyOf(l.sj.conv)]; rs != nil && rs.current != "" && rs.current != l.sj.conv {
			if curSJ := o.jobs[rs.current]; curSJ != nil && curSJ.path != "" {
				altPath = curSJ.path
			} else if curSess, ok := o.known[rs.current]; ok && curSess.Path != "" {
				altPath = curSess.Path
			}
		}
		subPolls[i] = subagentPoll{
			agent:       l.sj.agent,
			sessionPath: t.paths[i],
			altPath:     altPath,
			sessionID:   l.sj.conv,
			job:         l.j.job,
			prevVersion: l.j.version,
		}
	}
	o.mu.Unlock()
	results := make([]observe.SubagentSnap, len(t.looks))
	for i, sp := range subPolls {
		if sp.altPath != "" && sp.altPath != sp.sessionPath {
			if snap := observe.PollSubagent(context.Background(), sp.agent, sp.altPath, sp.sessionID, sp.job, sp.prevVersion); snap.Found {
				results[i] = snap
				continue
			}
		}
		results[i] = observe.PollSubagent(context.Background(), sp.agent, sp.sessionPath, sp.sessionID, sp.job, sp.prevVersion)
	}
	return results
}

// applySubagentSnapsLocked applies what each sub-agent's transcript said: output, type,
// title, background, its end, and its state and calls when they changed. The caller
// holds o.mu.
func (o *observedSessions) applySubagentSnapsLocked(t *jobsTick, results []observe.SubagentSnap) {
	now := t.now
	for i, l := range t.looks {
		r, j := results[i], l.j
		if !r.Found {
			continue
		}
		if r.HasOutput && !j.job.HasOutput {
			j.job.HasOutput, l.sj.dirty = true, true
		}
		if r.AgentType != "" && j.job.AgentType == "" {
			j.job.AgentType, l.sj.dirty = r.AgentType, true
		}
		if r.Title != "" && j.job.Title == "" {
			j.job.Title, l.sj.dirty = r.Title, true
		}
		if r.Background && !j.job.Background {
			j.job.Background, l.sj.dirty = true, true
		}
		if r.Finished && !j.job.Finished() {
			activity.Finish(&j.job, cmp.Or(finishedJobState(r.Status), protocol.NodeDone), nil, now)
			j.calls = nil
			l.sj.dirty = true
			continue
		}
		if r.Version != j.version && r.State != "" {
			j.version = r.Version
			j.calls = r.Calls
			st := activity.AgentNodeState(r.State)
			if st != "" && (st != j.job.State || r.Label != j.job.Label) {
				if st != j.job.State {
					j.job.Since = now.UTC()
				}
				j.job.State, j.job.Label, l.sj.dirty = st, r.Label, true
			}
		}
	}
}

// dropStaleJobsLocked drops finished jobs that lingered, and shell jobs no process ever
// matched. The caller holds o.mu.
func (o *observedSessions) dropStaleJobsLocked(now time.Time) {
	for conv, sj := range o.jobs {
		rj := o.rowJobs[o.rowKeyOf(conv)]
		keep := sj.order[:0]
		for _, id := range sj.order {
			j := sj.jobs[id]
			drop := j.job.Finished() && now.Sub(j.job.EndedAt) >= jobLinger
			if !drop && j.job.Kind == protocol.NodeShell && !j.job.Finished() && now.Sub(j.job.StartedAt) >= jobOrphanAfter && !j.pollRunning &&
				rj != nil && hasShells(rj.procs) && !shellMatched(rj.procs, j.job) {
				drop = true
			}
			if drop {
				delete(sj.jobs, id)
				if j.job.AgentTaskID != "" {
					delete(sj.byTask, j.job.AgentTaskID)
				}
				sj.dirty = true
				continue
			}
			keep = append(keep, id)
		}
		sj.order = keep
	}
}

// rowTreesLocked builds one tree per row (the jobs of all its conversations with its
// process's tree) and returns those that changed since last sent, forgetting a row that
// ended with nothing left. The caller holds o.mu.
func (o *observedSessions) rowTreesLocked(now time.Time) []protocol.ExternalSessionNodes {
	keys := map[string]bool{}
	for key := range o.out {
		keys[key] = true
	}
	for key := range o.rowJobs {
		keys[key] = true
	}
	for conv, sj := range o.jobs {
		if sj.dirty {
			keys[o.rowKeyOf(conv)] = true
		}
	}
	var out []protocol.ExternalSessionNodes
	for key := range keys {
		rj := o.rowJobsFor(key)
		convs := o.rowConvs(key)
		dirty, reported, calls := o.rowJobsLocked(rj, convs)
		if !dirty {
			continue
		}
		nodes, held := activity.Tree(reported, calls, rj.procs, o.describeLocked)
		if overdue := o.held.Note(key, held, now); len(overdue) > 0 {
			o.logger.Error("nodes whose parent never came: not shown", "row", key, "nodes", nodeIDs(overdue))
		}
		msg := protocol.ExternalSessionNodes{ExternalID: key, Nodes: nodes}
		if !protocol.SameNodes(msg.Nodes, rj.sent.Nodes) {
			rj.sent = msg
			out = append(out, msg)
		}
		if _, live := o.out[key]; !live && len(reported) == 0 && len(rj.procs) == 0 {
			delete(o.rowJobs, key)
			o.held.Forget(key)
			for _, c := range convs {
				delete(o.jobs, c)
			}
		}
	}
	return out
}

// rowJobsLocked gathers a row's jobs (a job reported by two conversations once, the
// newer's) and calls across its conversations, oldest first, clearing their dirty
// marks; dirty says whether the row or any of them changed. The caller holds o.mu.
func (o *observedSessions) rowJobsLocked(rj *rowJobs, convs []string) (dirty bool, reported []protocol.ActivityNode, calls []ownership.Call) {
	dirty = rj.dirty
	reportedAt := map[string]int{}
	for i := len(convs) - 1; i >= 0; i-- { // oldest conversation first
		sj := o.jobs[convs[i]]
		if sj == nil {
			continue
		}
		dirty = dirty || sj.dirty
		sj.dirty = false
		calls = append(calls, sj.calls()...)
		for _, id := range sj.order {
			j := sj.jobs[id]
			if idx, dup := reportedAt[j.job.ID]; dup {
				reported[idx] = j.job
			} else {
				reportedAt[j.job.ID] = len(reported)
				reported = append(reported, j.job)
			}
			for _, c := range j.calls {
				c.Owner = j.job.ID
				calls = append(calls, c)
			}
		}
	}
	rj.dirty = false
	return dirty, reported, calls
}
