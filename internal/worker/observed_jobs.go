package worker

import (
	"cmp"
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/worker/activity"
	"github.com/BryanSant/syre/internal/worker/chat"
	"github.com/BryanSant/syre/internal/worker/observe"
	"github.com/BryanSant/syre/internal/worker/ownership"
)

// Background jobs of observed sessions (SYR-MVBMN). An observed session's transcript
// says when the agent starts a background shell or a sub-agent and when it ends
// (protocol.EventJob); the process tree under its agent shows its shells. Both are merged
// into the session's jobs (activity.MergeJobs) and sent to the hub whenever they change
// (MsgExternalSessionJobs). A browser expanding a job asks for its detail
// (MsgJobDetail): a shell's output so far, a sub-agent's prompt and steps.

const (
	// jobLinger is how long a finished job stays in the reported list, so a browser
	// shows its result before it leaves.
	jobLinger = 15 * time.Second
	// jobOrphanAfter: a running shell job no process matched for this long is dropped
	// (the session's records lost track of it: stopped some way they don't record), but
	// only when the session's shells are visible at all: an agent that runs commands
	// outside its process tree (agy may) still gets its jobs, ended by its records. Its
	// process, if any, still shows as a shell.
	jobOrphanAfter = time.Minute
	// subagentLookEvery bounds how often a sub-agent's transcript is looked for or
	// re-read.
	subagentLookEvery = 2 * time.Second
	// jobPollEvery bounds how often a running shell's output file is polled for its end,
	// for an agent that registered a poller (observe.RegisterJobPoller).
	jobPollEvery = 2 * time.Second
	// jobOutputTail bounds a shell job detail reply.
	jobOutputTail = 16 << 10
	// maxBashCalls bounds the running Bash calls remembered per session.
	maxBashCalls = 64
)

// sessionJobs is what syred knows of one conversation's background work. Its row
// reports the jobs of all its conversations: a sub-agent started before a /clear runs on.
type sessionJobs struct {
	// conv is the conversation; path its transcript (sub-agents' transcripts sit beside
	// it); agent its agent.
	conv  string
	path  string
	agent string
	live  bool
	// order lists job ids by start; jobs holds them; byTask maps the agent's own id
	// (background task / agent id) to the job id.
	order  []string
	jobs   map[string]*observedJob
	byTask map[string]string
	// bash remembers running foreground Bash calls (tool call id), so a call the user
	// sends to the background while it runs becomes a job with its command.
	bash  map[string]bashCall
	dirty bool
	// metasAt is when its sub-agents' own sub-agents were last listed.
	metasAt time.Time
	// continued: the conversation went on in another session (handOff); its sub-agent
	// folder is a copy that never learns how they ended.
	continued bool
}

// rowJobs is a row's processes (its agent's tree) and what was last sent for it.
type rowJobs struct {
	procs activity.Procs
	sent  protocol.ExternalSessionNodes
	dirty bool
}

type bashCall struct {
	command string
	at      time.Time
}

type observedJob struct {
	// agent is the session's agent ("claude", "agy", …): its rule says which output
	// files may be read (observe.JobOutputOK) and which SubagentReader polls/reads it.
	agent      string
	job        protocol.ActivityNode
	outputFile string
	// version is the last file fingerprint observed by observe.PollSubagent.
	version int64
	// lookedAt is when a sub-agent's transcript was last looked for or a shell's output
	// file last polled.
	lookedAt time.Time
	// pollRunning: the agent's poller last saw this shell still running (its output file
	// says so), so it isn't dropped for want of a matching process.
	pollRunning bool
	// calls are a sub-agent's shell calls in flight (its transcript says): their shells
	// nest under it.
	calls []ownership.Call
}

// jobsFor returns conversation conv's job state, creating it (o.mu held).
func (o *observedSessions) jobsFor(conv string) *sessionJobs {
	if o.jobs == nil {
		o.jobs = map[string]*sessionJobs{}
	}
	sj := o.jobs[conv]
	if sj == nil {
		sj = &sessionJobs{conv: conv, jobs: map[string]*observedJob{}, byTask: map[string]string{}, bash: map[string]bashCall{}}
		o.jobs[conv] = sj
	}
	return sj
}

