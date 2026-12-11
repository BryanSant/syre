package chat

import (
	"context"
	"encoding/json/jsontext"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/BryanSant/syre/internal/protocol"
)

const codexAccountOK = `{"account":{"type":"chatgpt","email":"user@example.com","planType":"pro","workspaceName":null},"userId":null,"requiresOpenaiAuth":true}`

const codexRateLimitsOK = `{"ordinaryUsageAllowed":true,"rateLimits":{"limitId":"codex","limitName":null,"normalModelSlug":null,"primary":{"usedPercent":25,"windowDurationMins":300,"resetsAt":1795440000},"secondary":{"usedPercent":81,"windowDurationMins":10080,"resetsAt":1795900000},"credits":null,"individualLimit":null,"spendControlReached":null,"planType":"pro","rateLimitReachedType":null},"rateLimitsByLimitId":null,"rateLimitResetCredits":null,"accountId":null,"rateLimitUpsell":null}`

type fakeCodex struct {
	t        *testing.T
	loggedIn bool
	// onTurn runs after turn/start is answered.
	onTurn func(p *ccFakeProc, n int)
	mu     sync.Mutex
	calls  []map[string]any
	turns  int
	// responses to server requests, by id
	responses chan map[string]any
	forks     int
	// resumeError, when set, is codex's answer to thread/resume.
	resumeError map[string]any
}

func (f *fakeCodex) fixture(name string) jsontext.Value {
	b, err := os.ReadFile("testdata/codex/" + name)
	if err != nil {
		f.t.Fatal(err)
	}
	return b
}

func (f *fakeCodex) handler(p *ccFakeProc, msg map[string]any) {
	method, _ := msg["method"].(string)
	id, hasID := msg["id"]
	if method == "" && hasID {
		f.responses <- msg
		return
	}
	if !hasID {
		return // notification (initialized)
	}
	f.mu.Lock()
	f.calls = append(f.calls, msg)
	f.mu.Unlock()
	reply := func(result any) { p.send(map[string]any{"id": id, "result": result}) }
	switch method {
	case "initialize":
		reply(f.fixture("initialize_result.json"))
	case "account/read":
		if f.loggedIn {
			reply(jsontext.Value(codexAccountOK))
		} else {
			reply(f.fixture("account_read_logged_out.json"))
		}
	case "model/list":
		reply(f.fixture("model_list.json"))
	case "account/rateLimits/read":
		if f.loggedIn {
			reply(jsontext.Value(codexRateLimitsOK))
		} else {
			p.send(map[string]any{"id": id, "error": f.fixture("rate_limits_logged_out_error.json")})
		}
	case "thread/fork":
		f.mu.Lock()
		f.forks++
		n := f.forks
		f.mu.Unlock()
		reply(map[string]any{"thread": map[string]any{"id": "fork_" + string(rune('0'+n))}, "model": "gpt-6.2-sol"})
	case "thread/archive":
		reply(map[string]any{})
	case "thread/start", "thread/resume":
		if method == "thread/resume" && f.resumeError != nil {
			p.send(map[string]any{"id": id, "error": f.resumeError})
			return
		}
		tid := "thr_1"
		if params, _ := msg["params"].(map[string]any); params["threadId"] != nil {
			tid = params["threadId"].(string)
		}
		reply(map[string]any{"thread": map[string]any{"id": tid}, "model": "gpt-6.2-sol", "reasoningEffort": "low"})
	case "turn/start":
		f.mu.Lock()
		f.turns++
		n := f.turns
		f.mu.Unlock()
		reply(map[string]any{"turn": map[string]any{"id": "turn_1", "items": []any{}, "status": "inProgress"}})
		if f.onTurn != nil {
			go f.onTurn(p, n)
		}
	case "turn/steer":
		// codex takes the steer in at its next model request: its userMessage item.
		params, _ := msg["params"].(map[string]any)
		reply(map[string]any{"turnId": params["expectedTurnId"]})
		p.send(map[string]any{"method": "item/started", "params": map[string]any{"threadId": "thr_1", "turnId": "turn_1",
			"item": map[string]any{"type": "userMessage", "id": "u1", "clientId": params["clientUserMessageId"], "content": []any{}}}})
	case "turn/interrupt":
		reply(map[string]any{})
		p.send(`{"method":"turn/completed","params":{"threadId":"thr_1","turn":{"id":"turn_1","items":[],"status":"interrupted","error":null}}}`)
	default:
		p.send(map[string]any{"id": id, "error": map[string]any{"code": -32601, "message": "nope"}})
	}
}

