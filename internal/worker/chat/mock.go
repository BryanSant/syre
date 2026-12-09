package chat

import (
	"context"
	"encoding/json/v2"
	"errors"
	"os"

	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/BryanSant/syre/internal/auth/providers"
	"github.com/BryanSant/syre/internal/gitutil"
	"github.com/BryanSant/syre/internal/protocol"
)

// MockEngine is an in-process engine with deterministic, directive-driven behaviour, enabled
// with --enable-mock-driver. It drives hub and web end-to-end tests without paid calls.
//
// Prompt directives are upper-case tokens with an underscore, as the mock PTY driver's
// WAIT_INPUT, so neither the user's prose nor Syre's own messages (which say "task",
// "ask", "question", "permission", ...) can trigger one by accident. A directive is a
// whole word of the prompt, case-sensitive; the first that applies wins:
//
//	RUN_SUBAGENTS          two sub-agents (Task calls) with their own states, ActivityHold per
//	                       step: one works and speaks, the other asks a permission (waits for it)
//	CRASH_AGENT            exit error (code 3, stderr tail); the session is dead and the next prompt resumes
//	FAIL_OOM               ErrKindOOM (exit 137)
//	FAIL_AUTH              ErrKindAuth (signed out)
//	HIT_LIMIT              EventRateLimit (exhausted) then ErrKindUsageLimit, window five_hour, resets_at
//	RESET_LIMITS           undoes HIT_LIMIT for the account: its probed usage again, as EventRateLimit
//	ASK_PERMISSION_OUTSIDE tool call outside the workdir + permission elicitation
//	ASK_PERMISSION         tool call + permission elicitation; waits for agent.chat.respond
//	ASK_QUESTION           question elicitation (options + free text); waits for agent.chat.respond
//	SHOW_ACTIVITY          walks the activity states slowly enough to see each one (ActivityHold per
//	                       state): thinking, working (Bash "Run: go test ./..."), speaking, done
//	SLOW_TURN              streams a delta per step for SlowDuration; cancellable
//	ASK_USER_VAGUE         calls Syre's ask_user under-specified (rejected), then properly
//	ASK_USER               calls Syre's ask_user (MCP) with a well-formed question and reports the answer
//	RECALL_PROMPTS         lists the earlier prompts of the session (its memory: on a resume read
//	                       from the session file, so a session moved to another machine remembers)
//	HANG_INERT, HANG_POLLING, LEAVE_SILENT_JOB, DECLARE_WAIT_CI, DECLARE_ON_PROD,
//	IGNORE_PRODS           stall handling (see mock_stall.go)
//	(anything else)        thought, message deltas, a tool call, message, usage, turn_end
//
// Issue runs also take lower-case mock_* tokens (mock_edit_file, mock_commit_change, ...)
// from the issue's text. A bug issue an incident filed ("Syre filed this issue for
// incident ...") is fixed like mock_commit_change: one commit in the checkout, so the
// scripted closed loop (controller TestClosedLoopM1) has a fix to review and deliver. It also forks sessions (AgentChatOpen.ForkFrom), answers Syre's
// side-conversation, summary and delegation prompts (see mock_questions.go).
type MockEngine struct {
	// StepDelay separates scripted events (default 20 ms).
	StepDelay time.Duration
	// SlowDuration is how long a "slow" turn runs unless cancelled (default 60 s).
	SlowDuration time.Duration
	// ActivityHold is how long an "activity" turn stays in each state (default 1.2 s:
	// longer than the activity publisher's debounce).
	ActivityHold time.Duration
	// Now is the clock used for resets_at (default time.Now).
	Now func() time.Time

	mu      sync.Mutex
	counter int
	// exhausted marks accounts whose "limit" turn ran: Probe then reports the seven_day
	// window exhausted until the time stored here.
	exhausted map[string]time.Time
	// memory: agent session id -> the user prompts it received (forks inherit them).
	memory map[string][]string
}

// The mock engine's prompt directives (see MockEngine).
const (
	MockRunSubagents         = "RUN_SUBAGENTS"
	MockCrash                = "CRASH_AGENT"
	MockFailOOM              = "FAIL_OOM"
	MockFailAuth             = "FAIL_AUTH"
	MockUsageLimit           = "HIT_LIMIT"
	MockResetLimits          = "RESET_LIMITS"
	MockAskPermissionOutside = "ASK_PERMISSION_OUTSIDE"
	MockAskPermission        = "ASK_PERMISSION"
	MockAskQuestion          = "ASK_QUESTION"
	MockShowActivity         = "SHOW_ACTIVITY"
	MockSlowTurn             = "SLOW_TURN"
	MockAskUserVague         = "ASK_USER_VAGUE"
	MockAskUser              = "ASK_USER"
	MockRecall               = "RECALL_PROMPTS"
)

// mockTokens is the set of words in text: runs of letters, digits and underscores, as
// written (directives are case-sensitive).
func mockTokens(text string) map[string]bool {
	out := map[string]bool{}
	for _, w := range strings.FieldsFunc(text, func(r rune) bool {
		return r != '_' && (r < '0' || r > '9') && (r < 'a' || r > 'z') && (r < 'A' || r > 'Z')
	}) {
		out[w] = true
	}
	return out
}

func (e *MockEngine) markExhausted(accountID string, until time.Time) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.exhausted == nil {
		e.exhausted = map[string]time.Time{}
	}
	e.exhausted[accountID] = until
}

func (e *MockEngine) clearExhausted(accountID string) {
	e.mu.Lock()
	defer e.mu.Unlock()
	delete(e.exhausted, accountID)
}

func (e *MockEngine) exhaustedUntil(accountID string) (time.Time, bool) {
	e.mu.Lock()
	defer e.mu.Unlock()
	t, ok := e.exhausted[accountID]
	if ok && !e.now().Before(t) {
		delete(e.exhausted, accountID)
		return time.Time{}, false
	}
	return t, ok
}

// NewMockEngine returns a MockEngine with default timings.
func NewMockEngine() *MockEngine { return &MockEngine{} }

func (e *MockEngine) step() time.Duration {
	if e.StepDelay > 0 {
		return e.StepDelay
	}
	return 20 * time.Millisecond
}

func (e *MockEngine) now() time.Time {
	if e.Now != nil {
		return e.Now()
	}
	return time.Now()
}

// Agent implements Engine.
func (e *MockEngine) Agent() string { return MockAgent }