// rowJobsFor returns row key's shells and sent state, creating it (o.mu held).
func (o *observedSessions) rowJobsFor(key string) *rowJobs {
	if o.rowJobs == nil {
		o.rowJobs = map[string]*rowJobs{}
	}
	rj := o.rowJobs[key]
	if rj == nil {
		rj = &rowJobs{}
		o.rowJobs[key] = rj
	}
	return rj
}

// applyJobEvents records what events say about s's background jobs (o.mu held).
func (o *observedSessions) applyJobEvents(s observe.Session, evs []protocol.AgentChatEvent) {
	sj := o.jobs[s.ID]
	var siblings []*sessionJobs
	for _, conv := range o.rowConvs(o.rowKeyOf(s.ID)) {
		if conv != s.ID {
			if sib := o.jobs[conv]; sib != nil {
				siblings = append(siblings, sib)
			}
		}
	}
	for _, ev := range evs {
		if ev.Kind == protocol.EventUserMessage {
			if sj != nil {
				sj.continued = false
			}
			continue
		}
		if ev.Kind == protocol.EventContinued {
			if sj != nil && sj.handOff() {
				sj.dirty = true
			}
			continue
		}
		if ev.Kind != protocol.EventJob && (ev.Kind != protocol.EventToolCall || ev.ToolCall == nil) {
			continue
		}
		// A background job started before a /clear or fork in the same row reports its
		// end in the current conversation's transcript (and a fork copies its start):
		// the conversation that already tracks the job takes the event, so the row has
		// one job, not a copy that never starts or never ends.
		if sib := ownerOf(siblings, ev); sib != nil && (sj == nil || !sj.hasJob(ev)) {
			if sib.apply(ev) {
				sib.dirty = true
			}
			continue
		}
		if ev.Kind == protocol.EventToolCall && sj == nil && ev.ToolCall.Name != "Bash" {
			continue
		}
		if sj == nil {
			sj = o.jobsFor(s.ID)
		}
		if sj.apply(ev) {
			sj.dirty = true
		}
	}
	if sj != nil {
		if s.ContinuedIn != "" && sj.handOff() {
			sj.dirty = true
		}
		sj.path, sj.live, sj.agent = s.Path, s.Live(), s.Agent
	}
}

// ownerOf is the conversation among convs that already tracks ev's job, or nil.
func ownerOf(convs []*sessionJobs, ev protocol.AgentChatEvent) *sessionJobs {
	for _, sj := range convs {
		if sj.hasJob(ev) {
			return sj
		}
	}
	return nil
}

// hasJob reports whether sj already tracks the job referenced by ev.
func (sj *sessionJobs) hasJob(ev protocol.AgentChatEvent) bool {
	if ev.Kind == protocol.EventToolCall {
		return ev.ToolCall != nil && sj.jobs[ev.ToolCall.ID] != nil
	}
	if ev.Kind != protocol.EventJob || ev.Job == nil {
		return false
	}
	e := ev.Job
	if e.ToolCallID != "" && sj.jobs[e.ToolCallID] != nil {
		return true
	}
	return e.TaskID != "" && (sj.byTask[e.TaskID] != "" || sj.jobs[e.TaskID] != nil)
}

// handOff drops the sub-agents still running when the conversation went on in
// another session (protocol.EventContinued): that session carries a copy of their
// launches, and its records and sub-agent folder end them; this one never hears of
// them again. Shells stay: they are processes the old agent still runs, and the
// process tree tells when they end. It reports whether a job went.
func (sj *sessionJobs) handOff() bool {
	sj.continued = true
	keep := sj.order[:0]
	for _, id := range sj.order {
		j := sj.jobs[id]
		if j.job.Kind != protocol.NodeSubagent || j.job.Finished() {
			keep = append(keep, id)
			continue
		}
		delete(sj.jobs, id)
		if j.job.AgentTaskID != "" {
			delete(sj.byTask, j.job.AgentTaskID)
		}
	}
	gone := len(keep) < len(sj.order)
	clear(sj.order[len(keep):])
	sj.order = keep
	return gone
}

