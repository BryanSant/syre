package controller

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/BryanSant/syre/internal/controller/schedtest"
	"github.com/BryanSant/syre/internal/ids"
	"github.com/BryanSant/syre/internal/orchestrator"
	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/store"
	"github.com/BryanSant/syre/internal/worker/chat"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// The scheduling evaluation suite's fleet (SYR-5CG2N): a real hub (REST, WebSockets,
// per-chat MCP) on a SQLite file, synthetic machines with resource profiles whose runs
// a mock engine plays out, a clock the scenario sets, an orchestrator chat on its own
// machine with the scheduler skill installed, and a "user" who answers questions and
// decides overrides. Scenarios that need real repo state moved (OOM → migrate) add
// two real syreds with the mock chat engine (chatMigrateRig).

// evalProfile is a synthetic machine: what it reports and how runs behave on it.
type evalProfile struct {
	ID, Name string
	OS, Arch string
	RAMMB    uint64 // total memory (facts)
	FreeMB   uint64 // free memory now (metrics)
	Tools    map[string]string
	GPU      bool
	Agents   []string
	// Accounts are the agent accounts it reports; Quota is how many more runs each
	// account has before it hits its usage limit (-1 unlimited, the default 0 means
	// unlimited too unless Exhausted).
	Accounts []evalAccount
	Policy   *protocol.MachinePolicy
	// UserIdleS is how long since the user touched it (nil: nobody's desktop).
	UserIdleS *int64
	Checkouts []protocol.ReportedCheckout
}

type evalAccount struct {
	protocol.AgentAccount
	// RunsLeft before the account's usage limit (negative: unlimited).
	RunsLeft int
}

// evalRun is a run the mock engine played.
type evalRun struct {
	TaskID, Machine, Agent, Account, Prompt string
	Outcome                                 string // completed or the failure category
}

// evalEngine plays the runs dispatched to the synthetic machines: a run whose
// prompt says need_mb=N fails with oom on a machine with less memory, need_tool=X
// with missing_tool where X is not installed, and a run on an account with no runs
// left fails with usage_limit (and the machine reports the account exhausted, as
// syred's quota telemetry does). Everything else completes.
type evalEngine struct {
	mu   sync.Mutex
	runs []evalRun
}

func (e *evalEngine) record(r evalRun) {
	e.mu.Lock()
	e.runs = append(e.runs, r)
	e.mu.Unlock()
}

// Runs are the runs so far.
func (e *evalEngine) Runs() []evalRun {
	e.mu.Lock()
	defer e.mu.Unlock()
	return append([]evalRun(nil), e.runs...)
}

var (
	needMBRe   = regexp.MustCompile(`need_mb=(\d+)`)
	needToolRe = regexp.MustCompile(`need_tool=([\w.-]+)`)
)

// evalMachine is a connected synthetic machine.
type evalMachine struct {
	p  evalProfile
	fw *fakeWorker
	mu sync.Mutex
}

// evalFleet is the hub and its synthetic machines.
type evalFleet struct {
	*chatServer
	t        *testing.T
	dbPath   string
	engine   *evalEngine
	machines map[string]*evalMachine // by name
	now      time.Time
	clockMu  sync.Mutex
}

func newEvalFleet(t *testing.T, dbPath string) *evalFleet {
	t.Helper()
	if dbPath == "" {
		dbPath = filepath.Join(t.TempDir(), "hub.db")
	}
	f := &evalFleet{chatServer: newChatServerAt(t, dbPath), t: t, dbPath: dbPath, engine: &evalEngine{}, machines: map[string]*evalMachine{}}
	return f
}

// setClock sets the hub's clock (policy, directives, overrides) to now.
func (f *evalFleet) setClock(now time.Time) {
	f.clockMu.Lock()
	f.now = now
	f.clockMu.Unlock()
	f.h.setDirectiveClock(func() time.Time {
		f.clockMu.Lock()
		defer f.clockMu.Unlock()
		return f.now
	})
}

// advance moves the hub's clock on by d.
func (f *evalFleet) advance(d time.Duration) {
	f.clockMu.Lock()
	f.now = f.now.Add(d)
	f.clockMu.Unlock()
}

func (p evalProfile) accounts() []protocol.AgentAccount {
	out := make([]protocol.AgentAccount, 0, len(p.Accounts))
	for _, a := range p.Accounts {
		out = append(out, a.AgentAccount)
	}
	return out
}