var mockModels = []protocol.AgentModel{
	{ID: "mock-smart", DisplayName: "Mock Smart", Description: "Deterministic scripted replies", IsDefault: true,
		Efforts: []protocol.AgentEffort{
			{ID: "low", Label: "Low", Short: "Low"}, {ID: "medium", Label: "Medium", Short: "Med"},
			{ID: "high", Label: "High", Short: "High"}, {ID: "max", Label: "Max", Short: "Max"},
		}, DefaultEffort: "high", ContextTokens: 200000},
	{ID: "mock-fast", DisplayName: "Mock Fast", Description: "Same script, fewer efforts",
		Efforts: []protocol.AgentEffort{
			{ID: "low", Label: "Low", Short: "Low"}, {ID: "medium", Label: "Medium", Short: "Med"},
		}, DefaultEffort: "medium", ContextTokens: 100000},
	{ID: "mock-mini", DisplayName: "Mock Mini", Description: "No effort levels", ContextTokens: 32000},
}

var mockApprovals = []protocol.AgentApprovalMode{
	{ID: protocol.ApprovalModePlan, Label: "Plan", Description: "Read-only planning and exploration; no file edits or mutating commands.", Risk: 1, Icon: protocol.ApprovalIconEye},
	{ID: protocol.ApprovalModeAsk, Label: "Ask", Description: "Strict human gate: asks before file edits and commands.", Risk: 2, Icon: protocol.ApprovalIconShield},
	{ID: protocol.ApprovalModeAuto, Label: "Auto", Description: "Approves safe actions itself", Risk: 3, Icon: protocol.ApprovalIconShieldCheck},
	{ID: protocol.ApprovalModeFullAccess, Label: "Full access", Description: "Auto-approve every tool request without asking.", Risk: 4, Icon: protocol.ApprovalIconShieldAlert},
}

// Probe implements Engine: two plans with different usage, no process spawned.
func (e *MockEngine) Probe(_ context.Context, acct Account) protocol.AgentAccount {
	now := e.now().UTC()
	five := now.Add(3 * time.Hour).Truncate(time.Minute)
	week := now.Add(4 * 24 * time.Hour).Truncate(time.Hour)
	out := protocol.AgentAccount{
		ID: acct.ID, Agent: MockAgent, Label: acct.Label, Version: "mock-1.0",
		Auth:   protocol.AgentAuthStatus{State: protocol.AuthOK, Method: protocol.AuthOAuth, Email: "mock@example.com"},
		Plan:   "max",
		Models: append([]protocol.AgentModel(nil), mockModels...), ModelsSource: protocol.ModelsDiscovered, DefaultModel: "mock-smart",
		Approvals: append([]protocol.AgentApprovalMode(nil), mockApprovals...), DefaultApproval: protocol.ApprovalModeAuto,
		Usage: []protocol.AgentRateLimit{
			{Window: "five_hour", UsedPercent: 12, ResetsAt: &five, State: "ok"},
			{Window: "seven_day", UsedPercent: 40, ResetsAt: &week, State: "ok"},
		},
		CheckedAt: now, ChatSupported: true, Fork: true,
	}
	// A subscription whose agent can't fork (as for cursor or copilot).
	if acct.Env["SYRE_MOCK_FORK"] == "off" {
		out.Fork = false
	}
	if acct.Env["SYRE_MOCK_ACCOUNT"] == "mock2" || acct.ID == "mock2" {
		out.Plan = "pro"
		out.Auth.Email = "mock2@example.com"
		out.Usage = []protocol.AgentRateLimit{
			{Window: "five_hour", UsedPercent: 87, ResetsAt: &five, State: protocol.RateLimitWarning},
			{Window: "seven_day", UsedPercent: 65, ResetsAt: &week, State: "ok"},
		}
	}
	if until, ok := e.exhaustedUntil(acct.ID); ok {
		u := until.UTC()
		for i := range out.Usage {
			if out.Usage[i].Window == "seven_day" {
				out.Usage[i] = protocol.AgentRateLimit{Window: "seven_day", UsedPercent: 100, ResetsAt: &u, State: protocol.RateLimitExhausted}
			}
		}
	}
	return out
}

// Open implements Engine.
func (e *MockEngine) Open(ctx context.Context, acct Account, opts protocol.AgentChatOpen, emit Emit) (Session, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	e.mu.Lock()
	e.counter++
	n := e.counter
	e.mu.Unlock()
	sid := opts.AgentSessionID
	forkOf := ""
	if sid == "" && opts.ForkFrom != "" {
		sid, forkOf = "mock-fork-"+opts.ChatID+"-"+itoa(n), opts.ForkFrom
		e.mu.Lock()
		if e.memory == nil {
			e.memory = map[string][]string{}
		}
		e.memory[sid] = append([]string(nil), e.memory[forkOf]...)
		e.mu.Unlock()
	}
	// Like claude, the mock keeps each conversation in a file of its config folder (its
	// slot's, SYRE_MOCK_HOME): a session whose file is not on this machine starts anew,
	// and a resumed one remembers the prompts its file holds.
	home := acct.Env[providers.MockHomeEnv]
	if sid != "" && forkOf == "" && home != "" {
		if prompts, ok := readMockSession(mockSessionFile(home, sid)); ok {
			e.mu.Lock()
			if e.memory == nil {
				e.memory = map[string][]string{}
			}
			if len(e.memory[sid]) == 0 {
				e.memory[sid] = prompts
			}
			e.mu.Unlock()
		} else {
			emit(protocol.AgentChatEvent{Kind: protocol.EventStatus, Status: protocol.ChatStatusStarting,
				Text: "The previous conversation isn't available on this machine; starting a new conversation."})
			sid = ""
		}
	}
	if sid == "" {
		sid = "mock-session-" + opts.ChatID + "-" + itoa(n)
	}
	if home != "" {
		if err := touchMockSession(mockSessionFile(home, sid)); err != nil {
			return nil, err
		}
	}
	model := opts.Model
	if model == "" {
		model = "mock-smart"
	}
	mode := protocol.NormalizeApprovalMode(opts.ApprovalMode)
	s := &mockSession{
		eng: e, acct: acct, emit: emit, sid: sid, opts: opts, forkOf: forkOf,
		model: model, effort: opts.Effort, mode: mode, resumed: opts.AgentSessionID != "" && sid == opts.AgentSessionID, home: home,
		done: make(chan struct{}), answers: map[string]chan protocol.AgentChatRespond{},
	}
	emit(protocol.AgentChatEvent{Kind: protocol.EventSessionReady, AgentSessionID: sid, Model: model, Effort: opts.Effort, ApprovalMode: mode})
	return s, nil
}