func (f *fakeCodex) lastCall(method string) map[string]any {
	f.mu.Lock()
	defer f.mu.Unlock()
	for i := len(f.calls) - 1; i >= 0; i-- {
		if f.calls[i]["method"] == method {
			return f.calls[i]
		}
	}
	return nil
}

func newTestCodex(t *testing.T, loggedIn bool) (*codexEngine, *fakeCodex, *ccFakeLauncher) {
	t.Helper()
	f := &fakeCodex{t: t, loggedIn: loggedIn, responses: make(chan map[string]any, 8)}
	l := &ccFakeLauncher{handler: f.handler}
	e := newCodexEngine()
	e.launch = l.launch
	status := struct {
		out  string
		code int
	}{"Not logged in", 1}
	if loggedIn {
		status.out, status.code = "Logged in using ChatGPT", 0
	}
	e.run = fakeRunner(map[string]struct {
		out  string
		code int
	}{"login status": status, "--version": {"codex-cli 0.171.0\n", 0}})
	e.probeDir = t.TempDir()
	e.cancelGrace = 2 * time.Second
	return e, f, l
}

func TestCodexProbeLoggedOut(t *testing.T) {
	e, _, _ := newTestCodex(t, false)
	a := e.Probe(context.Background(), Account{ID: "codex", Env: map[string]string{"CODEX_HOME": "/h/.codex"}})
	if a.Version != "0.171.0" || a.Auth.State != protocol.AuthLoggedOut {
		t.Fatalf("auth = %+v", a.Auth)
	}
	if a.ModelsSource != "discovered" || a.DefaultModel != "gpt-6.2-sol" || len(a.Models) < 5 {
		t.Fatalf("models = %s %s %d", a.ModelsSource, a.DefaultModel, len(a.Models))
	}
	for _, m := range a.Models {
		if strings.Contains(m.ID, "daybreak") || m.ID == "codex-auto-review" {
			t.Fatalf("hidden model listed: %s", m.ID)
		}
	}
	if len(a.Models[0].Efforts) == 0 || a.Models[0].DefaultEffort == "" {
		t.Fatalf("efforts = %+v", a.Models[0])
	}
	if len(a.Usage) != 0 || a.UsageNote == "" || len(a.Approvals) != 4 || a.DefaultApproval != "auto" {
		t.Fatalf("usage/approvals = %+v %q %+v", a.Usage, a.UsageNote, a.Approvals)
	}
	prevRisk := -1
	for _, m := range a.Approvals {
		if m.Risk <= prevRisk {
			t.Fatalf("approval modes not risk-ordered: %+v", a.Approvals)
		}
		prevRisk = m.Risk
	}
}

func TestCodexProbeLoggedIn(t *testing.T) {
	e, _, _ := newTestCodex(t, true)
	a := e.Probe(context.Background(), Account{ID: "codex"})
	if a.Auth.State != protocol.AuthOK || a.Auth.Method != "oauth" || a.Plan != "pro" {
		t.Fatalf("account = %+v", a)
	}
	if len(a.Usage) != 2 || a.Usage[0].Window != "five_hour" || a.Usage[0].UsedPercent != 25 || a.Usage[1].Window != "seven_day" || a.Usage[1].State != "warning" || a.Usage[1].ResetsAt == nil {
		t.Fatalf("usage = %+v", a.Usage)
	}
}