// add connects a synthetic machine and starts its engine.
func (f *evalFleet) add(p evalProfile) *evalMachine {
	t := f.t
	t.Helper()
	if p.OS == "" {
		p.OS = "linux"
	}
	if p.Arch == "" {
		p.Arch = "amd64"
	}
	if len(p.Agents) == 0 {
		p.Agents = []string{"mock"}
	}
	if p.FreeMB == 0 {
		p.FreeMB = p.RAMMB * 3 / 4
	}
	info := testWorkerInfo(p.ID, p.Name)
	info.OS, info.Arch, info.Agents = p.OS, p.Arch, p.Agents
	facts := &protocol.MachineFacts{RAMTotalMB: p.RAMMB, CPUCores: 8, DiskFreeGB: 200, DiskTotalGB: 500, Tools: p.Tools, Checkouts: p.Checkouts}
	if p.GPU {
		facts.GPUs = []protocol.GPU{{Vendor: "nvidia", Model: "RTX 4090", VRAMMB: 24576}}
	}
	info.Facts = facts
	info = withChatAgents(info, p.accounts()...) // as syred, which has a chat engine for them
	addAccountSubscriptions(t, f.h, p.accounts()...)
	fw := f.connectWorker(t, info, nil, p.ID)
	m := &evalMachine{p: p, fw: fw}
	if len(p.Accounts) > 0 {
		reportKept(t, f.h, fw, p.ID, p.accounts()...)
	}
	f.setMetrics(m)
	if p.Policy != nil {
		setPolicy(t, f.chatServer, p.ID, *p.Policy)
	}
	f.machines[p.Name] = m
	go f.play(m)
	return m
}

func (f *evalFleet) setMetrics(m *evalMachine) {
	m.mu.Lock()
	p := m.p
	m.mu.Unlock()
	met := &protocol.WorkerMetrics{MemTotalMB: p.RAMMB, MemUsedMB: p.RAMMB - p.FreeMB, LoadAvg: 0.5}
	if p.UserIdleS != nil {
		idle := *p.UserIdleS
		met.Load = &protocol.MachineLoad{At: time.Now(), UserIdleS: &idle, UserIdleSource: protocol.IdleLogind}
	}
	f.h.mu.Lock()
	f.h.workerMetrics[p.ID] = met
	f.h.mu.Unlock()
}

// setUserIdle says how long the user of m has been away.
func (f *evalFleet) setUserIdle(m *evalMachine, s int64) {
	m.mu.Lock()
	m.p.UserIdleS = &s
	m.mu.Unlock()
	f.setMetrics(m)
}

// play is m's mock engine: it answers task.start with the run's outcome.
func (f *evalFleet) play(m *evalMachine) {
	// Work for a chat-capable account runs as an agent chat (agent.chat.open, then its
	// prompt); other work as a task (task.start), as syred runs them.
	opens := map[string]protocol.AgentChatOpen{}
	for {
		select {
		case <-m.fw.ctx.Done():
			return
		case env := <-m.fw.frames:
			switch env.Type {
			case protocol.MsgTaskStart:
				if p, err := protocol.DecodePayload[protocol.TaskStartPayload](env); err == nil {
					f.run(m, p)
				}
			case protocol.MsgAgentChatOpen:
				if o, err := protocol.DecodePayload[protocol.AgentChatOpen](env); err == nil {
					opens[o.ChatID] = o
				}
			case protocol.MsgAgentChatPrompt:
				p, err := protocol.DecodePayload[protocol.AgentChatPrompt](env)
				if o, ok := opens[p.ChatID]; err == nil && ok {
					f.runChat(m, o, p)
				}
			}
		}
	}
}

// playRun runs work on m: what it ends with and on which account. Accounts' quota
// telemetry goes to the hub before the run's end, as it does live.
func (f *evalFleet) playRun(m *evalMachine, taskID, agent, account, prompt string) (outcome, acct string) {
	m.mu.Lock()
	prof := m.p
	outcome = "completed"
	idx := -1
	for i, a := range prof.Accounts {
		if strings.EqualFold(a.Agent, agent) && (account == "" && a.IsDefault || a.ID == account) {
			idx = i
		}
	}
	if idx >= 0 {
		account = prof.Accounts[idx].ID
	}
	if mm := needMBRe.FindStringSubmatch(prompt); mm != nil {
		if need, _ := strconv.ParseUint(mm[1], 10, 64); need > prof.RAMMB {
			outcome = string(protocol.ErrKindOOM)
		}
	}
	if mm := needToolRe.FindStringSubmatch(prompt); outcome == "completed" && mm != nil {
		if _, ok := prof.Tools[mm[1]]; !ok {
			outcome = string(protocol.ErrKindMissingTool)
		}
	}
	exhausted := false
	if outcome == "completed" && idx >= 0 {
		a := &m.p.Accounts[idx]
		switch {
		case a.RunsLeft == 0:
			outcome, exhausted = string(protocol.ErrKindUsageLimit), true
			resets := time.Now().Add(3 * time.Hour).UTC()
			a.Usage = []protocol.AgentRateLimit{{Window: "five_hour", UsedPercent: 100, State: "exhausted", ResetsAt: &resets}}
		case a.RunsLeft > 0:
			a.RunsLeft--
		}
	}
	accts := m.p.accounts()
	m.mu.Unlock()

	f.engine.record(evalRun{TaskID: taskID, Machine: prof.Name, Agent: agent, Account: account, Prompt: prompt, Outcome: outcome})
	if exhausted { // the quota telemetry comes in before the run's end
		m.fw.send(protocol.MsgAgentCapabilities, protocol.AgentCapabilitiesReport{Accounts: accts})
	}
	return outcome, account
}

