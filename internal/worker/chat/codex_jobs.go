package chat

import (
	"encoding/json/jsontext"
	"path"
	"sort"
	"strings"

	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/textutil"
)

// Background jobs and sub-agents of codex chats (SYR-GHNQ5).
//
// Shells: codex runs commands through unified exec. A commandExecution item with a
// processId (source unifiedExecStartup) starts when exec_command does and completes when
// the command ends, which may be long after exec_command returned with the process's
// id. app-server does not say when the call returned, but it shows when the model moved
// on: another item starts, the model streams text or thought, it polls the process
// (item/commandExecution/terminalInteraction), or the turn ends with the command still
// running. From then the command is a background shell job (EventJob: ToolCallID the
// item, TaskID the process, Command), finished by its item's completion (done, failed
// with a non-zero exit code, killed without one) or by app-server's exit (killed).
//
// Sub-agents: spawn_agent reports a subAgentActivity item "started" (id: the spawn
// call, agentThreadId: the sub-agent's thread, agentPath: /root/<task name>) and the
// sub-agent's end a "completed" one; they become EventSubagent (running in the
// background, titled by the task name, done). The sub-agent's own thread streams its
// notifications on the same connection: they carry its threadId and are shown as the
// sub-agent's (ParentToolCallID the spawn call), never as the chat's own turn.

// codexExec is one running unified exec command.
type codexExec struct {
	seq       int
	processID string
	command   string
	turn      string // the syre turn it started in
	job       bool   // reported as a background job
}

const codexSubsMax = 256

func codexTurnID(t *codexTurn) string {
	if t == nil {
		return ""
	}
	return t.id
}

// codexThreadOf is a notification's threadId, "" when it has none.
func codexThreadOf(params jsontext.Value) string {
	var n struct {
		ThreadID string `json:"threadId"`
	}
	_ = unmarshal(params, &n)
	return n.ThreadID
}

// childThread reports whether thread is another thread than the chat's (a sub-agent's).
func (s *codexSession) childThread(thread string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return thread != "" && s.threadID != "" && thread != s.threadID
}

// itemJobs folds an item into the jobs and sub-agents. It reports whether the item
// belongs in the current turn's transcript (a command that started in an earlier turn
// does not).
func (s *codexSession) itemJobs(t *codexTurn, it codexItem, completed bool) bool {
	tid := codexTurnID(t)
	if !completed {
		s.mu.Lock()
		_, known := s.execs[it.ID]
		s.mu.Unlock()
		if !known && it.Type != "userMessage" {
			s.backgroundExecs(tid, "", "") // something else starts: the model moved on
		}
	}
	switch it.Type {
	case "commandExecution":
		return s.execItem(t, it, completed)
	case "subAgentActivity":
		if completed {
			s.subagentActivity(tid, it)
		}
	case "collabAgentToolCall":
		if completed {
			s.collabCall(tid, it)
		}
	}
	return true
}

// execItem tracks a unified exec command and ends its job.
func (s *codexSession) execItem(t *codexTurn, it codexItem, completed bool) bool {
	if it.ProcessID == nil || *it.ProcessID == "" || it.Source != "unifiedExecStartup" {
		return true
	}
	tid := codexTurnID(t)
	s.mu.Lock()
	if s.execs == nil {
		s.execs = map[string]*codexExec{}
	}
	e := s.execs[it.ID]
	if !completed {
		if e == nil && len(s.execs) < protocol.MaxNodes*4 {
			cmd := it.Command
			if len(it.CommandActions) == 1 && it.CommandActions[0].Command != "" {
				cmd = it.CommandActions[0].Command
			}
			seq := 0
			for _, o := range s.execs {
				seq = max(seq, o.seq+1)
			}
			s.execs[it.ID] = &codexExec{seq: seq, processID: *it.ProcessID, command: cmd, turn: tid}
		}
		s.mu.Unlock()
		return true
	}
	delete(s.execs, it.ID)
	s.mu.Unlock()
	if e == nil {
		return true
	}
	if e.job {
		st := protocol.JobKilled
		switch {
		case it.ExitCode != nil && *it.ExitCode == 0:
			st = protocol.JobDone
		case it.ExitCode != nil:
			st = protocol.JobFailed
		case it.Status == "completed":
			st = protocol.JobDone
		}
		s.emit(protocol.AgentChatEvent{Kind: protocol.EventJob, TurnID: tid, Job: &protocol.AgentJob{
			ToolCallID: it.ID, TaskID: e.processID, Status: st, ExitCode: it.ExitCode}})
	}
	return t != nil && e.turn == t.id
}