func TestCodexOpenLoggedOutFailsFast(t *testing.T) {
	e, _, l := newTestCodex(t, false)
	rec := newCCRecorder()
	if _, err := e.Open(context.Background(), Account{ID: "codex"}, protocol.AgentChatOpen{}, rec.emit); err == nil {
		t.Fatal("Open succeeded while logged out")
	}
	ev, _ := rec.wait(t, isKind(protocol.EventError))
	if ev.Error.Kind != protocol.ErrKindAuth {
		t.Fatalf("error = %+v", ev.Error)
	}
	if l.count() != 0 {
		t.Fatal("app-server launched although logged out")
	}
}

func TestCodexOpenAccountNullFailsFast(t *testing.T) {
	e, f, l := newTestCodex(t, true)
	f.loggedIn = false // login status says yes, account/read says no
	rec := newCCRecorder()
	if _, err := e.Open(context.Background(), Account{ID: "codex"}, protocol.AgentChatOpen{}, rec.emit); err == nil {
		t.Fatal("Open succeeded with account null")
	}
	ev, _ := rec.wait(t, isKind(protocol.EventError))
	if ev.Error.Kind != protocol.ErrKindAuth {
		t.Fatalf("error = %+v", ev.Error)
	}
	if f.lastCall("thread/start") != nil {
		t.Fatal("thread started without an account")
	}
	if _, stderr := l.last().Wait(); stderr != "" {
		t.Fatal("unexpected stderr")
	}
}

func openCodex(t *testing.T, e *codexEngine, opts protocol.AgentChatOpen) (Session, *ccRecorder) {
	t.Helper()
	rec := newCCRecorder()
	s, err := e.Open(context.Background(), Account{ID: "codex", Label: "Codex"}, opts, rec.emit)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	ready, _ := rec.wait(t, isKind(protocol.EventSessionReady))
	if ready.AgentSessionID != "thr_1" || ready.Model == "" {
		t.Fatalf("ready = %+v", ready)
	}
	return s, rec
}