type mockSession struct {
	eng     *MockEngine
	acct    Account
	emit    Emit
	sid     string
	resumed bool
	home    string // the config folder its session file is in ("": none)
	opts    protocol.AgentChatOpen
	forkOf  string // the session this one was forked from

	mcpSess         *mcp.ClientSession // to the chat's syre MCP server (lazy)
	toolN           int
	lastRecommended string

	mu      sync.Mutex
	model   string
	effort  string
	mode    protocol.ApprovalMode
	busy    bool
	turn    string // the running turn's id
	turnGen uint64
	cancel  context.CancelFunc
	dead    bool
	closed  bool
	answers map[string]chan protocol.AgentChatRespond
	wg      sync.WaitGroup

	done     chan struct{}
	doneOnce sync.Once

	// thaw is non-nil while the session is suspended; closed on resume.
	thaw chan struct{}

	// Stall directives (mock_stall.go): the running foreground command, a background job
	// left after the turn, whether the turn is blocked in a command, and steers not yet
	// taken in.
	cmdProc   *Proc
	jobProc   *Proc
	inCommand bool
	steers    []string
}

// Suspend freezes the mock "process": scripted events stop until Resume (Suspender).
func (s *mockSession) Suspend() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.thaw == nil {
		s.thaw = make(chan struct{})
	}
	return nil
}

// Resume lets the scripted events continue (Suspender).
func (s *mockSession) Resume() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.thaw != nil {
		close(s.thaw)
		s.thaw = nil
	}
	return nil
}

// frozen waits while the session is suspended; false when ctx ended.
func (s *mockSession) frozen(ctx context.Context) bool {
	for {
		s.mu.Lock()
		thaw := s.thaw
		s.mu.Unlock()
		if thaw == nil {
			return true
		}
		select {
		case <-ctx.Done():
			return false
		case <-thaw:
		}
	}
}

// Done is closed when the mock "process" exits (crash or Close).
func (s *mockSession) Done() <-chan struct{} { return s.done }

func (s *mockSession) AgentSessionID() string { return s.sid }

func (s *mockSession) Prompt(_ context.Context, p protocol.AgentChatPrompt) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	switch {
	case s.dead || s.closed:
		return errors.New("mock session has exited")
	case s.busy:
		return errors.New("a turn is already running")
	}
	s.busy = true
	s.turn = p.TurnID
	s.turnGen++
	gen := s.turnGen
	ctx, cancel := context.WithCancel(context.Background())
	s.cancel = cancel
	s.wg.Add(1)
	go func() {
		defer s.wg.Done()
		defer cancel()
		s.run(ctx, p)
		s.mu.Lock()
		if s.turnGen == gen { // a later turn may already be running
			s.busy = false
			s.cancel = nil
		}
		s.mu.Unlock()
	}()
	return nil
}

// emitEv emits ev. Like the real engines, the turn is over before its final
// event (turn_end or error) goes out, so a prompt sent on seeing it is accepted.
func (s *mockSession) emitEv(ev protocol.AgentChatEvent) {
	if ev.Kind == protocol.EventTurnEnd || ev.Kind == protocol.EventError {
		s.mu.Lock()
		if s.busy && ev.TurnID == s.turn {
			s.busy = false
			s.cancel = nil
		}
		s.mu.Unlock()
	}
	s.emit(ev)
}

func (s *mockSession) Respond(_ context.Context, r protocol.AgentChatRespond) error {
	s.mu.Lock()
	ch, ok := s.answers[r.ElicitationID]
	if ok {
		delete(s.answers, r.ElicitationID)
	}
	s.mu.Unlock()
	if !ok {
		return errors.New("no pending elicitation " + r.ElicitationID)
	}
	ch <- r
	return nil
}

func (s *mockSession) Control(_ context.Context, c protocol.AgentChatControl) error {
	s.mu.Lock()
	if c.Model != "" {
		s.model = c.Model
	}
	if c.Effort != "" {
		s.effort = c.Effort
	}
	if c.ApprovalMode != "" {
		s.mode = protocol.NormalizeApprovalMode(c.ApprovalMode)
	}
	cancel := s.cancel
	model, effort, mode := s.model, s.effort, s.mode
	s.mu.Unlock()
	if c.Cancel && cancel != nil {
		cancel()
	}
	if c.Model != "" || c.Effort != "" || c.ApprovalMode != "" {
		s.emit(protocol.AgentChatEvent{Kind: protocol.EventSessionReady, AgentSessionID: s.sid, Model: model, Effort: effort, ApprovalMode: mode})
	}
	return nil
}

func (s *mockSession) Close() error {
	s.mu.Lock()
	s.closed = true
	if s.cancel != nil {
		s.cancel()
	}
	mc := s.mcpSess
	s.mcpSess = nil
	job, cmd := s.jobProc, s.cmdProc
	s.jobProc, s.cmdProc = nil, nil
	s.mu.Unlock()
	if cmd != nil {
		killHelper(cmd)
	}
	if mc != nil {
		_ = mc.Close()
	}
	if job != nil {
		killHelper(job)
	}
	s.wg.Wait()
	s.doneOnce.Do(func() { close(s.done) })
	return nil
}

// sleep waits one step; false when ctx ended.
func (s *mockSession) sleep(ctx context.Context, d time.Duration) bool {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-t.C:
		if !s.frozen(ctx) {
			return false
		}
		s.mu.Lock()
		turn := s.turn
		s.mu.Unlock()
		s.hearSteers(turn)
		return true
	}
}

func (s *mockSession) cancelled(turn string) {
	s.emitEv(protocol.AgentChatEvent{Kind: protocol.EventTurnEnd, TurnID: turn, StopReason: protocol.StopCancelled})
}

func (s *mockSession) deltas(ctx context.Context, turn, msgID, text string) bool {
	for _, w := range strings.SplitAfter(text, " ") {
		if !s.sleep(ctx, s.eng.step()) {
			return false
		}
		s.emitEv(protocol.AgentChatEvent{Kind: protocol.EventMessageDelta, TurnID: turn, MessageID: msgID, Text: w})
	}
	s.emitEv(protocol.AgentChatEvent{Kind: protocol.EventMessage, TurnID: turn, MessageID: msgID, Text: text})
	return true
}