// backgroundExecs makes the running commands background jobs: the one of itemID or
// processID, or all when both are "".
func (s *codexSession) backgroundExecs(tid, itemID, processID string) {
	s.mu.Lock()
	type started struct {
		seq int
		job *protocol.AgentJob
	}
	var jobs []started
	for id, e := range s.execs {
		if e.job || (itemID != "" || processID != "") && id != itemID && e.processID != processID {
			continue
		}
		e.job = true
		jobs = append(jobs, started{e.seq, &protocol.AgentJob{ToolCallID: id, TaskID: e.processID, Kind: protocol.JobShell,
			Command: textutil.EllipsizeBytes(ccRedact(e.command, s.acct.Env), 2000), Background: true, Status: protocol.JobRunning}})
	}
	s.mu.Unlock()
	sort.Slice(jobs, func(i, j int) bool { return jobs[i].seq < jobs[j].seq })
	for _, j := range jobs {
		s.emit(protocol.AgentChatEvent{Kind: protocol.EventJob, TurnID: tid, Job: j.job})
	}
}

// endTurnExecs is the end of turn t: its commands still running go on in the
// background, and their tool cards say so.
func (s *codexSession) endTurnExecs(t *codexTurn) {
	s.backgroundExecs(t.id, "", "")
	s.mu.Lock()
	var cards []*protocol.AgentToolCall
	for id, e := range s.execs {
		if e.turn != t.id {
			continue
		}
		tc := &protocol.AgentToolCall{ID: id, Name: "exec", Kind: protocol.ToolExecute, Title: "Run: " + textutil.EllipsizeBytes(strings.TrimSpace(e.command), 200)}
		if prev := t.items[id]; prev != nil {
			cp := *prev
			tc = &cp
		}
		tc.Status, tc.Output = "completed", "Still running in the background"
		cards = append(cards, tc)
	}
	s.mu.Unlock()
	sort.Slice(cards, func(i, j int) bool { return cards[i].ID < cards[j].ID })
	for _, tc := range cards {
		s.emit(protocol.AgentChatEvent{Kind: protocol.EventToolCall, TurnID: t.id, ToolCall: tc})
	}
}

// codexOrphans are the commands and sub-agents of an app-server that is gone: they died
// with it.
type codexOrphans struct {
	jobs []*protocol.AgentJob
	subs []string // spawn call ids
}

// takeOrphansLocked hands over the running commands and sub-agents of the process being
// dropped. Every path that drops a process (an exit, or a kill of Syre's) takes them, so
// none stays "running". Caller holds s.mu.
func (s *codexSession) takeOrphansLocked() codexOrphans {
	var o codexOrphans
	for id, e := range s.execs {
		if e.job {
			o.jobs = append(o.jobs, &protocol.AgentJob{ToolCallID: id, TaskID: e.processID, Status: protocol.JobKilled})
		}
	}
	for thread, id := range s.subs {
		if !s.subsDone[thread] {
			o.subs = append(o.subs, id)
		}
	}
	s.execs, s.subs, s.subsDone = nil, nil, nil
	sort.Slice(o.jobs, func(i, j int) bool { return o.jobs[i].ToolCallID < o.jobs[j].ToolCallID })
	sort.Strings(o.subs)
	return o
}

// endOrphans reports the end of the orphans' commands and sub-agents.
func (s *codexSession) endOrphans(o codexOrphans) {
	for _, j := range o.jobs {
		s.emit(protocol.AgentChatEvent{Kind: protocol.EventJob, Job: j})
	}
	for _, id := range o.subs {
		s.emit(protocol.AgentChatEvent{Kind: protocol.EventSubagent, Subagent: &protocol.AgentSubagent{ID: id, Status: protocol.SubagentDone}})
	}
}

// startSub records a sub-agent thread started by call id (s.mu held); false when known.
func (s *codexSession) startSub(thread, id string) bool {
	if s.subs == nil || len(s.subs) >= codexSubsMax {
		s.subs, s.subsDone = map[string]string{}, map[string]bool{}
	}
	if s.subs[thread] != "" && !s.subsDone[thread] {
		return false
	}
	s.subs[thread] = id
	delete(s.subsDone, thread)
	return true
}

// endSub marks a sub-agent thread finished (s.mu held); its call id, "" when unknown or
// already finished.
func (s *codexSession) endSub(thread string) string {
	id := s.subs[thread]
	if id == "" || s.subsDone[thread] {
		return ""
	}
	s.subsDone[thread] = true
	return id
}

// subagentActivity folds a subAgentActivity item.
func (s *codexSession) subagentActivity(tid string, it codexItem) {
	if it.AgentThreadID == "" {
		return
	}
	var sa *protocol.AgentSubagent
	s.mu.Lock()
	switch it.Kind {
	case "started":
		if it.ID != "" && s.startSub(it.AgentThreadID, it.ID) {
			sa = &protocol.AgentSubagent{ID: it.ID, Title: codexAgentName(it.AgentPath), TaskID: it.AgentThreadID, Status: protocol.SubagentRunning, Background: true}
		}
	case "interacted":
		// A new message: a finished sub-agent works again.
		if id := s.subs[it.AgentThreadID]; id != "" {
			delete(s.subsDone, it.AgentThreadID)
			sa = &protocol.AgentSubagent{ID: id, Status: protocol.SubagentRunning, Background: true}
		}
	case "completed", "interrupted":
		if id := s.endSub(it.AgentThreadID); id != "" {
			sa = &protocol.AgentSubagent{ID: id, Status: protocol.SubagentDone}
		}
	}
	s.mu.Unlock()
	if sa != nil {
		s.emit(protocol.AgentChatEvent{Kind: protocol.EventSubagent, TurnID: tid, Subagent: sa})
	}
}