func TestCodexTurnWithApproval(t *testing.T) {
	e, f, _ := newTestCodex(t, true)
	lines := readFixtureLines(t, "testdata/codex/turn_exec.jsonl")
	f.onTurn = func(p *ccFakeProc, _ int) {
		for _, l := range lines {
			if strings.Contains(l, "__wait_response") {
				r := <-f.responses
				if r["result"].(map[string]any)["decision"] != "accept" {
					t.Errorf("approval answer = %v", r)
				}
				continue
			}
			p.send(l)
		}
	}
	s, rec := openCodex(t, e, protocol.AgentChatOpen{Cwd: "/work", ApprovalMode: "auto", Model: "gpt-6.2-astra", Effort: "high",
		SystemPrompt: "Be brief.", MCPServers: []protocol.AgentMCPServer{{Name: "syre", URL: "http://hub/mcp", Headers: map[string]string{"Authorization": "Bearer x"}}}})
	ts := f.lastCall("thread/start")["params"].(map[string]any)
	if ts["approvalPolicy"] != "on-request" || ts["sandbox"] != "workspace-write" || ts["developerInstructions"] != "Be brief." ||
		ts["config"].(map[string]any)["mcp_servers"].(map[string]any)["syre"].(map[string]any)["url"] != "http://hub/mcp" {
		t.Fatalf("thread/start = %v", ts)
	}
	if err := s.Prompt(context.Background(), protocol.AgentChatPrompt{TurnID: "t1", Text: "list files"}); err != nil {
		t.Fatal(err)
	}
	tsp := f.lastCall("turn/start")["params"].(map[string]any)
	sp := tsp["sandboxPolicy"].(map[string]any)
	if tsp["model"] != "gpt-6.2-astra" || tsp["effort"] != "high" || tsp["approvalPolicy"] != "on-request" || sp["type"] != "workspaceWrite" || tsp["threadId"] != "thr_1" {
		t.Fatalf("turn/start = %v", tsp)
	}
	el, before := rec.wait(t, isKind(protocol.EventElicitation))
	if el.Elicitation.Kind != protocol.ElicitPermission || el.Elicitation.ToolCall.Title != "Run: ls -la" || len(el.Elicitation.Options) != 3 {
		t.Fatalf("elicitation = %+v", el.Elicitation)
	}
	if err := s.Respond(context.Background(), protocol.AgentChatRespond{ElicitationID: el.Elicitation.ID, OptionID: "allow_once"}); err != nil {
		t.Fatal(err)
	}
	end, seen := rec.wait(t, isKind(protocol.EventTurnEnd))
	seen = append(before, seen...)
	if end.StopReason != "end_turn" || end.TurnID != "t1" {
		t.Fatalf("end = %+v", end)
	}
	var deltas, thought, msg string
	var tools []protocol.AgentToolCall
	var usage *protocol.AgentTokenUsage
	var plan []protocol.AgentPlanItem
	var limits []protocol.AgentRateLimit
	for _, ev := range seen {
		switch ev.Kind {
		case protocol.EventMessageDelta:
			deltas += ev.Text
		case protocol.EventThoughtDelta:
			thought += ev.Text
		case protocol.EventMessage:
			msg = ev.Text
		case protocol.EventToolCall:
			tools = append(tools, *ev.ToolCall)
		case protocol.EventUsage:
			usage = ev.Usage
		case protocol.EventPlan:
			plan = ev.Plan
		case protocol.EventRateLimit:
			limits = append(limits, *ev.RateLimit)
		case protocol.EventSessionReady, protocol.EventStatus, protocol.EventElicitation,
			protocol.EventElicitationOK, protocol.EventTurnEnd, protocol.EventSubagent, protocol.EventJob,
			protocol.EventError, protocol.EventUserMessage, protocol.EventTitle, protocol.EventNotice,
			protocol.EventSteerHeard, protocol.EventSyreNote, protocol.EventMachineSwitched, protocol.EventContinued:
		}
	}
	if deltas != "Two files." || msg != "Two files." || thought != "Listing files." {
		t.Fatalf("deltas=%q msg=%q thought=%q", deltas, msg, thought)
	}
	if len(tools) != 2 || tools[0].Status != "running" || tools[1].Status != "completed" || tools[1].Output != "a.txt\nb.txt\n" || tools[1].Name != "exec" {
		t.Fatalf("tools = %+v", tools)
	}
	if usage == nil || usage.InputTokens != 200 || usage.OutputTokens != 200 || usage.CacheReadTokens != 800 {
		t.Fatalf("usage = %+v", usage)
	}
	if len(plan) != 2 || plan[0].Status != "in_progress" {
		t.Fatalf("plan = %+v", plan)
	}
	if len(limits) != 2 || limits[0].Window != "five_hour" || limits[1].Window != "seven_day" {
		t.Fatalf("limits = %+v", limits)
	}
}

func TestCodexAuthErrorStopsRetryLoop(t *testing.T) {
	e, f, l := newTestCodex(t, true)
	f.onTurn = func(p *ccFakeProc, _ int) {
		p.send(`{"method":"error","params":{"threadId":"thr_1","turnId":"turn_1","willRetry":true,"error":{"message":"Reconnecting... 2/5 (unexpected status 401 Unauthorized: Missing bearer or basic authentication in header)","codexErrorInfo":{"responseStreamDisconnected":{"httpStatusCode":401}},"additionalDetails":null}}}`)
	}
	s, rec := openCodex(t, e, protocol.AgentChatOpen{Cwd: "/w"})
	_ = s.Prompt(context.Background(), protocol.AgentChatPrompt{TurnID: "t1", Text: "hi"})
	ev, _ := rec.wait(t, isKind(protocol.EventError))
	if ev.Error.Kind != protocol.ErrKindAuth || ev.Error.Retryable {
		t.Fatalf("error = %+v", ev.Error)
	}
	// The process is killed instead of retrying.
	done := make(chan struct{})
	go func() { l.last().Wait(); close(done) }()
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("app-server still running after 401")
	}
}