// apply records one event; it reports whether a job changed.
func (sj *sessionJobs) apply(ev protocol.AgentChatEvent) bool {
	if ev.Kind == protocol.EventToolCall {
		tc := ev.ToolCall
		if tc.Status == "running" {
			if cmd, ok := activity.ShellCommand(tc); ok && len(sj.bash) < maxBashCalls {
				if _, seen := sj.bash[tc.ID]; !seen {
					sj.bash[tc.ID] = bashCall{command: cmd, at: ev.At}
				}
			}
			return false
		}
		delete(sj.bash, tc.ID)
		// A foreground sub-agent ends with its call.
		if j := sj.jobs[tc.ID]; j != nil && j.job.Kind == protocol.NodeSubagent && !j.job.Background && !j.job.Finished() {
			st := protocol.NodeDone
			if tc.Status == "failed" {
				st = protocol.NodeFailed
			}
			activity.Finish(&j.job, st, nil, ev.At)
			return true
		}
		return false
	}
	e := ev.Job
	id := e.ToolCallID
	if id == "" {
		id = sj.byTask[e.TaskID]
	}
	if id == "" && e.Kind != "" {
		// A job its agent reports with no tool call (grok's sub-agents): keyed by its own
		// id, as the managed chat does (activity.Chat.onJob).
		id = e.TaskID
	}
	j := sj.jobs[id]
	if j == nil {
		switch {
		case id == "":
			return false
		case e.Kind != "":
			j = &observedJob{job: activity.JobNode(e, ev.At)}
			j.job.ID = id
		case e.OutputFile != "":
			// A foreground Bash call sent to the background while it ran.
			call := sj.bash[id]
			at := call.at
			if at.IsZero() {
				at = ev.At
			}
			j = &observedJob{job: protocol.ActivityNode{ID: id, Kind: protocol.NodeShell, Command: call.command,
				Background: true, State: protocol.NodeRunning, StartedAt: at.UTC(), Since: ev.At.UTC(), ToolCallID: id,
				Source: protocol.NodeSourceAgent}}
		default:
			return false // a job whose start we never read
		}
		sj.jobs[id] = j
		sj.order = append(sj.order, id)
	}
	if e.TaskID != "" && (j.job.AgentTaskID == "" || j.job.AgentTaskID == e.TaskID) {
		sj.byTask[e.TaskID] = id
	}
	if e.OutputFile != "" {
		j.outputFile = e.OutputFile
	}
	activity.ApplyJob(&j.job, e, ev.At)
	return true
}

// calls are the conversation's shell calls in flight in its main loop.
func (sj *sessionJobs) calls() []ownership.Call {
	out := make([]ownership.Call, 0, len(sj.bash))
	for id, c := range sj.bash {
		out = append(out, ownership.Call{ID: id, Command: c.command, At: c.at})
	}
	slices.SortFunc(out, func(a, b ownership.Call) int { return a.At.Compare(b.At) })
	return out
}

// setProcs records the processes of a row's agent (from the process poller).
func (o *observedSessions) setProcs(key string, procs activity.Procs) {
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.rowJobs[key] == nil && len(procs) == 0 {
		return
	}
	rj := o.rowJobsFor(key)
	rj.procs, rj.dirty = procs, true
}

// shellRoots maps every live observed session with a known agent process to it, keyed
// for the shell tracker (protocol.ExternalShellKey).
func (o *observedSessions) shellRoots() map[string]int {
	out := map[string]int{}
	for id, pid := range o.pids() {
		out[protocol.ExternalShellKey(id)] = pid
	}
	return out
}