// collabCall folds a collabAgentToolCall item: a spawnAgent's new sub-agents, the
// sub-agents its states say ended.
func (s *codexSession) collabCall(tid string, it codexItem) {
	var evs []*protocol.AgentSubagent
	s.mu.Lock()
	if it.Tool == "spawnAgent" && it.Status == "completed" {
		title := "Sub-agent"
		if it.Prompt != nil {
			if p := textutil.EllipsizeBytes(strings.Join(strings.Fields(*it.Prompt), " "), 80); p != "" {
				title = p
			}
		}
		for _, thread := range it.ReceiverThreadIDs {
			if s.subs[thread] == "" && s.startSub(thread, it.ID) {
				evs = append(evs, &protocol.AgentSubagent{ID: it.ID, Title: title, TaskID: thread, Status: protocol.SubagentRunning, Background: true})
				break // one card per spawn call
			}
		}
	}
	threads := make([]string, 0, len(it.AgentsStates))
	for thread := range it.AgentsStates {
		threads = append(threads, thread)
	}
	sort.Strings(threads)
	for _, thread := range threads {
		switch it.AgentsStates[thread].Status {
		case "completed", "errored", "shutdown", "notFound", "interrupted":
			if id := s.endSub(thread); id != "" {
				evs = append(evs, &protocol.AgentSubagent{ID: id, Status: protocol.SubagentDone})
			}
		}
	}
	s.mu.Unlock()
	for _, sa := range evs {
		s.emit(protocol.AgentChatEvent{Kind: protocol.EventSubagent, TurnID: tid, Subagent: sa})
	}
}

// subOf is the spawn call of a sub-agent thread, "" for another thread.
func (s *codexSession) subOf(thread string) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.subs[thread]
}

// onChildNotify shows a sub-agent thread's notification as the sub-agent's: its tool
// calls and messages during the turn, what it does after it (Label).
func (s *codexSession) onChildNotify(t *codexTurn, thread, method string, params jsontext.Value) {
	parent := s.subOf(thread)
	if parent == "" {
		return
	}
	switch method {
	case "item/started", "item/completed":
		var n struct {
			Item codexItem `json:"item"`
		}
		if unmarshal(params, &n) != nil {
			return
		}
		it, completed := n.Item, method == "item/completed"
		if it.Type == "agentMessage" {
			if completed && it.Text != "" && t != nil {
				s.emit(protocol.AgentChatEvent{Kind: protocol.EventMessage, TurnID: t.id, MessageID: it.ID, ParentToolCallID: parent, Text: it.Text})
			}
			return
		}
		tc := codexToolCall(it)
		if tc == nil {
			return
		}
		if t == nil {
			if !completed {
				s.emit(protocol.AgentChatEvent{Kind: protocol.EventSubagent, Subagent: &protocol.AgentSubagent{ID: parent,
					Status: protocol.SubagentRunning, Background: true, Label: tc.Title}})
			}
			return
		}
		if tc.Output != "" {
			tc.Output = textutil.EllipsizeBytes(ccRedact(tc.Output, s.acct.Env), claudeOutputMax)
		}
		s.emit(protocol.AgentChatEvent{Kind: protocol.EventToolCall, TurnID: t.id, ParentToolCallID: parent, ToolCall: tc})
	case "item/agentMessage/delta", "item/reasoning/summaryTextDelta", "item/reasoning/textDelta":
		var n struct {
			ItemID string `json:"itemId"`
			Delta  string `json:"delta"`
		}
		if t == nil || unmarshal(params, &n) != nil || n.Delta == "" {
			return
		}
		kind := protocol.EventThoughtDelta
		if method == "item/agentMessage/delta" {
			kind = protocol.EventMessageDelta
		}
		s.emit(protocol.AgentChatEvent{Kind: kind, TurnID: t.id, MessageID: n.ItemID, ParentToolCallID: parent, Text: n.Delta})
	}
}

// codexAgentName is a sub-agent's task name from its path (/root/fix_tests → fix_tests).
func codexAgentName(p string) string {
	if p == "" || p == "/" {
		return "Sub-agent"
	}
	return path.Base(p)
}

// codexCollabTitle is a collaboration tool call's card title.
func codexCollabTitle(it codexItem) string {
	switch it.Tool {
	case "spawnAgent":
		return "Start a sub-agent"
	case "wait":
		return "Wait for sub-agents"
	case "closeAgent":
		return "Close a sub-agent"
	case "sendInput", "sendMessage", "followupTask":
		return "Message a sub-agent"
	case "resumeAgent":
		return "Resume a sub-agent"
	case "interruptAgent":
		return "Interrupt a sub-agent"
	case "listAgents":
		return "List sub-agents"
	}
	return "Sub-agent"
}