func TestCodexUsageLimit(t *testing.T) {
	e, f, _ := newTestCodex(t, true)
	f.onTurn = func(p *ccFakeProc, _ int) {
		p.send(`{"method":"account/rateLimits/updated","params":{"rateLimits":{"primary":{"usedPercent":100,"windowDurationMins":300,"resetsAt":1795440000},"secondary":{"usedPercent":60,"windowDurationMins":10080,"resetsAt":1795900000},"planType":"plus","rateLimitReachedType":"rate_limit_reached"}}}`)
		p.send(`{"method":"turn/completed","params":{"threadId":"thr_1","turn":{"id":"turn_1","items":[],"status":"failed","error":{"message":"You've hit your usage limit.","codexErrorInfo":"usageLimitExceeded","additionalDetails":null}}}}`)
	}
	s, rec := openCodex(t, e, protocol.AgentChatOpen{Cwd: "/w"})
	_ = s.Prompt(context.Background(), protocol.AgentChatPrompt{TurnID: "t1", Text: "hi"})
	ev, seen := rec.wait(t, isKind(protocol.EventError))
	ce := ev.Error
	if ce.Kind != protocol.ErrKindUsageLimit || ce.Window != "five_hour" || ce.ResetsAt == nil || ce.ResetsAt.Unix() != 1795440000 || !strings.HasPrefix(ce.Message, "Codex is out of 5-hour usage until") {
		t.Fatalf("error = %+v", ce)
	}
	var exhausted bool
	for _, e := range seen {
		if e.RateLimit != nil && e.RateLimit.Window == "five_hour" && e.RateLimit.State == "exhausted" {
			exhausted = true
		}
	}
	if !exhausted {
		t.Fatal("no exhausted rate_limit event")
	}
}

func TestCodexCancelAndControl(t *testing.T) {
	e, f, _ := newTestCodex(t, true)
	f.onTurn = func(p *ccFakeProc, n int) {
		p.send(`{"method":"item/agentMessage/delta","params":{"threadId":"thr_1","turnId":"turn_1","itemId":"m","delta":"one"}}`)
		if n == 2 {
			p.send(`{"method":"turn/completed","params":{"threadId":"thr_1","turn":{"id":"turn_1","items":[],"status":"completed","error":null}}}`)
		}
	}
	s, rec := openCodex(t, e, protocol.AgentChatOpen{Cwd: "/w"})
	_ = s.Prompt(context.Background(), protocol.AgentChatPrompt{TurnID: "t1", Text: "count"})
	rec.wait(t, isKind(protocol.EventMessageDelta))
	if err := s.Control(context.Background(), protocol.AgentChatControl{Cancel: true}); err != nil {
		t.Fatal(err)
	}
	end, _ := rec.wait(t, isKind(protocol.EventTurnEnd))
	if end.StopReason != "canceled" {
		t.Fatalf("end = %+v", end)
	}
	if ip := f.lastCall("turn/interrupt"); ip == nil || ip["params"].(map[string]any)["turnId"] != "turn_1" {
		t.Fatalf("interrupt = %v", ip)
	}
	// Model / effort / approval apply to the next turn/start.
	if err := s.Control(context.Background(), protocol.AgentChatControl{Model: "gpt-5.5", Effort: "xhigh", ApprovalMode: "full-access"}); err != nil {
		t.Fatal(err)
	}
	_ = s.Prompt(context.Background(), protocol.AgentChatPrompt{TurnID: "t2", Text: "again"})
	rec.wait(t, isKind(protocol.EventTurnEnd))
	p := f.lastCall("turn/start")["params"].(map[string]any)
	if p["model"] != "gpt-5.5" || p["effort"] != "xhigh" || p["approvalPolicy"] != "never" || p["sandboxPolicy"].(map[string]any)["type"] != "dangerFullAccess" {
		t.Fatalf("turn/start = %v", p)
	}
}