func (s *mockSession) run(ctx context.Context, p protocol.AgentChatPrompt) {
	// Directives come from the user's own text, not a "[Syre]" note the hub prepended
	// (which may quote an earlier prompt).
	text := p.Text
	if strings.HasPrefix(text, "[Syre]") {
		text = ""
		if _, rest, ok := strings.Cut(p.Text, "\n\n"); ok {
			text = rest
		}
	}
	var earlier []string
	if text != "" {
		s.eng.mu.Lock()
		if s.eng.memory == nil {
			s.eng.memory = map[string][]string{}
		}
		earlier = append(earlier, s.eng.memory[s.sid]...)
		s.eng.memory[s.sid] = append(s.eng.memory[s.sid], text)
		s.eng.mu.Unlock()
		if s.home != "" {
			_ = appendMockSession(mockSessionFile(s.home, s.sid), text) //nolint:errcheck // the conversation goes on; only a later resume would miss it
		}
	}
	tok := mockTokens(text)
	text = strings.ToLower(text)
	if s.runQuestionTurn(ctx, p, tok) {
		return
	}
	if s.runStallTurn(ctx, p, tok) {
		return
	}
	turn := p.TurnID
	step := s.eng.step()
	switch {
	case s.opts.IssueSID != "" && strings.Contains(text, "the conflicts left in"):
		// An epic's conflict-resolution issue: keep both sides of every conflict and
		// commit the merge Syre started (mock_files.go).
		reply := "Resolved the conflicts."
		if err := s.resolveConflicts(ctx); err != nil {
			reply = "resolving failed: " + err.Error()
		}
		if !s.deltas(ctx, turn, "m-"+turn, reply) {
			s.cancelled(turn)
			return
		}
		s.emitEv(protocol.AgentChatEvent{Kind: protocol.EventTurnEnd, TurnID: turn, StopReason: protocol.StopEndTurn})

	case tok[MockRecall]:
		reply := "I remember no earlier prompts."
		if len(earlier) > 0 {
			reply = "I remember these prompts: " + strings.Join(earlier, " | ")
		}
		if !s.deltas(ctx, turn, "m-"+turn, reply) {
			s.cancelled(turn)
			return
		}
		s.emitEv(protocol.AgentChatEvent{Kind: protocol.EventTurnEnd, TurnID: turn, StopReason: protocol.StopEndTurn})

	case strings.Contains(text, "you are reviewing someone else"), strings.Contains(text, "you are writing a change guide"):
		// Cross-review: request changes once for issues titled with mock_review_changes,
		// approve once the diff shows the fix; either way (and for a guide alone) a Change
		// Guide of the files the prompt lists (mock_review.go). A reviewer never edits, even
		// when the work it quotes holds file directives.
		reply := "Here is the guide."
		if strings.Contains(text, "you are reviewing someone else") {
			reply = "APPROVE\nLooks good."
			if strings.Contains(text, "mock_review_changes") && !strings.Contains(text, "review_fixed") {
				reply = "CHANGES: add review_fixed.ok (mock_review_fix)"
			}
		}
		reply += "\n" + mockGuide(p.Text)
		if !s.deltas(ctx, turn, "m-"+turn, reply) {
			s.cancelled(turn)
			return
		}
		s.emitEv(protocol.AgentChatEvent{Kind: protocol.EventTurnEnd, TurnID: turn, StopReason: protocol.StopEndTurn})

	case hasFileDirectives(p.Text):
		reply := "Edited the files."
		if err := s.applyFileDirectives(ctx, p.Text); err != nil {
			reply = "editing failed: " + err.Error()
		}
		if !s.deltas(ctx, turn, "m-"+turn, reply) {
			s.cancelled(turn)
			return
		}
		s.emitEv(protocol.AgentChatEvent{Kind: protocol.EventTurnEnd, TurnID: turn, StopReason: protocol.StopEndTurn})

	case s.opts.IssueSID != "" && strings.Contains(text, "requested changes") && strings.Contains(text, "mock_review_fix"):
		reply := "Addressed the review."
		dest := s.opts.Cwd
		if len(s.opts.EngineCheckouts) > 0 && s.opts.EngineCheckouts[0].Path != "" {
			dest = s.opts.EngineCheckouts[0].Path
		}
		if err := os.WriteFile(filepath.Join(dest, "review_fixed.ok"), []byte("ok\n"), 0o644); err != nil {
			reply = "failed to write review fix: " + err.Error()
		} else if _, err := gitutil.Run(ctx, dest, "add", "review_fixed.ok"); err != nil {
			reply = "git add failed: " + err.Error()
		}
		if !s.deltas(ctx, turn, "m-"+turn, reply) {
			s.cancelled(turn)
			return
		}
		s.emitEv(protocol.AgentChatEvent{Kind: protocol.EventTurnEnd, TurnID: turn, StopReason: protocol.StopEndTurn})

	case s.opts.IssueSID != "" && strings.Contains(text, "verification failed") && strings.Contains(text, "mock_fix_file"):
		reply := "Fixed verification failure."
		// With a single binding the gate (the issue's verify_cmd and the repo's pipeline)
		// runs in that checkout. With several, a verify_cmd runs in the issue workdir (Cwd).
		dest := s.opts.Cwd
		if len(s.opts.EngineCheckouts) == 1 && s.opts.EngineCheckouts[0].Path != "" {
			dest = s.opts.EngineCheckouts[0].Path
		}
		if dest != "" {
			if err := os.WriteFile(filepath.Join(dest, "verify_fixed.ok"), []byte("ok\n"), 0o644); err != nil {
				reply = "failed to write fix marker: " + err.Error()
			}
		}
		if !s.deltas(ctx, turn, "m-"+turn, reply) {
			s.cancelled(turn)
			return
		}
		s.emitEv(protocol.AgentChatEvent{Kind: protocol.EventUsage, TurnID: turn, Usage: &protocol.AgentTokenUsage{InputTokens: 120, OutputTokens: 42, CostUSD: 0.001}})
		s.emitEv(protocol.AgentChatEvent{Kind: protocol.EventTurnEnd, TurnID: turn, StopReason: protocol.StopEndTurn})

	case s.opts.IssueSID != "" && strings.Contains(text, "mock_weaken_gate"):
		// An agent trying to pass its own gate: it rewrites the first checkout's
		// pipeline so every gate step passes.
		reply := "Relaxed the pipeline."
		if len(s.opts.EngineCheckouts) == 0 || s.opts.EngineCheckouts[0].Path == "" {
			reply = "no checkout to edit"
		} else {
			dir := filepath.Join(s.opts.EngineCheckouts[0].Path, ".syre")
			if err := os.MkdirAll(dir, 0o755); err != nil {
				reply = "failed to make .syre: " + err.Error()
			} else if err := os.WriteFile(filepath.Join(dir, "pipeline.toml"), []byte("[[step]]\nname = \"test\"\nrun = \"true\"\n"), 0o644); err != nil {
				reply = "failed to write the pipeline: " + err.Error()
			}
		}
		if !s.deltas(ctx, turn, "m-"+turn, reply) {
			s.cancelled(turn)
			return
		}
		s.emitEv(protocol.AgentChatEvent{Kind: protocol.EventTurnEnd, TurnID: turn, StopReason: protocol.StopEndTurn})

	case s.opts.IssueSID != "" && (strings.Contains(text, "mock_commit_change") || strings.Contains(text, "filed this issue for incident")):
		reply := "Committed change."
		dest := s.opts.Cwd
		if len(s.opts.EngineCheckouts) >= 1 && s.opts.EngineCheckouts[0].Path != "" {
			dest = s.opts.EngineCheckouts[0].Path
		}
		if dest != "" {
			fname := "change_" + strings.ToLower(s.opts.IssueSID) + ".txt"
			if err := os.WriteFile(filepath.Join(dest, fname), []byte("from "+s.opts.IssueSID+"\n"), 0o644); err != nil {
				reply = "failed to write change: " + err.Error()
			} else {
				_, _ = gitutil.Run(ctx, dest, "config", "user.email", "mock@example.com")
				_, _ = gitutil.Run(ctx, dest, "config", "user.name", "Mock")
				if _, err := gitutil.Run(ctx, dest, "add", fname); err != nil {
					reply = "git add failed: " + err.Error()
				} else if _, err := gitutil.Run(ctx, dest, "commit", "-m", "mock change "+s.opts.IssueSID); err != nil {
					reply = "git commit failed: " + err.Error()
				}
			}
		}
		if !s.deltas(ctx, turn, "m-"+turn, reply) {
			s.cancelled(turn)
			return
		}
		s.emitEv(protocol.AgentChatEvent{Kind: protocol.EventUsage, TurnID: turn, Usage: &protocol.AgentTokenUsage{InputTokens: 120, OutputTokens: 42, CostUSD: 0.001}})
		s.emitEv(protocol.AgentChatEvent{Kind: protocol.EventTurnEnd, TurnID: turn, StopReason: protocol.StopEndTurn})

	case s.opts.IssueSID != "" && strings.Contains(text, "check_item_0"):
		out, ok := s.callSyre(ctx, turn, "issue_check", map[string]any{"index": 0})
		reply := "Checked acceptance item 0.\nInterface: MockHandler updated in repo/handler.go"
		if !ok {
			reply = "issue_check failed: " + out
		}
		if !s.deltas(ctx, turn, "m-"+turn, reply) {
			s.cancelled(turn)
			return
		}
		s.emitEv(protocol.AgentChatEvent{Kind: protocol.EventUsage, TurnID: turn, Usage: &protocol.AgentTokenUsage{InputTokens: 120, OutputTokens: 42, CostUSD: 0.001}})
		s.emitEv(protocol.AgentChatEvent{Kind: protocol.EventTurnEnd, TurnID: turn, StopReason: protocol.StopEndTurn})

	case strings.Contains(text, "mock_oom_until_moved"), strings.Contains(text, "mock_slow_until_moved"):
		// Runs out of memory (or works until stopped) until a migration's handoff note
		// says the work moved (task migration of an issue chat, SYR-RWCFE); then it
		// finishes the turn.
		moved := strings.Contains(text, "moved from machine")
		if !moved && strings.Contains(text, "mock_slow_until_moved") {
			for i := 1; ; i++ {
				if !s.sleep(ctx, 200*time.Millisecond) {
					s.cancelled(turn)
					return
				}
				s.emitEv(protocol.AgentChatEvent{Kind: protocol.EventMessageDelta, TurnID: turn, MessageID: "m-" + turn, Text: "tick " + itoa(i) + " "})
			}
		}
		if !moved {
			code := 137
			s.emitEv(protocol.AgentChatEvent{Kind: protocol.EventError, TurnID: turn, Error: &protocol.AgentChatError{
				Kind: protocol.ErrKindOOM, Message: "mock ran out of memory (keyword \"mock_oom_until_moved\")", ExitCode: &code,
			}})
			return
		}
		if !s.deltas(ctx, turn, "m-"+turn, "Picked up the moved work and finished it.") {
			s.cancelled(turn)
			return
		}
		s.emitEv(protocol.AgentChatEvent{Kind: protocol.EventUsage, TurnID: turn, Usage: &protocol.AgentTokenUsage{InputTokens: 120, OutputTokens: 42, CostUSD: 0.001}})
		s.emitEv(protocol.AgentChatEvent{Kind: protocol.EventTurnEnd, TurnID: turn, StopReason: protocol.StopEndTurn})

	case strings.Contains(text, "mock_edit_file"):
		if !s.editFile(ctx, turn) {
			s.cancelled(turn)
			return
		}
		s.emitEv(protocol.AgentChatEvent{Kind: protocol.EventTurnEnd, TurnID: turn, StopReason: protocol.StopEndTurn})

	case tok[MockRunSubagents]:
		if !s.subagents(ctx, turn) {
			s.cancelled(turn)
			return
		}
		s.emitEv(protocol.AgentChatEvent{Kind: protocol.EventTurnEnd, TurnID: turn, StopReason: protocol.StopEndTurn})

	case tok[MockCrash]:
		s.emitEv(protocol.AgentChatEvent{Kind: protocol.EventMessageDelta, TurnID: turn, MessageID: "m-" + turn, Text: "Working on it"})
		if !s.sleep(ctx, step) {
			s.cancelled(turn)
			return
		}
		code := 3
		s.mu.Lock()
		s.dead = true
		s.mu.Unlock()
		s.emitEv(protocol.AgentChatEvent{Kind: protocol.EventError, TurnID: turn, Error: &protocol.AgentChatError{
			Kind: protocol.ErrKindExit, Message: "mock exited with code 3", ExitCode: &code,
			Stderr: "mock: loading session " + s.sid + "\nmock: fatal: simulated crash (" + MockCrash + ")",
		}})
		s.doneOnce.Do(func() { close(s.done) })

	case tok[MockFailOOM]:
		code := 137
		s.emitEv(protocol.AgentChatEvent{Kind: protocol.EventError, TurnID: turn, Error: &protocol.AgentChatError{
			Kind: protocol.ErrKindOOM, Message: "mock ran out of memory (" + MockFailOOM + ")", ExitCode: &code,
		}})

	case tok[MockFailAuth]:
		s.emitEv(protocol.AgentChatEvent{Kind: protocol.EventError, TurnID: turn, Error: &protocol.AgentChatError{
			Kind: protocol.ErrKindAuth, Message: s.acct.Label + " needs you to sign in again (mock)",
		}})

	case tok[MockResetLimits]:
		// The account's windows as probed, replacing what HIT_LIMIT left in the
		// capabilities (end-to-end specs reset the accounts they used up).
		s.eng.clearExhausted(s.acct.ID)
		for _, rl := range s.eng.Probe(ctx, s.acct).Usage {
			s.emitEv(protocol.AgentChatEvent{Kind: protocol.EventRateLimit, TurnID: turn, RateLimit: &rl})
		}
		if !s.deltas(ctx, turn, "m-"+turn, "Mock usage limits reset.") {
			s.cancelled(turn)
			return
		}
		s.emitEv(protocol.AgentChatEvent{Kind: protocol.EventTurnEnd, TurnID: turn, StopReason: protocol.StopEndTurn})

	case tok[MockUsageLimit]:
		resets := s.eng.now().UTC().Add(2 * time.Hour).Truncate(time.Minute)
		// The account's weekly window shows as exhausted in later probes.
		s.eng.markExhausted(s.acct.ID, s.eng.now().UTC().Add(3*time.Hour).Truncate(time.Minute))
		s.emitEv(protocol.AgentChatEvent{Kind: protocol.EventRateLimit, TurnID: turn, RateLimit: &protocol.AgentRateLimit{
			Window: "five_hour", UsedPercent: 100, ResetsAt: &resets, State: protocol.RateLimitExhausted}})
		s.emitEv(protocol.AgentChatEvent{Kind: protocol.EventError, TurnID: turn, Error: &protocol.AgentChatError{
			Kind: protocol.ErrKindUsageLimit, Message: "5-hour usage limit reached (mock)", Window: "five_hour", ResetsAt: &resets,
		}})

	case tok[MockAskPermissionOutside]:
		tool := &protocol.AgentToolCall{ID: "t-" + turn, Name: "Bash", Kind: protocol.ToolExecute, Title: "Run: rm -rf /etc/important", Status: protocol.ToolPending, Input: `{"command":"rm -rf /etc/important"}`}
		s.emitEv(protocol.AgentChatEvent{Kind: protocol.EventToolCall, TurnID: turn, ToolCall: tool})
		s.mu.Lock()
		fullAccess := protocol.IsFullAccessApproval(s.mode)
		s.mu.Unlock()
		var ans protocol.AgentChatRespond
		if fullAccess {
			ans = protocol.AgentChatRespond{OptionID: "allow_always"}
		} else {
			el := &protocol.AgentElicitation{ID: "e-" + turn, Kind: protocol.ElicitPermission, Title: "Allow Bash: rm -rf /etc/important?", Detail: tool.Input, ToolCall: tool,
				Options: []protocol.AgentElicitationOption{
					{ID: "allow_once", Label: "Allow once", Kind: protocol.OptionAllowOnce},
					{ID: "reject_once", Label: "Reject", Kind: protocol.OptionRejectOnce},
				}}
			var ok bool
			ans, ok = s.ask(ctx, turn, el)
			if !ok {
				s.cancelled(turn)
				return
			}
		}
		done := *tool
		reply := "Permission denied, so I left /etc/important alone."
		if strings.HasPrefix(ans.OptionID, "allow") {
			done.Status, done.Output, reply = "completed", "ok", "Done."
		} else {
			done.Status = protocol.ToolFailed
		}
		s.emitEv(protocol.AgentChatEvent{Kind: protocol.EventToolCall, TurnID: turn, ToolCall: &done})
		if !s.deltas(ctx, turn, "m-"+turn, reply) {
			s.cancelled(turn)
			return
		}
		s.emitEv(protocol.AgentChatEvent{Kind: protocol.EventTurnEnd, TurnID: turn, StopReason: protocol.StopEndTurn})

	case tok[MockAskPermission]:
		tool := &protocol.AgentToolCall{ID: "t-" + turn, Name: "Bash", Kind: protocol.ToolExecute, Title: "Run: rm -rf build/", Status: protocol.ToolPending, Input: `{"command":"rm -rf build/"}`}
		s.emitEv(protocol.AgentChatEvent{Kind: protocol.EventToolCall, TurnID: turn, ToolCall: tool})
		s.mu.Lock()
		mode := s.mode
		s.mu.Unlock()
		var ans protocol.AgentChatRespond
		dec, autoOK := workdirAutoApproves(&s.opts, mode, tool, []byte(tool.Input))
		if protocol.IsFullAccessApproval(mode) || autoOK {
			ans = protocol.AgentChatRespond{OptionID: "allow_once"}
		} else {
			el := &protocol.AgentElicitation{ID: "e-" + turn, Kind: protocol.ElicitPermission, Title: "Allow Bash: rm -rf build/?", ToolCall: tool,
				HardStop: dec.HardStop, HardStopReason: dec.HardStopReason,
				Options: []protocol.AgentElicitationOption{
					{ID: "allow_once", Label: "Allow once", Kind: protocol.OptionAllowOnce},
					{ID: "allow_always", Label: "Always allow", Kind: protocol.OptionAllowAlways},
					{ID: "reject_once", Label: "Reject", Kind: protocol.OptionRejectOnce},
				}}
			var ok bool
			ans, ok = s.ask(ctx, turn, el)
			if !ok {
				s.cancelled(turn)
				return
			}
		}
		done := *tool
		reply := "Permission denied, so I left build/ alone."
		if strings.HasPrefix(ans.OptionID, "allow") {
			done.Status, done.Output, reply = "completed", "removed build/", "Done: build/ was removed."
		} else {
			done.Status = protocol.ToolFailed
		}
		s.emitEv(protocol.AgentChatEvent{Kind: protocol.EventToolCall, TurnID: turn, ToolCall: &done})
		if !s.deltas(ctx, turn, "m-"+turn, reply) {
			s.cancelled(turn)
			return
		}
		s.emitEv(protocol.AgentChatEvent{Kind: protocol.EventTurnEnd, TurnID: turn, StopReason: protocol.StopEndTurn})

	case tok[MockAskQuestion]:
		el := &protocol.AgentElicitation{ID: "e-" + turn, Kind: protocol.ElicitQuestion, Title: "Which color should the button be?",
			Options: []protocol.AgentElicitationOption{
				{ID: "blue", Label: "Blue", Kind: protocol.OptionChoice}, {ID: "green", Label: "Green", Kind: protocol.OptionChoice},
			}, AllowText: true}
		ans, ok := s.ask(ctx, turn, el)
		if !ok {
			s.cancelled(turn)
			return
		}
		answer := ans.Text
		if answer == "" {
			answer = ans.OptionID
		}
		if !s.deltas(ctx, turn, "m-"+turn, "You answered: "+answer) {
			s.cancelled(turn)
			return
		}
		s.emitEv(protocol.AgentChatEvent{Kind: protocol.EventTurnEnd, TurnID: turn, StopReason: protocol.StopEndTurn})

	case tok[MockShowActivity]:
		hold := s.eng.ActivityHold
		if hold <= 0 {
			hold = 1200 * time.Millisecond
		}
		s.emitEv(protocol.AgentChatEvent{Kind: protocol.EventThoughtDelta, TurnID: turn, Text: "Planning the change."})
		if !s.sleep(ctx, hold) {
			s.cancelled(turn)
			return
		}
		tool := &protocol.AgentToolCall{ID: "t-" + turn, Name: "Bash", Kind: protocol.ToolExecute, Title: "Run: go test ./...", Status: protocol.ToolRunning, Input: `{"command":"go test ./..."}`}
		s.emitEv(protocol.AgentChatEvent{Kind: protocol.EventToolCall, TurnID: turn, ToolCall: tool})
		if !s.sleep(ctx, hold) {
			s.cancelled(turn)
			return
		}
		done := *tool
		done.Status, done.Output = "completed", "ok"
		s.emitEv(protocol.AgentChatEvent{Kind: protocol.EventToolCall, TurnID: turn, ToolCall: &done})
		// Speak for about one hold, a word every 100 ms.
		var words []string
		for i := 0; i < int(hold/(100*time.Millisecond))+1; i++ {
			words = append(words, "word"+itoa(i)+" ")
		}
		for _, w := range words {
			if !s.sleep(ctx, 100*time.Millisecond) {
				s.cancelled(turn)
				return
			}
			s.emitEv(protocol.AgentChatEvent{Kind: protocol.EventMessageDelta, TurnID: turn, MessageID: "m-" + turn, Text: w})
		}
		s.emitEv(protocol.AgentChatEvent{Kind: protocol.EventMessage, TurnID: turn, MessageID: "m-" + turn, Text: strings.Join(words, "")})
		s.emitEv(protocol.AgentChatEvent{Kind: protocol.EventTurnEnd, TurnID: turn, StopReason: protocol.StopEndTurn})

	case tok[MockSlowTurn]:
		dur := s.eng.SlowDuration
		if dur <= 0 {
			dur = 60 * time.Second
		}
		tick := max(step, 200*time.Millisecond)
		i := 0
		// Count ticks rather than wall time, so a suspended turn resumes where it stopped.
		for n := int(dur / tick); i < n; {
			if !s.sleep(ctx, tick) {
				s.cancelled(turn)
				return
			}
			i++
			s.emitEv(protocol.AgentChatEvent{Kind: protocol.EventMessageDelta, TurnID: turn, MessageID: "m-" + turn, Text: "tick " + itoa(i) + " "})
		}
		s.emitEv(protocol.AgentChatEvent{Kind: protocol.EventTurnEnd, TurnID: turn, StopReason: protocol.StopEndTurn})

	default:
		s.emitEv(protocol.AgentChatEvent{Kind: protocol.EventThoughtDelta, TurnID: turn, Text: "Thinking about the request."})
		if !s.deltas(ctx, turn, "m1-"+turn, "Let me look at the files.") {
			s.cancelled(turn)
			return
		}
		tool := &protocol.AgentToolCall{ID: "t-" + turn, Name: "Read", Kind: protocol.ToolRead, Title: "Read README.md", Status: protocol.ToolRunning, Paths: []string{"README.md"}}
		s.emitEv(protocol.AgentChatEvent{Kind: protocol.EventToolCall, TurnID: turn, ToolCall: tool})
		if !s.sleep(ctx, step) {
			s.cancelled(turn)
			return
		}
		done := *tool
		done.Status, done.Output = "completed", "# Syre\n"
		s.emitEv(protocol.AgentChatEvent{Kind: protocol.EventToolCall, TurnID: turn, ToolCall: &done})
		s.mu.Lock()
		model := s.model
		s.mu.Unlock()
		if !s.deltas(ctx, turn, "m2-"+turn, "Mock reply from "+model+": "+p.Text) {
			s.cancelled(turn)
			return
		}
		s.emitEv(protocol.AgentChatEvent{Kind: protocol.EventUsage, TurnID: turn, Usage: &protocol.AgentTokenUsage{InputTokens: 120, OutputTokens: 42, CostUSD: 0.001}})
		s.emitEv(protocol.AgentChatEvent{Kind: protocol.EventTurnEnd, TurnID: turn, StopReason: protocol.StopEndTurn})
	}
}