// runChat plays an agent chat's turn: the turn ends with the run's digest, or with the
// error that classifies its failure.
func (f *evalFleet) runChat(m *evalMachine, o protocol.AgentChatOpen, p protocol.AgentChatPrompt) {
	taskID := ""
	if cs, err := f.st.GetChatSession(context.Background(), o.ChatID); err == nil {
		taskID = cs.TaskID
	}
	outcome, _ := f.playRun(m, taskID, o.Agent, o.AccountID, p.Text)
	if outcome != "completed" {
		m.fw.send(protocol.MsgAgentChatEvent, protocol.AgentChatEvent{ChatID: o.ChatID, Seq: 1, TurnID: p.TurnID, Kind: protocol.EventError,
			Error: &protocol.AgentChatError{Kind: protocol.ErrorKind(outcome), Message: "failed: " + outcome}})
		return
	}
	m.mu.Lock()
	name := m.p.Name
	m.mu.Unlock()
	m.fw.send(protocol.MsgAgentChatEvent, protocol.AgentChatEvent{ChatID: o.ChatID, Seq: 1, TurnID: p.TurnID, Kind: protocol.EventTurnEnd, StopReason: "end_turn",
		Text: "done", Digest: &protocol.RunDigest{Status: store.AttemptCompleted, Machine: name, Agent: o.Agent, DurationS: 30, Summary: "done", PeakRSSMB: 512}})
}

func (f *evalFleet) run(m *evalMachine, p protocol.TaskStartPayload) {
	m.fw.send(protocol.MsgTaskStatus, protocol.TaskStatusPayload{TaskID: p.TaskID, Status: protocol.TaskStatusRunning, EffectiveDir: p.Workdir})
	outcome, _ := f.playRun(m, p.TaskID, p.Agent, p.AccountID, p.Prompt)
	m.mu.Lock()
	prof := m.p
	m.mu.Unlock()
	code := 0
	dig := &protocol.RunDigest{Status: store.AttemptCompleted, Machine: prof.Name, Agent: p.Agent, DurationS: 30, Summary: "done", PeakRSSMB: 512}
	status := protocol.TaskStatusCompleted
	if outcome != "completed" {
		code = 1
		status = protocol.TaskStatusFailed
		dig.Status, dig.Summary = store.AttemptFailed, "failed: "+outcome
		dig.Failure = &protocol.DigestFailure{Category: protocol.ErrorKind(outcome)}
	}
	m.fw.send(protocol.MsgTaskStatus, protocol.TaskStatusPayload{TaskID: p.TaskID, Status: status, ExitCode: &code, Summary: dig.Summary, Digest: dig})
}

// waitTask waits until the task ends and returns it.
func (f *evalFleet) waitTask(ref string, d time.Duration) (store.Task, error) {
	ctx := context.Background()
	deadline := time.Now().Add(d)
	var tk store.Task
	for time.Now().Before(deadline) {
		id := ids.Resolve(ctx, f.st, ids.Task, ref)
		if id == "" {
			id = ref
		}
		var err error
		tk, err = f.st.GetTask(ctx, id)
		if err == nil && protocol.IsTerminalTaskStatus(tk.Status) {
			return tk, nil
		}
		time.Sleep(20 * time.Millisecond)
	}
	return tk, errors.New("task " + ref + " did not end: " + string(tk.Status))
}

// --- the orchestrator ---------------------------------------------------------------

// evalOrchestrator is an orchestrator chat on its own machine: its relayed MCP server, the
// scheduler skill installed from its agent.chat.open as syred installs it, and the
// user who answers its questions.
type evalOrchestrator struct {
	Chat      store.ChatSession
	Open      protocol.AgentChatOpen
	PluginDir string // syred's plugin folder the skill was installed into
	SkillPath string
	SkillMD   string // the installed SKILL.md, as the agent reads it
	MCPURL    string
	Token     string
	Session   *mcp.ClientSession
	Rec       *schedtest.Recorder
	Questions []string // what the orchestrator asked the user
	qmu       sync.Mutex
}

// mcpTools adapts an MCP client session to schedtest.Tools.
type mcpTools struct{ s *mcp.ClientSession }

