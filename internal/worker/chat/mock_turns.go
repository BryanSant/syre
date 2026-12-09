package chat

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/BryanSant/syre/internal/gitutil"
	"github.com/BryanSant/syre/internal/protocol"
)

// mockTurn is what every scripted turn of run reads: the prompt, the user's own text
// lower-cased, its directive tokens, the user's earlier prompts and the step delay.
type mockTurn struct {
	p       protocol.AgentChatPrompt
	id      string
	text    string
	tok     map[string]bool
	earlier []string
	step    time.Duration
}

// rememberPrompt returns the user's own text of p (a "[Syre]" note the hub prepended
// dropped, as it may quote an earlier prompt) and the prompts the session heard before,
// recording this one in memory and, with a home, in the session file.
func (s *mockSession) rememberPrompt(p protocol.AgentChatPrompt) (string, []string) {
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
	return text, earlier
}

// endTurn emits the turn's normal end.
func (s *mockSession) endTurn(turn string) {
	s.emitEv(protocol.AgentChatEvent{Kind: protocol.EventTurnEnd, TurnID: turn, StopReason: protocol.StopEndTurn})
}

// endIf ends the turn normally when ok, as cancelled otherwise.
func (s *mockSession) endIf(turn string, ok bool) {
	if !ok {
		s.cancelled(turn)
		return
	}
	s.endTurn(turn)
}

// emitUsage emits the fixed token usage the scripted turns report.
func (s *mockSession) emitUsage(turn string) {
	s.emitEv(protocol.AgentChatEvent{Kind: protocol.EventUsage, TurnID: turn, Usage: &protocol.AgentTokenUsage{InputTokens: 120, OutputTokens: 42, CostUSD: 0.001}})
}

// replyEnd streams reply as message "m-<turn>", then (with usage) the usage event, then
// ends the turn; a cancel while streaming ends it as cancelled instead.
func (s *mockSession) replyEnd(ctx context.Context, turn, reply string, usage bool) {
	if !s.deltas(ctx, turn, "m-"+turn, reply) {
		s.cancelled(turn)
		return
	}
	if usage {
		s.emitUsage(turn)
	}
	s.endTurn(turn)
}

// issueDest is the first engine checkout's path when the checkouts qualify (the caller's
// count check, which guarantees a first one) and it has a path, otherwise the chat's
// folder.
func (s *mockSession) issueDest(qualifies bool) string {
	if qualifies && s.opts.EngineCheckouts[0].Path != "" {
		return s.opts.EngineCheckouts[0].Path
	}
	return s.opts.Cwd
}

// conflictsTurn handles an epic's conflict-resolution issue: it keeps both sides of every
// conflict and commits the merge Syre started (mock_files.go).
func (s *mockSession) conflictsTurn(ctx context.Context, t mockTurn) {
	reply := "Resolved the conflicts."
	if err := s.resolveConflicts(ctx); err != nil {
		reply = "resolving failed: " + err.Error()
	}
	s.replyEnd(ctx, t.id, reply, false)
}

// recallTurn replies with the prompts the session heard before this one.
func (s *mockSession) recallTurn(ctx context.Context, t mockTurn) {
	reply := "I remember no earlier prompts."
	if len(t.earlier) > 0 {
		reply = "I remember these prompts: " + strings.Join(t.earlier, " | ")
	}
	s.replyEnd(ctx, t.id, reply, false)
}

// reviewTurn handles cross-review: it requests changes once for issues titled with
// mock_review_changes and approves once the diff shows the fix; either way (and for a
// guide alone) it replies with a Change Guide of the files the prompt lists
// (mock_review.go). A reviewer never edits, even when the work it quotes holds file
// directives.
func (s *mockSession) reviewTurn(ctx context.Context, t mockTurn) {
	reply := "Here is the guide."
	if strings.Contains(t.text, "you are reviewing someone else") {
		reply = "APPROVE\nLooks good."
		if strings.Contains(t.text, "mock_review_changes") && !strings.Contains(t.text, "review_fixed") {
			reply = "CHANGES: add review_fixed.ok (mock_review_fix)"
		}
	}
	reply += "\n" + mockGuide(t.p.Text)
	s.replyEnd(ctx, t.id, reply, false)
}