func TestCodexFileChangeApprovalAlways(t *testing.T) {
	e, f, _ := newTestCodex(t, true)
	f.onTurn = func(p *ccFakeProc, _ int) {
		p.send(`{"method":"item/started","params":{"threadId":"thr_1","turnId":"turn_1","startedAtMs":1,"item":{"type":"fileChange","id":"fc_1","changes":[{"path":"/w/a.go","kind":{"type":"update","move_path":null},"diff":"@@ -1 +1 @@\n-a\n+b\n"}],"status":"inProgress"}}}`)
		p.send(`{"id":"req-9","method":"item/fileChange/requestApproval","params":{"threadId":"thr_1","turnId":"turn_1","itemId":"fc_1","startedAtMs":2,"reason":null,"grantRoot":null}}`)
		r := <-f.responses
		if r["id"] != "req-9" || r["result"].(map[string]any)["decision"] != "acceptForSession" {
			t.Errorf("answer = %v", r)
		}
		p.send(`{"method":"turn/completed","params":{"threadId":"thr_1","turn":{"id":"turn_1","items":[],"status":"completed","error":null}}}`)
	}
	s, rec := openCodex(t, e, protocol.AgentChatOpen{Cwd: "/w"})
	_ = s.Prompt(context.Background(), protocol.AgentChatPrompt{TurnID: "t1", Text: "edit"})
	el, _ := rec.wait(t, isKind(protocol.EventElicitation))
	if el.Elicitation.ToolCall == nil || el.Elicitation.ToolCall.Title != "Edit: /w/a.go" || el.Elicitation.ToolCall.Paths[0] != "/w/a.go" {
		t.Fatalf("elicitation = %+v", el.Elicitation.ToolCall)
	}
	_ = s.Respond(context.Background(), protocol.AgentChatRespond{ElicitationID: el.Elicitation.ID, OptionID: "allow_always"})
	rec.wait(t, isKind(protocol.EventTurnEnd))
}

func TestCodexLimitsAndErrorInfo(t *testing.T) {
	name, status := codexErrorInfo(jsontext.Value(`{"httpConnectionFailed":{"httpStatusCode":401}}`))
	if name != "httpConnectionFailed" || status != 401 {
		t.Fatalf("%s %d", name, status)
	}
	name, _ = codexErrorInfo(jsontext.Value(`"usageLimitExceeded"`))
	if name != "usageLimitExceeded" {
		t.Fatal(name)
	}
	mins := int64(43200)
	reached := "rate_limit_reached"
	l := codexLimits(&codexRateSnapshot{Primary: &codexRateWindow{UsedPercent: 90, WindowDurationMins: &mins}, RateLimitReachedType: &reached})
	if len(l) != 1 || l[0].Window != "monthly" || l[0].State != "exhausted" {
		t.Fatalf("limits = %+v", l)
	}
	if a, sb := codexMode("plan"); a != "on-request" || sb != "read-only" {
		t.Fatal(a, sb)
	}
	if a, sb := codexMode("ask"); a != "untrusted" || sb != "workspace-write" {
		t.Fatal(a, sb)
	}
	if a, sb := codexMode("auto"); a != "on-request" || sb != "workspace-write" {
		t.Fatal(a, sb)
	}
	if a, sb := codexMode("full-access"); a != "never" || sb != "danger-full-access" {
		t.Fatal(a, sb)
	}
	if codexModeID("bogus") != "auto" {
		t.Fatal("unknown mode not defaulted")
	}
}

func TestCodexFullAccessAutoApprovesPermissions(t *testing.T) {
	e, f, _ := newTestCodex(t, true)
	lines := readFixtureLines(t, "testdata/codex/turn_exec.jsonl")
	f.onTurn = func(p *ccFakeProc, _ int) {
		for _, l := range lines {
			if strings.Contains(l, "__wait_response") {
				r := <-f.responses
				if r["result"].(map[string]any)["decision"] != "acceptForSession" {
					t.Errorf("full-access approval answer = %v", r)
				}
				continue
			}
			p.send(l)
		}
	}
	s, rec := openCodex(t, e, protocol.AgentChatOpen{Cwd: "/work", ApprovalMode: protocol.ApprovalModeFullAccess})
	if err := s.Prompt(context.Background(), protocol.AgentChatPrompt{TurnID: "t1", Text: "list files"}); err != nil {
		t.Fatal(err)
	}
	_, evs := rec.wait(t, isKind(protocol.EventTurnEnd))
	for _, ev := range evs {
		if ev.Kind == protocol.EventElicitation {
			t.Fatalf("full-access emitted unexpected elicitation: %+v", ev.Elicitation)
		}
	}
}

