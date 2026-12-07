package worker

import (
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
	// jobOutputTail bounds a shell job detail reply.
	jobOutputTail = 16 << 10
	// hydrateMaxChunks bounds how many Read chunks startup job hydration scans for one
	// carried live session (8 * 4 MiB = 32 MiB for JSONL transcripts).
	hydrateMaxChunks = 8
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
}

// rowJobs is a row's shells (its process tree) and what was last sent for it.
type rowJobs struct {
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
	// files may be read (observe.JobOutputOK) and which SubagentReader polls/reads it.
	agent      string
	job        protocol.BackgroundJob
	outputFile string
	// version is the last file fingerprint observed by observe.PollSubagent.
	version int64
	// lookedAt is when a sub-agent's transcript was last looked for or a shell's output
	// file last polled.
	lookedAt time.Time
	// pollRunning: the agent's poller last saw this shell still running (its output file
	// says so), so it isn't dropped for want of a matching process.
	pollRunning bool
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
		if tc.Status == protocol.ToolRunning {
			if tc.Name == "Bash" && len(sj.bash) < maxBashCalls {
				sj.bash[tc.ID] = bashCall{command: bashCommand(tc), at: ev.At}
			}
			return false
		}
		delete(sj.bash, tc.ID)
		// A foreground sub-agent ends with its call.
		if j := sj.jobs[tc.ID]; j != nil && j.job.Kind == protocol.JobAgent && !j.job.Background && !j.job.Finished() {
			st := protocol.JobDone
			if tc.Status == protocol.ToolFailed {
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
	if e.Background {
		j.job.Background = true
	}
	if e.Title != "" && j.job.Title == "" {
		j.job.Title = e.Title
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
	case protocol.JobIdle, protocol.JobThinking, protocol.JobWorking, protocol.JobSpeaking, protocol.JobAsking:
	}
	return true
}

func (j *observedJob) finish(state protocol.JobState, exit *int, at time.Time) {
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

// setShells records the shells of a row's agent process (from the process poller).
func (o *observedSessions) setShells(key string, s activity.Shells) {
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.rowJobs[key] == nil && s.Count == 0 {
		return
	}
	rj := o.rowJobsFor(key)
	rj.shells, rj.dirty = s, true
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
		// A conversation's jobs run while its row does (its process holds it, or held it
		// before a /clear): they go with the process.
		_, inRow := o.convRow[sj.conv]
		sj.live = inRow || o.rows == nil && o.rowStateOf(sj.conv) != nil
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
		switch {
		case !r.ok || j.job.Finished():
		case r.state == protocol.JobDone, r.state == protocol.JobFailed, r.state == protocol.JobKilled:
			j.finish(r.state, r.exit, now)
			p.sj.dirty = true
		}
	}
	o.mu.Unlock()

	// Sub-agents: poll each agent's SubagentReader outside the lock, apply under it.
	type subPoll struct {
		agent, sessionPath, sessionID string
		job                           protocol.BackgroundJob
		prevVersion                   int64
	}
	subPolls := make([]subPoll, len(looks))
	o.mu.Lock()
	for i, l := range looks {
		subPolls[i] = subPoll{
			agent:       l.sj.agent,
			sessionPath: paths[i],
			sessionID:   l.sj.conv,
			job:         l.j.job,
			prevVersion: l.j.version,
		}
	}
	o.mu.Unlock()
	results := make([]observe.SubagentSnap, len(looks))
	for i, sp := range subPolls {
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
			st := r.Status
			if st == "" {
				st = protocol.JobDone
			}
			j.finish(st, nil, now)
			l.sj.dirty = true
			continue
		}
		if r.Version != j.version && r.State != "" {
			j.version = r.Version
			if st := protocol.SubagentJobState(r.State); st != j.job.State || r.Label != j.job.Label {
				if st != j.job.State {
					j.job.Since = now
				}
				j.job.State, j.job.Label, l.sj.dirty = st, r.Label, true
			}
		}
	}
	// Drop finished jobs that lingered, and shell jobs no process ever matched.
	for conv, sj := range o.jobs {
		shells := o.rowJobs[o.rowKeyOf(conv)]
		keep := sj.order[:0]
		for _, id := range sj.order {
			j := sj.jobs[id]
			drop := j.job.Finished() && now.Sub(j.job.EndedAt) >= jobLinger
			if !drop && j.job.Kind == protocol.JobShell && !j.job.Finished() && now.Sub(j.job.StartedAt) >= jobOrphanAfter && !j.pollRunning &&
				shells != nil && shells.shells.Count > 0 && !shellMatched(shells.shells, j.job) {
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
	// One report per row: the jobs of all its conversations with its process's shells.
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
	var out []protocol.ExternalSessionJobs
	for key := range keys {
		rj := o.rowJobsFor(key)
		convs := o.rowConvs(key)
		dirty := rj.dirty
		var reported []protocol.BackgroundJob
		for i := len(convs) - 1; i >= 0; i-- { // oldest conversation first
			sj := o.jobs[convs[i]]
			if sj == nil {
				continue
			}
			dirty = dirty || sj.dirty
			sj.dirty = false
			for _, id := range sj.order {
				reported = append(reported, sj.jobs[id].job)
			}
		}
		rj.dirty = false
		if !dirty {
			continue
		}
		msg := rowReport(key, reported, rj.shells)
		if !sameExternalJobs(msg, rj.sent) {
			rj.sent = msg
			out = append(out, msg)
		}
		if _, live := o.out[key]; !live && len(reported) == 0 && rj.shells.Count == 0 {
			delete(o.rowJobs, key)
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

// rowKeyOf is the row conversation conv belongs to (conv itself when none).
func (o *observedSessions) rowKeyOf(conv string) string {
	if key, ok := o.convRow[conv]; ok {
		return key
	}
	return conv
}

// rowReport is a row's shells and jobs as sent to the hub.
func rowReport(key string, reported []protocol.BackgroundJob, shells activity.Shells) protocol.ExternalSessionJobs {
	jobs := activity.MergeJobs(reported, shells.List)
	if len(jobs) == 0 {
		jobs = nil
	}
	return protocol.ExternalSessionJobs{ExternalID: key, Shells: shells.Count, ShellsBusy: shells.Busy,
		ShellList: shells.List, Jobs: jobs}
}

// shellMatched reports whether a process of the row runs j's command.
func shellMatched(shells activity.Shells, j protocol.BackgroundJob) bool {
	for _, m := range activity.MergeJobs([]protocol.BackgroundJob{j}, shells.List) {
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

// hydrateJobs replays s from offset 0 (bounded by hydrateMaxChunks) to rebuild any
// background shells and sub-agents that were already running before syred restarted.
// Must be called without o.mu held.
func (o *observedSessions) hydrateJobs(ctx context.Context, s observe.Session) {
	src := o.source(s.Agent)
	if src == nil || s.Path == "" {
		return
	}
	var collected []protocol.AgentChatEvent
	var offset int64
	for range hydrateMaxChunks {
		if ctx.Err() != nil {
			break
		}
		evs, next, err := src.Read(ctx, s, offset)
		if err != nil || next <= offset {
			break
		}
		for _, ev := range evs {
			if ev.Kind == protocol.EventJob || ev.Kind == protocol.EventToolCall {
				collected = append(collected, ev)
			}
		}
		offset = next
		if s.Size > 0 && offset >= s.Size {
			break
		}
	}
	if len(collected) == 0 {
		return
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
}

// JobDetail reads one job's detail for MsgJobDetail.
func (o *observedSessions) JobDetail(ctx context.Context, req protocol.JobDetailRequest) protocol.JobDetail {
	res := protocol.JobDetail{JobID: req.JobID}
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
		if p := sj.jobs[req.JobID]; p != nil {
			j, found = *p, true
			j.agent = sj.agent
			sessionPath, sessionID = sj.path, sj.conv
			break
		}
	}
	if tracked && !found || o.rowJobs[req.ExternalID] != nil && !found {
		res.Reason = "Only the process is known for this shell: its output goes to the agent's terminal."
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