// fileDirectivesTurn applies the prompt's file directives (mock_files.go).
func (s *mockSession) fileDirectivesTurn(ctx context.Context, t mockTurn) {
	reply := "Edited the files."
	if err := s.applyFileDirectives(ctx, t.p.Text); err != nil {
		reply = "editing failed: " + err.Error()
	}
	s.replyEnd(ctx, t.id, reply, false)
}

// reviewFixTurn addresses a review that requested mock_review_fix: it stages
// review_fixed.ok in the first checkout (or the chat's folder).
func (s *mockSession) reviewFixTurn(ctx context.Context, t mockTurn) {
	reply := "Addressed the review."
	dest := s.issueDest(len(s.opts.EngineCheckouts) > 0)
	if err := os.WriteFile(filepath.Join(dest, "review_fixed.ok"), []byte("ok\n"), 0o644); err != nil {
		reply = "failed to write review fix: " + err.Error()
	} else if _, err := gitutil.Run(ctx, dest, "add", "review_fixed.ok"); err != nil {
		reply = "git add failed: " + err.Error()
	}
	s.replyEnd(ctx, t.id, reply, false)
}

// verifyFixTurn fixes a failed verification by writing verify_fixed.ok where the gate
// runs: with a single binding that checkout (the issue's verify_cmd and the repo's
// pipeline run there), with several the issue workdir (Cwd), where a verify_cmd runs.
func (s *mockSession) verifyFixTurn(ctx context.Context, t mockTurn) {
	reply := "Fixed verification failure."
	if dest := s.issueDest(len(s.opts.EngineCheckouts) == 1); dest != "" {
		if err := os.WriteFile(filepath.Join(dest, "verify_fixed.ok"), []byte("ok\n"), 0o644); err != nil {
			reply = "failed to write fix marker: " + err.Error()
		}
	}
	s.replyEnd(ctx, t.id, reply, true)
}

// weakenGateTurn plays an agent trying to pass its own gate: it rewrites the first
// checkout's pipeline so every gate step passes.
func (s *mockSession) weakenGateTurn(ctx context.Context, t mockTurn) {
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
	s.replyEnd(ctx, t.id, reply, false)
}