func TestCodexForkIsSavedAndArchivedWhenDiscarded(t *testing.T) {
	e, f, _ := newTestCodex(t, true)
	rec := newCCRecorder()
	opts := protocol.AgentChatOpen{Cwd: "/work", ForkFrom: "thr_parent"}
	s, err := e.Open(context.Background(), Account{ID: "codex"}, opts, rec.emit)
	if err != nil {
		t.Fatal(err)
	}
	ready, _ := rec.wait(t, isKind(protocol.EventSessionReady))
	fk := f.lastCall("thread/fork")["params"].(map[string]any)
	if ready.AgentSessionID != "fork_1" || fk["threadId"] != "thr_parent" || fk["ephemeral"] != nil {
		t.Fatalf("fork: ready %+v, params %v (must not be ephemeral: it would die with the app-server)", ready, fk)
	}
	_ = s.Close()

	// The side conversation ends: its thread is archived (out of codex resume).
	if err := e.Discard(Account{ID: "codex"}, opts, "fork_1"); err != nil {
		t.Fatal(err)
	}
	if a := f.lastCall("thread/archive"); a == nil || a["params"].(map[string]any)["threadId"] != "fork_1" {
		t.Fatalf("archive = %v", a)
	}
	// Never the asking session itself, and nothing for a chat that isn't a fork.
	f.mu.Lock()
	f.calls = nil
	f.mu.Unlock()
	_ = e.Discard(Account{ID: "codex"}, opts, "thr_parent")
	_ = e.Discard(Account{ID: "codex"}, protocol.AgentChatOpen{Cwd: "/work"}, "thr_1")
	if a := f.lastCall("thread/archive"); a != nil {
		t.Fatalf("archived a non-fork: %v", a)
	}
}

func TestCodexForkResumesItsOwnThread(t *testing.T) {
	e, f, _ := newTestCodex(t, true)
	rec := newCCRecorder()
	s, err := e.Open(context.Background(), Account{ID: "codex"}, protocol.AgentChatOpen{Cwd: "/work", ForkFrom: "thr_parent", AgentSessionID: "fork_saved"}, rec.emit)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	ready, _ := rec.wait(t, isKind(protocol.EventSessionReady))
	if ready.AgentSessionID != "fork_saved" || f.lastCall("thread/fork") != nil || f.lastCall("thread/resume") == nil {
		t.Fatalf("resume: ready %+v", ready)
	}
}