func (m mcpTools) Call(ctx context.Context, name string, args map[string]any) (string, error) {
	res, err := m.s.CallTool(ctx, &mcp.CallToolParams{Name: name, Arguments: args})
	if err != nil {
		return "", err
	}
	text := toolText(res)
	if res.IsError {
		return text, &schedtest.ToolError{Text: text}
	}
	return text, nil
}

// orchestratorHost connects the machine orchestrator chats run on (once), with a policy
// that keeps tasks off it. Subscriptions are the fleet's, not a machine's: the
// orchestrator uses the scenario's claude subscriptions when it has any, so the host
// adds its own ("cmdr-claude") only to a fleet without one.
func (f *evalFleet) orchestratorHost() *fakeWorker {
	f.t.Helper()
	if m, ok := f.machines["cmdr"]; ok {
		return m.fw
	}
	info := testWorkerInfo("w-cmdr", "cmdr")
	info.Agents = []string{"claude"}
	info.ChatAgents = []string{"claude"} // as syred, which has a chat engine for claude
	own := []protocol.AgentAccount{claudeAccount("cmdr-claude", true)}
	if ps, err := f.st.ListSubscriptions(context.Background(), store.SubscriptionFilter{Provider: "claude"}); err != nil || len(ps) > 0 {
		own = nil
	}
	addAccountSubscriptions(f.t, f.h, own...)
	fw := f.connectWorker(f.t, info, nil, "w-cmdr")
	reportKept(f.t, f.h, fw, "w-cmdr", own...)
	setPolicy(f.t, f.chatServer, "w-cmdr", protocol.MachinePolicy{AllowedWork: []string{protocol.WorkChat}})
	f.machines["cmdr"] = &evalMachine{p: evalProfile{ID: "w-cmdr", Name: "cmdr"}, fw: fw}
	return fw
}

// newOrchestrator opens a fresh orchestrator chat (fleet tools on, a claude account, so it
// gets the scheduler skill), installs the skill the open carried into a syred plugin
// folder, and connects to the chat's MCP server through the machine's relay. A new
// orchestrator shares nothing with an earlier one: a fresh orchestrator context.
func (f *evalFleet) newOrchestrator() *evalOrchestrator {
	t := f.t
	t.Helper()
	w := f.orchestratorHost()
	b := f.dialBrowser(t)
	session, open, _ := openChat(t, f.chatServer, w, b, map[string]any{"fleet_tools": true, "worker_id": "w-cmdr", "title": "eval orchestrator"})
	c := &evalOrchestrator{Chat: session, Open: open}
	state := t.TempDir()
	c.PluginDir = chat.SkillPluginDir(state)
	if _, err := chat.InstallSkills(c.PluginDir, t.TempDir(), open.Agent, open.Skills); err != nil {
		t.Fatal(err)
	}
	c.SkillPath = filepath.Join(c.PluginDir, "skills", orchestrator.SchedulerSkillName, "SKILL.md")
	if raw, err := os.ReadFile(c.SkillPath); err == nil {
		c.SkillMD = string(raw)
	}
	c.MCPURL = w.mcpURL(open.MCPServers[0])
	c.Token = strings.TrimPrefix(open.MCPServers[0].Headers["Authorization"], "Bearer ")
	sess, err := connectChatMCP(t, c.MCPURL, c.Token)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = sess.Close() })
	c.Session = sess
	c.Rec = &schedtest.Recorder{Tools: mcpTools{sess}}
	go c.answerQuestions(b)
	return c
}

// answerQuestions is the user: it answers each question the orchestrator asks with its
// first option, and remembers the question.
func (c *evalOrchestrator) answerQuestions(b *fakeWorker) {
	for {
		select {
		case <-b.ctx.Done():
			return
		case env := <-b.frames:
			if env.Type != protocol.MsgAgentChatEvent {
				continue
			}
			ev, err := protocol.DecodePayload[protocol.AgentChatEvent](env)
			if err != nil || ev.Kind != protocol.EventElicitation || ev.Elicitation == nil || ev.ChatID != c.Chat.ID {
				continue
			}
			c.qmu.Lock()
			c.Questions = append(c.Questions, ev.Elicitation.Title)
			c.qmu.Unlock()
			req := chatRespondRequest{SessionID: c.Chat.ID, ElicitationID: ev.Elicitation.ID}
			if len(ev.Elicitation.Options) > 0 {
				req.OptionID = ev.Elicitation.Options[0].ID
			}
			b.send(msgChatRespond, req)
		}
	}
}

func (c *evalOrchestrator) asked() []string {
	c.qmu.Lock()
	defer c.qmu.Unlock()
	return append([]string(nil), c.Questions...)
}