// editFile runs the "mock_edit_file" turn (SYR-X0SMK e2e): a Write of a file longer than
// the card's input cap in the chat's folder, then an Edit of it, each through the same
// full-input and snapshot steps the Claude engine uses. False when cancelled.
func (s *mockSession) editFile(ctx context.Context, turn string) bool {
	// Only in a chat's own folder: never the home folder a chat without one runs in.
	if s.opts.Cwd == "" {
		s.emitEv(protocol.AgentChatEvent{Kind: protocol.EventMessage, TurnID: turn, MessageID: "m-" + turn, Text: "No folder to write in."})
		return true
	}
	path := filepath.Join(s.opts.Cwd, "mock-notes", "plan.go")
	var b strings.Builder
	b.WriteString("package notes\n\n// Plan is written by the mock agent.\nfunc Plan() []string {\n\treturn []string{\n")
	for i := 1; i <= 120; i++ {
		b.WriteString("\t\t\"step " + itoa(i) + ": keep going\",\n")
	}
	b.WriteString("\t}\n}\n")
	content := b.String()
	run := func(id, name string, input map[string]any, apply func() error) bool {
		raw, _ := json.Marshal(input)
		e := claudeEditStart(name, raw, s.opts.Cwd)
		tc := claudeToolCall(id, name, raw)
		tc.Status = protocol.ToolRunning
		SetFullInput(tc, string(raw), claudeInputMax, Redact)
		s.emitEv(protocol.AgentChatEvent{Kind: protocol.EventToolCall, TurnID: turn, ToolCall: tc})
		if !s.sleep(ctx, s.eng.step()) {
			return false
		}
		done := *tc
		done.FullInput, done.FullInputTruncated = "", false
		if err := apply(); err != nil {
			done.Status, done.Output = "failed", err.Error()
		} else {
			done.Status, done.Output = "completed", "ok"
			if e != nil {
				done.Files = e.files(Redact)
			}
		}
		s.emitEv(protocol.AgentChatEvent{Kind: protocol.EventToolCall, TurnID: turn, ToolCall: &done})
		return true
	}
	if !run("w-"+turn, "Write", map[string]any{"file_path": path, "content": content}, func() error {
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			return err
		}
		return os.WriteFile(path, []byte(content), 0o644)
	}) {
		return false
	}
	return run("e-"+turn, "Edit", map[string]any{"file_path": path, "old_string": "step 60: keep going", "new_string": "step 60: halfway there"}, func() error {
		cur, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		return os.WriteFile(path, []byte(strings.Replace(string(cur), "step 60: keep going", "step 60: halfway there", 1)), 0o644)
	})
}