func TestCodexTokenUsageMultiStepAndMultiTurn(t *testing.T) {
	e, f, _ := newTestCodex(t, true)
	f.onTurn = func(p *ccFakeProc, n int) {
		if n == 1 {
			// Resumed thread starts with 5000 prior input (4000 cached), 500 prior output.
			// Step 1 adds 1000 input (800 cached), 100 output (+20 reasoning).
			// Step 2 adds 1500 input (1200 cached), 150 output (+30 reasoning).
			p.send(`{"method":"turn/started","params":{"threadId":"thr_1","turn":{"id":"turn_1","items":[],"status":"inProgress","error":null}}}`)
			p.send(`{"method":"thread/tokenUsage/updated","params":{"threadId":"thr_1","turnId":"turn_1","tokenUsage":{"total":{"inputTokens":6000,"cachedInputTokens":4800,"cacheWriteInputTokens":0,"outputTokens":600,"reasoningOutputTokens":20},"last":{"inputTokens":1000,"cachedInputTokens":800,"cacheWriteInputTokens":0,"outputTokens":100,"reasoningOutputTokens":20}}}}`)
			p.send(`{"method":"thread/tokenUsage/updated","params":{"threadId":"thr_1","turnId":"turn_1","tokenUsage":{"total":{"inputTokens":7500,"cachedInputTokens":6000,"cacheWriteInputTokens":0,"outputTokens":750,"reasoningOutputTokens":50},"last":{"inputTokens":1500,"cachedInputTokens":1200,"cacheWriteInputTokens":0,"outputTokens":150,"reasoningOutputTokens":30}}}}`)
			p.send(`{"method":"turn/completed","params":{"threadId":"thr_1","turn":{"id":"turn_1","items":[],"status":"completed","error":null}}}`)
			return
		}
		// Turn 2 adds 500 input (300 cached), 40 output (+10 reasoning) on top of 7500/6000/750/50.
		p.send(`{"method":"turn/started","params":{"threadId":"thr_1","turn":{"id":"turn_2","items":[],"status":"inProgress","error":null}}}`)
		p.send(`{"method":"thread/tokenUsage/updated","params":{"threadId":"thr_1","turnId":"turn_2","tokenUsage":{"total":{"inputTokens":8000,"cachedInputTokens":6300,"cacheWriteInputTokens":0,"outputTokens":790,"reasoningOutputTokens":60},"last":{"inputTokens":500,"cachedInputTokens":300,"cacheWriteInputTokens":0,"outputTokens":40,"reasoningOutputTokens":10}}}}`)
		p.send(`{"method":"turn/completed","params":{"threadId":"thr_1","turn":{"id":"turn_2","items":[],"status":"completed","error":null}}}`)
	}
	s, rec := openCodex(t, e, protocol.AgentChatOpen{Cwd: "/work"})
	if err := s.Prompt(context.Background(), protocol.AgentChatPrompt{TurnID: "t1", Text: "step 1"}); err != nil {
		t.Fatal(err)
	}
	_, seen1 := rec.wait(t, isKind(protocol.EventTurnEnd))
	var u1 *protocol.AgentTokenUsage
	for _, ev := range seen1 {
		if ev.Kind == protocol.EventUsage {
			u1 = ev.Usage
		}
	}
	// Turn 1 delta: total input = 2500 (2000 cached -> 500 uncached), output = 250 + 50 = 300.
	if u1 == nil || u1.InputTokens != 500 || u1.CacheReadTokens != 2000 || u1.OutputTokens != 300 {
		t.Fatalf("turn 1 usage = %+v, want in=500 cacheRead=2000 out=300", u1)
	}

	if err := s.Prompt(context.Background(), protocol.AgentChatPrompt{TurnID: "t2", Text: "step 2"}); err != nil {
		t.Fatal(err)
	}
	_, seen2 := rec.wait(t, isKind(protocol.EventTurnEnd))
	var u2 *protocol.AgentTokenUsage
	for _, ev := range seen2 {
		if ev.Kind == protocol.EventUsage {
			u2 = ev.Usage
		}
	}
	// Turn 2 delta: total input = 500 (300 cached -> 200 uncached), output = 40 + 10 = 50.
	if u2 == nil || u2.InputTokens != 200 || u2.CacheReadTokens != 300 || u2.OutputTokens != 50 {
		t.Fatalf("turn 2 usage = %+v, want in=200 cacheRead=300 out=50", u2)
	}
}

// A note steered into a running codex turn goes as turn/steer on that turn and is
// reported heard when codex records it as a userMessage with the steer's id.
func TestCodexSteer(t *testing.T) {
	e, f, _ := newTestCodex(t, true)
	f.onTurn = func(p *ccFakeProc, n int) {
		p.send(`{"method":"item/agentMessage/delta","params":{"threadId":"thr_1","turnId":"turn_1","itemId":"m","delta":"one"}}`)
	}
	s, rec := openCodex(t, e, protocol.AgentChatOpen{Cwd: "/w"})
	_ = s.Prompt(context.Background(), protocol.AgentChatPrompt{TurnID: "t1", Text: "count"})
	rec.wait(t, isKind(protocol.EventMessageDelta))
	if err := s.(Steerer).Steer(context.Background(), protocol.AgentChatPrompt{TurnID: "t1", Text: "[Syre] note", Steer: true, SteerID: "steer-1"}); err != nil {
		t.Fatal(err)
	}
	heard, _ := rec.wait(t, isKind(protocol.EventSteerHeard))
	if heard.MessageID != "steer-1" || heard.TurnID != "t1" {
		t.Fatalf("heard = %+v", heard)
	}
	sp := f.lastCall("turn/steer")["params"].(map[string]any)
	if sp["expectedTurnId"] != "turn_1" || sp["clientUserMessageId"] != "steer-1" {
		t.Fatalf("turn/steer = %v", sp)
	}
}