// commitChangeTurn commits a change_<issue>.txt in the first checkout (or the chat's
// folder).
func (s *mockSession) commitChangeTurn(ctx context.Context, t mockTurn) {
	reply := "Committed change."
	if dest := s.issueDest(len(s.opts.EngineCheckouts) >= 1); dest != "" {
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
	s.replyEnd(ctx, t.id, reply, true)
}

// checkItemTurn checks the issue's acceptance item 0 through Syre's issue_check tool.
func (s *mockSession) checkItemTurn(ctx context.Context, t mockTurn) {
	out, ok := s.callSyre(ctx, t.id, "issue_check", map[string]any{"index": 0})
	reply := "Checked acceptance item 0.\nInterface: MockHandler updated in repo/handler.go"
	if !ok {
		reply = "issue_check failed: " + out
	}
	s.replyEnd(ctx, t.id, reply, true)
}

// untilMovedTurn runs out of memory (or works until stopped) until a migration's handoff
// note says the work moved (task migration of an issue chat, SYR-RWCFE); then it
// finishes the turn.
func (s *mockSession) untilMovedTurn(ctx context.Context, t mockTurn) {
	turn := t.id
	moved := strings.Contains(t.text, "moved from machine")
	if !moved && strings.Contains(t.text, "mock_slow_until_moved") {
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
	s.replyEnd(ctx, turn, "Picked up the moved work and finished it.", true)
}

// crashTurn starts speaking, then exits with code 3: the session is dead.
func (s *mockSession) crashTurn(ctx context.Context, t mockTurn) {
	turn := t.id
	s.emitEv(protocol.AgentChatEvent{Kind: protocol.EventMessageDelta, TurnID: turn, MessageID: "m-" + turn, Text: "Working on it"})
	if !s.sleep(ctx, t.step) {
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
}

// failOOMTurn fails the turn as out of memory (exit 137).
func (s *mockSession) failOOMTurn(t mockTurn) {
	code := 137
	s.emitEv(protocol.AgentChatEvent{Kind: protocol.EventError, TurnID: t.id, Error: &protocol.AgentChatError{
		Kind: protocol.ErrKindOOM, Message: "mock ran out of memory (" + MockFailOOM + ")", ExitCode: &code,
	}})
}

// failAuthTurn fails the turn as signed out.
func (s *mockSession) failAuthTurn(t mockTurn) {
	s.emitEv(protocol.AgentChatEvent{Kind: protocol.EventError, TurnID: t.id, Error: &protocol.AgentChatError{
		Kind: protocol.ErrKindAuth, Message: s.acct.Label + " needs you to sign in again (mock)",
	}})
}

// resetLimitsTurn emits the account's windows as probed, replacing what HIT_LIMIT left in
// the capabilities (end-to-end specs reset the accounts they used up).
func (s *mockSession) resetLimitsTurn(ctx context.Context, t mockTurn) {
	s.eng.clearExhausted(s.acct.ID)
	for _, rl := range s.eng.Probe(ctx, s.acct).Usage {
		s.emitEv(protocol.AgentChatEvent{Kind: protocol.EventRateLimit, TurnID: t.id, RateLimit: &rl})
	}
	s.replyEnd(ctx, t.id, "Mock usage limits reset.", false)
}

// usageLimitTurn exhausts the five-hour window and fails the turn on it; the account's
// weekly window shows as exhausted in later probes.
func (s *mockSession) usageLimitTurn(t mockTurn) {
	resets := s.eng.now().UTC().Add(2 * time.Hour).Truncate(time.Minute)
	s.eng.markExhausted(s.acct.ID, s.eng.now().UTC().Add(3*time.Hour).Truncate(time.Minute))
	s.emitEv(protocol.AgentChatEvent{Kind: protocol.EventRateLimit, TurnID: t.id, RateLimit: &protocol.AgentRateLimit{
		Window: "five_hour", UsedPercent: 100, ResetsAt: &resets, State: protocol.RateLimitExhausted}})
	s.emitEv(protocol.AgentChatEvent{Kind: protocol.EventError, TurnID: t.id, Error: &protocol.AgentChatError{
		Kind: protocol.ErrKindUsageLimit, Message: "5-hour usage limit reached (mock)", Window: "five_hour", ResetsAt: &resets,
	}})
}

// finishPermission completes tool as the answer allowed it (with output and the allowed
// reply) or rejected it (failed, with the denied reply), then replies and ends the turn.
func (s *mockSession) finishPermission(ctx context.Context, turn string, tool *protocol.AgentToolCall, ans protocol.AgentChatRespond, output, allowed, denied string) {
	done := *tool
	reply := denied
	if strings.HasPrefix(ans.OptionID, "allow") {
		done.Status, done.Output, reply = "completed", output, allowed
	} else {
		done.Status = protocol.ToolFailed
	}
	s.emitEv(protocol.AgentChatEvent{Kind: protocol.EventToolCall, TurnID: turn, ToolCall: &done})
	s.replyEnd(ctx, turn, reply, false)
}

// askPermissionOutsideTurn calls a tool outside the workdir and asks permission for it,
// unless the chat runs with full access.
func (s *mockSession) askPermissionOutsideTurn(ctx context.Context, t mockTurn) {
	turn := t.id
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
	s.finishPermission(ctx, turn, tool, ans, "ok", "Done.", "Permission denied, so I left /etc/important alone.")
}

// askPermissionTurn calls a tool and asks permission for it, unless the chat runs with
// full access or the workdir guard approves it.
func (s *mockSession) askPermissionTurn(ctx context.Context, t mockTurn) {
	turn := t.id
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
	s.finishPermission(ctx, turn, tool, ans, "removed build/", "Done: build/ was removed.", "Permission denied, so I left build/ alone.")
}

// askQuestionTurn asks a question (options and free text) and replies with the answer.
func (s *mockSession) askQuestionTurn(ctx context.Context, t mockTurn) {
	el := &protocol.AgentElicitation{ID: "e-" + t.id, Kind: protocol.ElicitQuestion, Title: "Which color should the button be?",
		Options: []protocol.AgentElicitationOption{
			{ID: "blue", Label: "Blue", Kind: protocol.OptionChoice}, {ID: "green", Label: "Green", Kind: protocol.OptionChoice},
		}, AllowText: true}
	ans, ok := s.ask(ctx, t.id, el)
	if !ok {
		s.cancelled(t.id)
		return
	}
	answer := ans.Text
	if answer == "" {
		answer = ans.OptionID
	}
	s.replyEnd(ctx, t.id, "You answered: "+answer, false)
}

// showActivityTurn walks the activity states slowly enough to see each one
// (ActivityHold per state): thinking, working, speaking, done.
func (s *mockSession) showActivityTurn(ctx context.Context, t mockTurn) {
	turn := t.id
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
	s.endTurn(turn)
}

// slowTurn ticks for SlowDuration (a minute by default). It counts ticks rather than wall
// time, so a suspended turn resumes where it stopped.
func (s *mockSession) slowTurn(ctx context.Context, t mockTurn) {
	dur := s.eng.SlowDuration
	if dur <= 0 {
		dur = 60 * time.Second
	}
	tick := max(t.step, 200*time.Millisecond)
	i := 0
	for n := int(dur / tick); i < n; {
		if !s.sleep(ctx, tick) {
			s.cancelled(t.id)
			return
		}
		i++
		s.emitEv(protocol.AgentChatEvent{Kind: protocol.EventMessageDelta, TurnID: t.id, MessageID: "m-" + t.id, Text: "tick " + itoa(i) + " "})
	}
	s.endTurn(t.id)
}

// defaultTurn is the turn without a directive: a thought, a reply, a Read of README.md,
// then a reply quoting the prompt and the model, usage and the end.
func (s *mockSession) defaultTurn(ctx context.Context, t mockTurn) {
	turn := t.id
	s.emitEv(protocol.AgentChatEvent{Kind: protocol.EventThoughtDelta, TurnID: turn, Text: "Thinking about the request."})
	if !s.deltas(ctx, turn, "m1-"+turn, "Let me look at the files.") {
		s.cancelled(turn)
		return
	}
	tool := &protocol.AgentToolCall{ID: "t-" + turn, Name: "Read", Kind: protocol.ToolRead, Title: "Read README.md", Status: protocol.ToolRunning, Paths: []string{"README.md"}}
	s.emitEv(protocol.AgentChatEvent{Kind: protocol.EventToolCall, TurnID: turn, ToolCall: tool})
	if !s.sleep(ctx, t.step) {
		s.cancelled(turn)
		return
	}
	done := *tool
	done.Status, done.Output = "completed", "# Syre\n"
	s.emitEv(protocol.AgentChatEvent{Kind: protocol.EventToolCall, TurnID: turn, ToolCall: &done})
	s.mu.Lock()
	model := s.model
	s.mu.Unlock()
	if !s.deltas(ctx, turn, "m2-"+turn, "Mock reply from "+model+": "+t.p.Text) {
		s.cancelled(turn)
		return
	}
	s.emitUsage(turn)
	s.endTurn(turn)
}