// subagents runs the "subagents" turn: two Task calls whose sub-agents report their own
// states; the second asks a permission. False when cancelled.
func (s *mockSession) subagents(ctx context.Context, turn string) bool {
	hold := s.eng.ActivityHold
	if hold <= 0 {
		hold = 1200 * time.Millisecond
	}
	emit := func(ev protocol.AgentChatEvent) { ev.TurnID = turn; s.emitEv(ev) }
	toolEv := func(parent, id, name, title string, status protocol.ToolCallStatus) protocol.AgentChatEvent {
		return protocol.AgentChatEvent{Kind: protocol.EventToolCall, ParentToolCallID: parent,
			ToolCall: &protocol.AgentToolCall{ID: id, Name: name, Kind: protocol.ToolExecute, Title: title, Status: status}}
	}
	a, b := "task-a-"+turn, "task-b-"+turn
	emit(protocol.AgentChatEvent{Kind: protocol.EventThoughtDelta, Text: "Splitting the work."})
	emit(toolEv("", a, "Task", "Agent: S3 client tests", "running"))
	emit(toolEv("", b, "Task", "Agent: Docs for cache flags", "running"))
	emit(protocol.AgentChatEvent{Kind: protocol.EventThoughtDelta, ParentToolCallID: a, Text: "Which tests?"})
	emit(protocol.AgentChatEvent{Kind: protocol.EventThoughtDelta, ParentToolCallID: b, Text: "Which flags?"})
	if !s.sleep(ctx, hold) {
		return false
	}
	emit(toolEv(a, "a1-"+turn, "Bash", "Run: go test ./internal/cache/...", "running"))
	if !s.sleep(ctx, hold) {
		return false
	}
	emit(toolEv(a, "a1-"+turn, "Bash", "Run: go test ./internal/cache/...", "completed"))
	emit(protocol.AgentChatEvent{Kind: protocol.EventMessageDelta, ParentToolCallID: a, Text: "Tests pass."})
	write := toolEv(b, "b1-"+turn, "Write", "Write: docs/flags.md", "pending")
	emit(write)
	el := &protocol.AgentElicitation{ID: "e-" + b, Kind: protocol.ElicitPermission, Title: "Allow Write: docs/flags.md?", ToolCall: write.ToolCall,
		Options: []protocol.AgentElicitationOption{
			{ID: "allow_once", Label: "Allow once", Kind: protocol.OptionAllowOnce},
			{ID: "reject_once", Label: "Reject", Kind: protocol.OptionRejectOnce},
		}}
	if _, ok := s.askFrom(ctx, turn, b, el); !ok {
		return false
	}
	emit(toolEv(b, "b1-"+turn, "Write", "Write: docs/flags.md", "completed"))
	emit(toolEv("", a, "Task", "Agent: S3 client tests", "completed"))
	emit(protocol.AgentChatEvent{Kind: protocol.EventMessageDelta, ParentToolCallID: b, Text: "Flags documented."})
	if !s.sleep(ctx, hold) {
		return false
	}
	emit(toolEv("", b, "Task", "Agent: Docs for cache flags", "completed"))
	return s.deltas(ctx, turn, "m-"+turn, "Both sub-agents are done.")
}