// tickJobs refreshes sub-agents from their transcripts and shells from their agent's
// poller, ends jobs of rows that ended, drops finished jobs once they lingered, and
// sends each row's tree that changed.
func (o *observedSessions) tickJobs(send func(protocol.ExternalSessionNodes)) {
	now := o.now()
	type look struct {
		sj *sessionJobs
		j  *observedJob
	}
	var looks []look
	// polls are running shells whose agent's poller reads their output file for the end.
	type poll struct {
		look
		agent, file string
		job         protocol.ActivityNode
	}
	var polls []poll
	// metas are the conversations whose sub-agents may have sub-agents of their own.
	var metas []*sessionJobs
	o.mu.Lock()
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
					looks = append(looks, look{sj, j})
				}
			}
			if j.job.Kind == protocol.NodeShell && j.outputFile != "" && now.Sub(j.lookedAt) >= jobPollEvery && observe.HasJobPoller(sj.agent) {
				j.lookedAt = now
				polls = append(polls, poll{look{sj, j}, sj.agent, j.outputFile, j.job})
			}
		}
		if runningAgent && !sj.continued && now.Sub(sj.metasAt) >= subagentLookEvery {
			sj.metasAt = now
			metas = append(metas, sj)
		}
	}
	paths := make([]string, len(looks))
	for i, l := range looks {
		paths[i] = l.sj.path
	}
	metaPaths := make([]string, len(metas))
	metaAgents := make([]string, len(metas))
	for i, sj := range metas {
		metaPaths[i], metaAgents[i] = sj.path, sj.agent
	}
	o.mu.Unlock()

	// Sub-agents started by sub-agents: only their agent's store lists them (claude's
	// meta.json names the parent).
	listed := make([][]observe.SubagentEntry, len(metas))
	for i := range metas {
		listed[i] = observe.ListSubagents(metaAgents[i], metaPaths[i])
	}

	// Shells: poll outside the lock, apply under it.
	type polled struct {
		state protocol.JobState
		exit  *int
		ok    bool
	}
	pollResults := make([]polled, len(polls))
	for i, p := range polls {
		r := &pollResults[i]
		r.state, r.exit, r.ok = observe.PollJob(p.agent, p.job, p.file)
	}
	o.mu.Lock()
	for i, p := range polls {
		r, j := pollResults[i], p.j
		j.pollRunning = r.ok && r.state == protocol.JobRunning
		if !r.ok || j.job.Finished() {
			continue
		}
		if st := finishedJobState(r.state); st != "" {
			activity.Finish(&j.job, st, r.exit, now)
			p.sj.dirty = true
		}
	}
	for i, sj := range metas {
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
	o.mu.Unlock()

	// Sub-agents: poll each agent's SubagentReader outside the lock, apply under it.
	type subPoll struct {
		agent, sessionPath, altPath, sessionID string
		job                                    protocol.ActivityNode
		prevVersion                            int64
	}
	subPolls := make([]subPoll, len(looks))
	o.mu.Lock()
	for i, l := range looks {
		var altPath string
		if rs := o.out[o.rowKeyOf(l.sj.conv)]; rs != nil && rs.current != "" && rs.current != l.sj.conv {
			if curSJ := o.jobs[rs.current]; curSJ != nil && curSJ.path != "" {
				altPath = curSJ.path
			} else if curSess, ok := o.known[rs.current]; ok && curSess.Path != "" {
				altPath = curSess.Path
			}
		}
		subPolls[i] = subPoll{
			agent:       l.sj.agent,
			sessionPath: paths[i],
			altPath:     altPath,
			sessionID:   l.sj.conv,
			job:         l.j.job,
			prevVersion: l.j.version,
		}
	}
	o.mu.Unlock()
	results := make([]observe.SubagentSnap, len(looks))
	for i, sp := range subPolls {
		if sp.altPath != "" && sp.altPath != sp.sessionPath {
			if snap := observe.PollSubagent(context.Background(), sp.agent, sp.altPath, sp.sessionID, sp.job, sp.prevVersion); snap.Found {
				results[i] = snap
				continue
			}
		}
		results[i] = observe.PollSubagent(context.Background(), sp.agent, sp.sessionPath, sp.sessionID, sp.job, sp.prevVersion)
	}

	o.mu.Lock()
	for i, l := range looks {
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
	// Drop finished jobs that lingered, and shell jobs no process ever matched.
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
	// One tree per row: the jobs of all its conversations with its process's tree.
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
		dirty := rj.dirty
		var reported []protocol.ActivityNode
		reportedAt := map[string]int{}
		var calls []ownership.Call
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
	o.mu.Unlock()
	for _, m := range out {
		send(m)
	}
}

// finishedJobState is the node state of a finished job state ("" while it runs).
func finishedJobState(s protocol.JobState) protocol.NodeState {
	switch s {
	case protocol.JobDone:
		return protocol.NodeDone
	case protocol.JobFailed:
		return protocol.NodeFailed
	case protocol.JobKilled:
		return protocol.NodeKilled
	case protocol.JobRunning:
	}
	return ""
}

func nodeIDs(nodes []protocol.ActivityNode) []string {
	out := make([]string, len(nodes))
	for i, n := range nodes {
		out[i] = n.ID
	}
	return out
}

// rowKeyOf is the row conversation conv belongs to (conv itself when none).
func (o *observedSessions) rowKeyOf(conv string) string {
	if key, ok := o.convRow[conv]; ok {
		return key
	}
	return conv
}

func hasShells(procs activity.Procs) bool {
	for _, p := range procs {
		if p.Kind == protocol.NodeShell {
			return true
		}
	}
	return false
}

// shellMatched reports whether a process of the row runs shell job j.
func shellMatched(procs activity.Procs, j protocol.ActivityNode) bool {
	nodes, _ := activity.Tree([]protocol.ActivityNode{j}, nil, procs, nil)
	for _, n := range nodes {
		if n.ID == j.ID {
			return n.PID > 0
		}
	}
	return false
}

// readTail reads up to limit bytes from the end of path (of size bytes), starting at a
// line boundary.
func readTail(path string, size, limit int64) ([]byte, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	from := max(size-limit, 0)
	b := make([]byte, size-from)
	n, err := f.ReadAt(b, from)
	if err != nil && !errors.Is(err, io.EOF) {
		return nil, err
	}
	b = b[:n]
	if from > 0 {
		if i := strings.IndexByte(string(b), '\n'); i >= 0 {
			b = b[i+1:]
		}
	}
	return b, nil
}

// ansiEscape matches terminal escape sequences in a shell's output.
var ansiEscape = regexp.MustCompile(`\x1b\[[0-9;?]*[ -/]*[@-~]|\x1b\][^\x07]*(\x07|\x1b\\)`)

// hydrateJobs replays s from offset 0 to EOF to rebuild any background shells and
// sub-agents that were already running before syred restarted, and returns the
// conversation id it continued in ("" if none or resumed since).
// Must be called without o.mu held.
func (o *observedSessions) hydrateJobs(ctx context.Context, s observe.Session) string {
	src := o.source(s.Agent)
	if src == nil || s.Path == "" {
		return ""
	}
	var collected []protocol.AgentChatEvent
	var continuedIn string
	seenIDs := map[string]bool{}
	var offset int64
	for {
		if ctx.Err() != nil {
			break
		}
		evs, next, err := src.Read(ctx, s, offset)
		if err != nil || next <= offset {
			break
		}
		for _, ev := range evs {
			switch ev.Kind {
			case protocol.EventContinued:
				continuedIn = ev.ContinuedIn
				collected = append(collected, ev)
			case protocol.EventUserMessage:
				continuedIn = ""
				collected = append(collected, ev)
			case protocol.EventJob:
				if ev.Job != nil && ev.Job.ToolCallID != "" {
					seenIDs[ev.Job.ToolCallID] = true
				}
				collected = append(collected, ev)
			case protocol.EventToolCall:
				tc := ev.ToolCall
				if tc == nil {
					continue
				}
				if tc.Status == protocol.ToolRunning {
					if _, ok := activity.ShellCommand(tc); ok {
						seenIDs[tc.ID] = true
						collected = append(collected, ev)
					}
				} else if seenIDs[tc.ID] {
					delete(seenIDs, tc.ID)
					collected = append(collected, ev)
				}
			case protocol.EventSessionReady, protocol.EventMessage, protocol.EventMessageDelta, protocol.EventThoughtDelta,
				protocol.EventPlan, protocol.EventElicitation, protocol.EventElicitationOK, protocol.EventUsage,
				protocol.EventRateLimit, protocol.EventSubagent, protocol.EventStatus, protocol.EventTurnEnd,
				protocol.EventError, protocol.EventTitle, protocol.EventNotice, protocol.EventSteerHeard,
				protocol.EventSyreNote, protocol.EventMachineSwitched:
			}
		}
		offset = next
		if s.Size > 0 && offset >= s.Size {
			break
		}
	}
	if len(collected) == 0 {
		return continuedIn
	}
	now := o.now()
	o.mu.Lock()
	defer o.mu.Unlock()
	o.applyJobEvents(s, collected)
	// Immediately drop historical jobs that finished well before restart so they never
	// flash as lingering finished rows on the hub.
	if sj := o.jobs[s.ID]; sj != nil {
		keep := sj.order[:0]
		for _, id := range sj.order {
			j := sj.jobs[id]
			if j.job.Finished() && now.Sub(j.job.EndedAt) >= jobLinger {
				delete(sj.jobs, id)
				if j.job.AgentTaskID != "" {
					delete(sj.byTask, j.job.AgentTaskID)
				}
				continue
			}
			keep = append(keep, id)
		}
		sj.order = keep
		if len(sj.order) == 0 {
			delete(o.jobs, s.ID)
		} else {
			sj.dirty = true
		}
	}
	return continuedIn
}

// NodeDetail reads one node's detail for MsgNodeDetail.
func (o *observedSessions) NodeDetail(ctx context.Context, req protocol.NodeDetailRequest) protocol.NodeDetail {
	res := protocol.NodeDetail{NodeID: req.NodeID}
	o.mu.Lock()
	var j observedJob
	var sessionPath, sessionID string
	found := false
	tracked := false
	for _, conv := range o.rowConvs(req.ExternalID) {
		sj := o.jobs[conv]
		if sj == nil {
			continue
		}
		tracked = true
		if p := sj.jobs[req.NodeID]; p != nil {
			j, found = *p, true
			j.agent = sj.agent
			sessionPath, sessionID = sj.path, sj.conv
			break
		}
	}
	// A nested agent's node: its own conversation.
	var nested observe.Session
	if rj := o.rowJobs[req.ExternalID]; !found && rj != nil {
		for _, n := range rj.sent.Nodes {
			if n.ID == req.NodeID && n.Kind == protocol.NodeAgent && n.ConversationID != "" {
				nested = o.known[n.ConversationID]
			}
		}
	}
	if tracked && !found || o.rowJobs[req.ExternalID] != nil && !found {
		res.Reason = "Only the process is known for this shell: its output goes to the agent's terminal."
	}
	o.mu.Unlock()
	if nested.Path != "" {
		evs, _, _, _, err := o.readFrom(ctx, nested, 0, 0, "", nil)
		if err != nil && len(evs) == 0 {
			res.Reason = "Its conversation can't be read: " + err.Error()
			return res
		}
		d := observe.SubagentDetailFromEvents(evs, "", false)
		res.Available, res.Prompt, res.Events, res.EventsTruncated = true, d.Prompt, d.Events, d.Truncated
		res.Reason = ""
		return res
	}
	if !found {
		if res.Reason == "" {
			res.Reason = "This machine no longer tracks that node."
		}
		return res
	}
	switch j.job.Kind {
	case protocol.NodeShell, protocol.NodeServer:
		return shellJobDetail(res, j)
	case protocol.NodeSubagent, protocol.NodeAgent:
		d := observe.ReadSubagent(ctx, j.agent, sessionPath, sessionID, j.job)
		res.Available = d.Available
		res.Reason = d.Reason
		res.Prompt = d.Prompt
		res.AgentType = d.AgentType
		res.Events = d.Events
		res.EventsTruncated = d.Truncated
		return res
	}
	res.Reason = "No detail for this job."
	return res
}

func shellJobDetail(res protocol.NodeDetail, j observedJob) protocol.NodeDetail {
	path := filepath.Clean(j.outputFile)
	if !observe.JobOutputOK(j.agent, j.outputFile, j.job.AgentTaskID) {
		res.Reason = "The agent didn't say where this shell's output goes."
		return res
	}
	info, err := os.Stat(path)
	if err != nil || !info.Mode().IsRegular() {
		res.Reason = "Its output file is gone (the agent may have cleaned it up)."
		return res
	}
	b, err := readTail(path, info.Size(), jobOutputTail)
	if err != nil {
		res.Reason = "Its output can't be read: " + err.Error()
		return res
	}
	res.Available = true
	res.OutputTruncated = info.Size() > int64(len(b))
	res.Output = chat.Redact(ansiEscape.ReplaceAllString(strings.ToValidUTF8(string(b), "�"), ""))
	return res
}
