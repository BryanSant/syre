package worker

import (
	"cmp"
	"context"
	"encoding/json/v2"
	"errors"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/worker/activity"
	"github.com/BryanSant/syre/internal/worker/chat"
	"github.com/BryanSant/syre/internal/worker/observe"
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
	// subagentTailBytes is how much of a sub-agent's transcript is read for its state.
	subagentTailBytes = 64 << 10
	// jobOutputTail and jobDetailMaxEvents bound a job detail reply.
	jobOutputTail      = 16 << 10
	jobDetailMaxEvents = 200
	jobDetailMaxRead   = 4 << 20
	// maxBashCalls bounds the running Bash calls remembered per session.
	maxBashCalls = 64
)

// sessionJobs is what syred knows of one observed session's background work.
type sessionJobs struct {
	extID string
	// path is the session's transcript (sub-agents' transcripts sit beside it); agent
	// is the session's agent.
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
	bash   map[string]bashCall
	shells activity.Shells
	sent   protocol.ExternalSessionJobs
	dirty  bool
}

type bashCall struct {
	command string
	at      time.Time
}

type observedJob struct {
	// agent is the session's agent ("claude", "agy", …): its rule says which output
	// files may be read (observe.JobOutputOK).
	agent      string
	job        protocol.BackgroundJob
	outputFile string
	// transcript is a sub-agent's transcript, once found; size its last read size.
	transcript string
	size       int64
	// lookedAt is when a sub-agent's transcript was last looked for or a shell's output
	// file last polled.
	lookedAt time.Time
	// pollRunning: the agent's poller last saw this shell still running (its output file
	// says so), so it isn't dropped for want of a matching process.
	pollRunning bool
}

// jobsFor returns key's job state, creating it (o.mu held).
func (o *observedSessions) jobsFor(extID string) *sessionJobs {
	if o.jobs == nil {
		o.jobs = map[string]*sessionJobs{}
	}
	sj := o.jobs[extID]
	if sj == nil {
		sj = &sessionJobs{extID: extID, jobs: map[string]*observedJob{}, byTask: map[string]string{}, bash: map[string]bashCall{}}
		o.jobs[extID] = sj
	}
	return sj
}