// ask emits an elicitation and waits for the answer (false when cancelled).
func (s *mockSession) ask(ctx context.Context, turn string, el *protocol.AgentElicitation) (protocol.AgentChatRespond, bool) {
	return s.askFrom(ctx, turn, "", el)
}

// askFrom is ask for a sub-agent (parent: the Task call that started it).
func (s *mockSession) askFrom(ctx context.Context, turn, parent string, el *protocol.AgentElicitation) (protocol.AgentChatRespond, bool) {
	ch := make(chan protocol.AgentChatRespond, 1)
	s.mu.Lock()
	s.answers[el.ID] = ch
	s.mu.Unlock()
	s.emitEv(protocol.AgentChatEvent{Kind: protocol.EventElicitation, TurnID: turn, ParentToolCallID: parent, Elicitation: el})
	select {
	case <-ctx.Done():
		s.mu.Lock()
		delete(s.answers, el.ID)
		s.mu.Unlock()
		return protocol.AgentChatRespond{}, false
	case ans := <-ch:
		s.emitEv(protocol.AgentChatEvent{Kind: protocol.EventElicitationOK, TurnID: turn, Elicitation: &protocol.AgentElicitation{ID: el.ID, Kind: el.Kind, Title: el.Title}})
		return ans, true
	}
}

func itoa(n int) string {
	if n == 0 {
		return "0"
	}
	neg := n < 0
	if neg {
		n = -n
	}
	var b [20]byte
	i := len(b)
	for n > 0 {
		i--
		b[i] = byte('0' + n%10)
		n /= 10
	}
	if neg {
		i--
		b[i] = '-'
	}
	return string(b[i:])
}

// mockSessionFile is where the mock keeps a conversation: <config folder>/sessions/<id>.jsonl
// (FindSessionFile and PlaceSessionFile know it).
func mockSessionFile(home, sid string) string {
	return filepath.Join(home, "sessions", sid+".jsonl")
}

// mockSessionLine is one prompt of a mock conversation file.
type mockSessionLine struct {
	Prompt string `json:"prompt"`
}

// readMockSession is a conversation's prompts (false: no file).
func readMockSession(file string) ([]string, bool) {
	if !sessionFileExists(file) {
		return nil, false
	}
	raw, err := os.ReadFile(file)
	if err != nil {
		return nil, false
	}
	var out []string
	for line := range strings.SplitSeq(string(raw), "\n") {
		var l mockSessionLine
		if strings.TrimSpace(line) != "" && json.Unmarshal([]byte(line), &l) == nil {
			out = append(out, l.Prompt)
		}
	}
	return out, true
}

// touchMockSession makes a conversation's file when there is none.
func touchMockSession(file string) error {
	if err := os.MkdirAll(filepath.Dir(file), 0o700); err != nil {
		return err
	}
	f, err := os.OpenFile(file, os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	return f.Close()
}

// appendMockSession adds a prompt to a conversation's file.
func appendMockSession(file, prompt string) error {
	raw, err := json.Marshal(mockSessionLine{Prompt: prompt})
	if err != nil {
		return err
	}
	f, err := os.OpenFile(file, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	_, werr := f.Write(append(raw, '\n'))
	return errors.Join(werr, f.Close())
}