// applyJobEvents records what events say about s's background jobs (o.mu held).
func (o *observedSessions) applyJobEvents(s observe.Session, evs []protocol.AgentChatEvent) {
	sj := o.jobs[s.ID]
	for _, ev := range evs {
		if ev.Kind != protocol.EventJob && (ev.Kind != protocol.EventToolCall || sj == nil && ev.ToolCall.Name != "Bash") {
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
		sj.path, sj.live, sj.agent = s.Path, s.Live(), s.Agent
	}
}

// apply records one event; it reports whether a job changed.
func (sj *sessionJobs) apply(ev protocol.AgentChatEvent) bool {
	if ev.Kind == protocol.EventToolCall {
		tc := ev.ToolCall
		if tc.Status == "running" {
			if tc.Name == "Bash" && len(sj.bash) < maxBashCalls {
				sj.bash[tc.ID] = bashCall{command: bashCommand(tc), at: ev.At}
			}
			return false
		}
		delete(sj.bash, tc.ID)
		// A foreground sub-agent ends with its call.
		if j := sj.jobs[tc.ID]; j != nil && j.job.Kind == protocol.JobAgent && !j.job.Background && !j.job.Finished() {
			st := protocol.JobDone
			if tc.Status == "failed" {
				st = protocol.JobFailed
			}
			j.finish(st, nil, ev.At)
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
			j = &observedJob{job: protocol.BackgroundJob{ID: id, Kind: e.Kind, Title: e.Title, Command: e.Command,
				AgentType: e.AgentType, Background: e.Background, State: protocol.JobRunning,
				StartedAt: ev.At, Since: ev.At, ToolCallID: e.ToolCallID}}
		case e.OutputFile != "":
			// A foreground Bash call sent to the background while it ran.
			call := sj.bash[id]
			at := call.at
			if at.IsZero() {
				at = ev.At
			}
			j = &observedJob{job: protocol.BackgroundJob{ID: id, Kind: protocol.JobShell, Command: call.command,
				Background: true, State: protocol.JobRunning, StartedAt: at, Since: ev.At, ToolCallID: id}}
		default:
			return false // a job whose start we never read
		}
		sj.jobs[id] = j
		sj.order = append(sj.order, id)
	}
	if e.TaskID != "" && j.job.AgentTaskID == "" {
		j.job.AgentTaskID = e.TaskID
		sj.byTask[e.TaskID] = id
	}
	if e.OutputFile != "" {
		j.outputFile = e.OutputFile
		j.job.HasOutput = true
	}
	if e.PID > 0 {
		j.job.PID = e.PID // the process tree's shell with this pid is this job's (MergeJobs)
	}
	switch e.Status {
	case protocol.JobDone, protocol.JobFailed, protocol.JobKilled:
		j.finish(e.Status, e.ExitCode, ev.At)
	case protocol.JobRunning:
		if j.job.Finished() { // an agent resumed with a new message
			j.job.State, j.job.Since, j.job.EndedAt, j.job.ExitCode = protocol.JobRunning, ev.At, time.Time{}, nil
		}
	}
	return true
}

func (j *observedJob) finish(state string, exit *int, at time.Time) {
	j.job.State, j.job.Since, j.job.EndedAt, j.job.Label = state, at, at, ""
	if exit != nil {
		n := *exit
		j.job.ExitCode = &n
	}
}

// bashCommand is a Bash tool call's command from its (possibly cut) input.
func bashCommand(tc *protocol.AgentToolCall) string {
	var in struct {
		Command string `json:"command"`
	}
	if json.Unmarshal([]byte(tc.Input), &in) == nil && in.Command != "" {
		return in.Command
	}
	return strings.TrimPrefix(tc.Title, "Run: ")
}

// setShells records the shells of an observed session's agent (from the process poller).
func (o *observedSessions) setShells(extID string, s activity.Shells) {
	o.mu.Lock()
	sj := o.jobs[extID]
	if sj == nil && s.Count == 0 {
		o.mu.Unlock()
		return
	}
	sj = o.jobsFor(extID)
	sj.shells, sj.dirty = s, true
	o.mu.Unlock()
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
// poller, ends jobs of sessions that ended, drops finished jobs once they lingered, and
// sends what changed.
func (o *observedSessions) tickJobs(send func(protocol.ExternalSessionJobs)) {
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
		job         protocol.BackgroundJob
	}
	var polls []poll
	o.mu.Lock()
	for _, sj := range o.jobs {
		if st := o.findState(sj.extID); st != nil {
			sj.live = st.live || st.p.Status != protocol.ChatStatusDone
		} else {
			sj.live = false
		}
		for _, id := range sj.order {
			j := sj.jobs[id]
			if j.job.Finished() {
				continue
			}
			if !sj.live {
				// The agent is gone: its jobs went with it (a shell that outlived it still
				// shows as a dangling shell).
				j.finish(protocol.JobKilled, nil, now)
				sj.dirty = true
				continue
			}
			if j.job.Kind == protocol.JobAgent && now.Sub(j.lookedAt) >= subagentLookEvery {
				j.lookedAt = now
				looks = append(looks, look{sj, j})
			}
			if j.job.Kind == protocol.JobShell && j.outputFile != "" && now.Sub(j.lookedAt) >= jobPollEvery && observe.HasJobPoller(sj.agent) {
				j.lookedAt = now
				polls = append(polls, poll{look{sj, j}, sj.agent, j.outputFile, j.job})
			}
		}
	}
	paths := make([]string, len(looks))
	for i, l := range looks {
		paths[i] = l.sj.path
	}
	o.mu.Unlock()

	// Shells: poll outside the lock, apply under it.
	type polled struct {
		state string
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
		switch {
		case !r.ok || j.job.Finished():
		case r.state == protocol.JobDone, r.state == protocol.JobFailed, r.state == protocol.JobKilled:
			j.finish(r.state, r.exit, now)
			p.sj.dirty = true
		}
	}
	o.mu.Unlock()

	// Sub-agents: read outside the lock, apply under it.
	type seen struct {
		path, state, label string
		size               int64
		finished           bool
		agentType          string
	}
	results := make([]seen, len(looks))
	for i, l := range looks {
		o.mu.Lock()
		job, tr, size := l.j.job, l.j.transcript, l.j.size
		o.mu.Unlock()
		results[i] = seen{path: tr, size: size}
		if tr == "" {
			tr = findSubagentTranscript(paths[i], job)
			results[i].path = tr
		}
		if tr == "" {
			continue
		}
		if meta := readSubagentMeta(tr); meta.Finished && job.Background {
			results[i].finished = true
		} else if meta.AgentType != "" {
			results[i].agentType = meta.AgentType
		}
		info, err := os.Stat(tr)
		if err != nil || info.Size() == size {
			continue
		}
		results[i].size = info.Size()
		results[i].state, results[i].label = subagentNow(tr, info.Size())
	}

	o.mu.Lock()
	for i, l := range looks {
		r, j := results[i], l.j
		if r.path != "" && j.transcript == "" {
			j.transcript, j.job.HasOutput, l.sj.dirty = r.path, true, true
		}
		if r.agentType != "" && j.job.AgentType == "" {
			j.job.AgentType, l.sj.dirty = r.agentType, true
		}
		if r.finished && !j.job.Finished() {
			j.finish(protocol.JobDone, nil, now)
			l.sj.dirty = true
			continue
		}
		if r.size != j.size && r.state != "" {
			j.size = r.size
			if r.state != j.job.State || r.label != j.job.Label {
				if r.state != j.job.State {
					j.job.Since = now
				}
				j.job.State, j.job.Label, l.sj.dirty = r.state, r.label, true
			}
		}
	}
	var out []protocol.ExternalSessionJobs
	for extID, sj := range o.jobs {
		// Drop finished jobs that lingered, and shell jobs no process ever matched.
		keep := sj.order[:0]
		for _, id := range sj.order {
			j := sj.jobs[id]
			drop := j.job.Finished() && now.Sub(j.job.EndedAt) >= jobLinger
			if !drop && j.job.Kind == protocol.JobShell && !j.job.Finished() && now.Sub(j.job.StartedAt) >= jobOrphanAfter && !j.pollRunning && sj.shells.Count > 0 && !shellMatched(sj, j.job) {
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
		if !sj.dirty {
			continue
		}
		sj.dirty = false
		msg := sj.report()
		if sameExternalJobs(msg, sj.sent) {
			continue
		}
		sj.sent = msg
		out = append(out, msg)
		if len(sj.order) == 0 && sj.shells.Count == 0 && !sj.live {
			delete(o.jobs, extID)
		}
	}
	o.mu.Unlock()
	for _, m := range out {
		send(m)
	}
}

// findState is the observed state of the session with external id extID (o.mu held).
func (o *observedSessions) findState(extID string) *observedState {
	for _, st := range o.st {
		if st.p.ExternalID == extID {
			return st
		}
	}
	return nil
}

// report is the session's shells and jobs as sent to the hub (o.mu held).
func (sj *sessionJobs) report() protocol.ExternalSessionJobs {
	reported := make([]protocol.BackgroundJob, 0, len(sj.order))
	for _, id := range sj.order {
		reported = append(reported, sj.jobs[id].job)
	}
	jobs := activity.MergeJobs(reported, sj.shells.List, nil)
	if len(jobs) == 0 {
		jobs = nil
	}
	return protocol.ExternalSessionJobs{ExternalID: sj.extID, Shells: sj.shells.Count, ShellsBusy: sj.shells.Busy,
		ShellList: sj.shells.List, Jobs: jobs}
}

// shellMatched reports whether a process of the session runs j's command.
func shellMatched(sj *sessionJobs, j protocol.BackgroundJob) bool {
	for _, m := range activity.MergeJobs([]protocol.BackgroundJob{j}, sj.shells.List, nil) {
		if m.ID == j.ID {
			return m.PID > 0
		}
	}
	return false
}

func sameExternalJobs(a, b protocol.ExternalSessionJobs) bool {
	x := protocol.SessionActivity{Shells: a.Shells, ShellsBusy: a.ShellsBusy, ShellList: a.ShellList, Jobs: a.Jobs}
	y := protocol.SessionActivity{Shells: b.Shells, ShellsBusy: b.ShellsBusy, ShellList: b.ShellList, Jobs: b.Jobs}
	return x.SameDetail(y)
}

// subagentsDir is where claude keeps the sub-agents of the session at path.
func subagentsDir(path string) string {
	return filepath.Join(strings.TrimSuffix(path, ".jsonl"), "subagents")
}

// subagentMeta is the part of claude's agent-<id>.meta.json used here.
type subagentMeta struct {
	AgentType string `json:"agentType"`
	ToolUseID string `json:"toolUseId"`
	Finished  bool   `json:"finished"`
}

func readSubagentMeta(transcript string) subagentMeta {
	var m subagentMeta
	if b, err := os.ReadFile(strings.TrimSuffix(transcript, ".jsonl") + ".meta.json"); err == nil {
		_ = json.Unmarshal(b, &m)
	}
	return m
}

// findSubagentTranscript finds a sub-agent's transcript: by its agent id, else by the
// tool call that started it (a foreground agent's id is only known when it ends).
func findSubagentTranscript(sessionPath string, j protocol.BackgroundJob) string {
	if sessionPath == "" {
		return ""
	}
	dir := subagentsDir(sessionPath)
	if j.AgentTaskID != "" {
		p := filepath.Join(dir, "agent-"+j.AgentTaskID+".jsonl")
		if _, err := os.Stat(p); err == nil {
			return p
		}
	}
	if j.ToolCallID == "" {
		return "" // keyed by its own id only (grok's), with no tool call to match
	}
	metas, _ := filepath.Glob(filepath.Join(dir, "agent-*.meta.json"))
	for _, m := range metas {
		tr := strings.TrimSuffix(m, ".meta.json") + ".jsonl"
		if readSubagentMeta(tr).ToolUseID == j.ToolCallID {
			if _, err := os.Stat(tr); err == nil {
				return tr
			}
		}
	}
	return ""
}

// subagentNow is what a sub-agent does now, from the end of its transcript: running a
// tool (working, with the call's title), writing (speaking), else thinking.
func subagentNow(path string, size int64) (state, label string) {
	b, err := readTail(path, size, subagentTailBytes)
	if err != nil {
		return "", ""
	}
	evs := observe.ClaudeSidechainEvents("", b)
	running := map[string]*protocol.AgentToolCall{}
	var order []string
	last := ""
	for _, ev := range evs {
		switch ev.Kind {
		case protocol.EventToolCall:
			if ev.ToolCall.Status == "running" {
				running[ev.ToolCall.ID] = ev.ToolCall
				order = append(order, ev.ToolCall.ID)
			} else {
				delete(running, ev.ToolCall.ID)
			}
			last = "tool"
		case protocol.EventMessage:
			last = "message"
		}
	}
	for i := len(order) - 1; i >= 0; i-- {
		if tc := running[order[i]]; tc != nil {
			return protocol.ActivityWorking, chat.Truncate(cmp.Or(tc.Title, tc.Name), 160)
		}
	}
	if last == "message" {
		return protocol.ActivitySpeaking, ""
	}
	return protocol.ActivityThinking, ""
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

// JobDetail reads one job's detail for MsgJobDetail.
func (o *observedSessions) JobDetail(_ context.Context, req protocol.JobDetailRequest) protocol.JobDetail {
	res := protocol.JobDetail{JobID: req.JobID}
	o.mu.Lock()
	var j observedJob
	found := false
	if sj := o.jobs[req.ExternalID]; sj != nil {
		if p := sj.jobs[req.JobID]; p != nil {
			j, found = *p, true
			j.agent = sj.agent
		}
		if !found {
			res.Reason = "Only the process is known for this shell: its output goes to the agent's terminal."
		}
	}
	o.mu.Unlock()
	if !found {
		if res.Reason == "" {
			res.Reason = "This machine no longer tracks that job."
		}
		return res
	}
	switch j.job.Kind {
	case protocol.JobShell:
		return shellJobDetail(res, j)
	case protocol.JobAgent:
		return agentJobDetail(res, j)
	}
	res.Reason = "No detail for this job."
	return res
}

func shellJobDetail(res protocol.JobDetail, j observedJob) protocol.JobDetail {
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

func agentJobDetail(res protocol.JobDetail, j observedJob) protocol.JobDetail {
	if j.transcript == "" {
		res.Reason = "Its transcript hasn't been found yet."
		return res
	}
	info, err := os.Stat(j.transcript)
	if err != nil {
		res.Reason = "Its transcript can't be read: " + err.Error()
		return res
	}
	b, err := readTail(j.transcript, info.Size(), jobDetailMaxRead)
	if err != nil {
		res.Reason = "Its transcript can't be read: " + err.Error()
		return res
	}
	res.Available = true
	res.AgentType = cmp.Or(j.job.AgentType, readSubagentMeta(j.transcript).AgentType)
	res.EventsTruncated = info.Size() > int64(len(b))
	var steps []protocol.AgentChatEvent
	for _, ev := range observe.ClaudeSidechainEvents("", b) {
		switch ev.Kind {
		case protocol.EventUserMessage:
			if res.Prompt == "" && !res.EventsTruncated {
				res.Prompt = ev.Text
				continue
			}
		case protocol.EventMessage, protocol.EventToolCall:
		default:
			continue
		}
		steps = append(steps, ev)
	}
	// A tool call's result replaces its start (same id): keep each call once, last state.
	at := map[string]int{}
	var out []protocol.AgentChatEvent
	for _, ev := range steps {
		if ev.Kind == protocol.EventToolCall {
			if i, ok := at[ev.ToolCall.ID]; ok {
				out[i] = ev
				continue
			}
			at[ev.ToolCall.ID] = len(out)
		}
		out = append(out, ev)
	}
	if len(out) > jobDetailMaxEvents {
		out, res.EventsTruncated = out[len(out)-jobDetailMaxEvents:], true
	}
	for i := range out {
		out[i].Seq = int64(i + 1)
	}
	res.Events = out
	return res
}
