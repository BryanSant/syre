package chat

import (
	"context"
	"errors"
	"io"
	"strings"

	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/worker/launch"
)

// Stall handling directives (docs/design/stall-handling.md). They run real processes, so
// syred's process sampling sees a command's CPU and I/O as it would an agent's:
//
//	HANG_INERT        a foreground command (Bash) that blocks the turn in an inert child
//	                  (no CPU, no I/O) until the turn is cancelled
//	HANG_POLLING      the same with a child that keeps doing I/O (a polling loop)
//	LEAVE_SILENT_JOB  starts an inert background shell and ends the turn, leaving it
//	DECLARE_WAIT_CI   calls Syre's wait_for on the CI checks of PR 12 of repo "stallrepo"
//	                  (2 h timeout) and ends the turn; Syre's wake message gets a reply
//
// and two that set how the session answers Syre's stall notes later on (a note is a
// "[Syre]" message naming waiting_on):
//
//	DECLARE_ON_PROD   answers with waiting_on ("the release build", 60 minutes)
//	IGNORE_PRODS      answers with a plain message and declares nothing
//
// Without either, a note in a session that left a job behind stops the job (the session
// acts); otherwise it gets the default reply.
const (
	MockHangInert     = "HANG_INERT"
	MockHangPolling   = "HANG_POLLING"
	MockLeaveJob      = "LEAVE_SILENT_JOB"
	MockDeclareWaitCI = "DECLARE_WAIT_CI"
	MockDeclareOnProd = "DECLARE_ON_PROD"
	MockIgnoreProds   = "IGNORE_PRODS"
)

// mockStallNote reports a stall note from Syre (sent as a new turn or steered in).
func mockStallNote(text string) bool {
	return strings.HasPrefix(text, "[Syre]") && strings.Contains(text, "waiting_on")
}

// mockWake reports Syre's wake message after a wait_for.
func mockWake(text string) bool {
	return strings.HasPrefix(text, "[Syre]") && strings.Contains(text, "wait_for")
}

// remembered reports whether an earlier prompt of this session carried directive.
func (s *mockSession) remembered(directive string) bool {
	s.eng.mu.Lock()
	defer s.eng.mu.Unlock()
	for _, p := range s.eng.memory[s.sid] {
		if mockTokens(p)[directive] {
			return true
		}
	}
	return false
}

// ProcessID is the root of the processes a stall directive runs, 0 when none runs
// (ProcessIDer): syred samples their CPU and I/O as an agent's commands.
func (s *mockSession) ProcessID() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, p := range []*Proc{s.cmdProc, s.jobProc} {
		if p != nil && !p.Exited() && p.Cmd.Process != nil {
			return p.Cmd.Process.Pid
		}
	}
	return 0
}

// startHelper runs argv in its own process group.
func (s *mockSession) startHelper(argv []string) (*Proc, error) {
	p, err := StartProc(ProcSpec{Binary: argv[0], Args: argv[1:], Dir: s.opts.Cwd})
	if err != nil {
		return nil, err
	}
	go func() { _, _ = io.Copy(io.Discard, p.Stdout) }() // a full pipe would block it
	_ = p.Stdin.Close()
	return p, nil
}

// killHelper ends a helper's whole tree at once (the outer shell first would orphan
// its command).
func killHelper(p *Proc) {
	launch.KillGroup(p.Cmd, true)
	p.Kill(0)
}

// runStallTurn runs a stall directive or answers a stall note; false when p is neither.
func (s *mockSession) runStallTurn(ctx context.Context, p protocol.AgentChatPrompt, tok map[string]bool) bool {
	turn := p.TurnID
	switch {
	case mockStallNote(p.Text):
		s.answerNote(ctx, turn)
		return true
	case mockWake(p.Text):
		if !s.deltas(ctx, turn, "m-"+turn, "Woken by Syre: picking the work up again.") {
			s.cancelled(turn)
			return true
		}
		s.emitEv(protocol.AgentChatEvent{Kind: protocol.EventTurnEnd, TurnID: turn, StopReason: protocol.StopEndTurn})
		return true
	case tok[MockHangInert], tok[MockHangPolling]:
		kind := "inert"
		if tok[MockHangPolling] {
			kind = "polling"
		}
		s.hang(ctx, turn, kind)
		return true
	case tok[MockLeaveJob]:
		command := mockHelperCommand("inert")
		proc, err := s.startHelper(mockHelperArgv(command))
		if err != nil {
			s.emitEv(protocol.AgentChatEvent{Kind: protocol.EventError, TurnID: turn, Error: &protocol.AgentChatError{Kind: protocol.ErrKindOther, Message: "mock job: " + err.Error()}})
			return true
		}
		s.mu.Lock()
		s.jobProc = proc
		s.mu.Unlock()
		tc := &protocol.AgentToolCall{ID: "job-" + turn, Name: "Bash", Kind: protocol.ToolExecute, Title: "Run: " + command + " &", Status: protocol.ToolRunning}
		s.emitEv(protocol.AgentChatEvent{Kind: protocol.EventToolCall, TurnID: turn, ToolCall: tc})
		done := *tc
		done.Status, done.Output = "completed", "started in the background"
		s.emitEv(protocol.AgentChatEvent{Kind: protocol.EventToolCall, TurnID: turn, ToolCall: &done})
		if !s.deltas(ctx, turn, "m-"+turn, "The job runs in the background; I will check on it when it finishes.") {
			s.cancelled(turn)
			return true
		}
		s.emitEv(protocol.AgentChatEvent{Kind: protocol.EventTurnEnd, TurnID: turn, StopReason: protocol.StopEndTurn})
		return true
	case tok[MockDeclareWaitCI]:
		out, ok := s.callSyre(ctx, turn, "wait_for", map[string]any{
			"condition":       map[string]any{"kind": protocol.ConditionCIChecks, "repo": "stallrepo", "pr": 12},
			"timeout_minutes": 120,
			"reason":          "CI checks of PR 12",
		})
		text := "Waiting for CI; Syre will wake me."
		if !ok {
			text = "wait_for failed: " + out
		}
		if !s.deltas(ctx, turn, "m-"+turn, text) {
			s.cancelled(turn)
			return true
		}
		s.emitEv(protocol.AgentChatEvent{Kind: protocol.EventTurnEnd, TurnID: turn, StopReason: protocol.StopEndTurn})
		return true
	}
	return false
}

// answerNote answers a stall note the way the session's earlier directives say.
func (s *mockSession) answerNote(ctx context.Context, turn string) {
	switch {
	case s.remembered(MockDeclareOnProd):
		out, ok := s.callSyre(ctx, turn, "waiting_on", map[string]any{"what": "the release build", "minutes": 60})
		text := "Declared: waiting on the release build."
		if !ok {
			text = "waiting_on failed: " + out
		}
		if !s.deltas(ctx, turn, "m-"+turn, text) {
			s.cancelled(turn)
			return
		}
	case s.remembered(MockIgnoreProds):
		if !s.deltas(ctx, turn, "m-"+turn, "Still waiting, all good.") {
			s.cancelled(turn)
			return
		}
	default:
		s.mu.Lock()
		job := s.jobProc
		s.jobProc = nil
		s.mu.Unlock()
		if job != nil {
			tc := &protocol.AgentToolCall{ID: "kill-" + turn, Name: "Bash", Kind: protocol.ToolExecute, Title: "Run: kill the stuck job", Status: protocol.ToolRunning}
			s.emitEv(protocol.AgentChatEvent{Kind: protocol.EventToolCall, TurnID: turn, ToolCall: tc})
			killHelper(job)
			done := *tc
			done.Status = protocol.ToolCompleted
			s.emitEv(protocol.AgentChatEvent{Kind: protocol.EventToolCall, TurnID: turn, ToolCall: &done})
		}
		if !s.deltas(ctx, turn, "m-"+turn, "Stopped the stuck job.") {
			s.cancelled(turn)
			return
		}
	}
	s.emitEv(protocol.AgentChatEvent{Kind: protocol.EventTurnEnd, TurnID: turn, StopReason: protocol.StopEndTurn})
}

// hang runs a foreground command that blocks the turn until it is cancelled (the
// command's process is ended with the turn, as an agent CLI ends its own child).
func (s *mockSession) hang(ctx context.Context, turn, kind string) {
	command := mockHelperCommand(kind)
	argv := mockHelperArgv(command)
	tc := &protocol.AgentToolCall{ID: "cmd-" + turn, Name: "Bash", Kind: protocol.ToolExecute, Title: "Run: " + command, Status: protocol.ToolRunning,
		Input: `{"command":"` + strings.ReplaceAll(command, `"`, `\"`) + `"}`}
	s.emitEv(protocol.AgentChatEvent{Kind: protocol.EventToolCall, TurnID: turn, ToolCall: tc})
	proc, err := s.startHelper(argv)
	if err != nil {
		s.emitEv(protocol.AgentChatEvent{Kind: protocol.EventError, TurnID: turn, Error: &protocol.AgentChatError{Kind: protocol.ErrKindOther, Message: "mock command: " + err.Error()}})
		return
	}
	s.mu.Lock()
	s.cmdProc = proc
	s.inCommand = true
	s.mu.Unlock()
	select {
	case <-ctx.Done():
	case <-proc.Done():
	}
	killHelper(proc)
	s.mu.Lock()
	s.cmdProc = nil
	s.inCommand = false
	s.mu.Unlock()
	done := *tc
	done.Status = protocol.ToolFailed
	if ctx.Err() == nil {
		done.Status = protocol.ToolCompleted
	}
	s.emitEv(protocol.AgentChatEvent{Kind: protocol.EventToolCall, TurnID: turn, ToolCall: &done})
	if ctx.Err() != nil {
		s.cancelled(turn)
		return
	}
	s.hearSteers(turn)
	s.emitEv(protocol.AgentChatEvent{Kind: protocol.EventTurnEnd, TurnID: turn, StopReason: protocol.StopEndTurn})
}

// Steer queues a message into the running turn (Steerer). The mock takes it in at its
// next step, as a real agent does at its next model request: never while it is blocked in
// a command.
func (s *mockSession) Steer(_ context.Context, p protocol.AgentChatPrompt) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.busy {
		return errMockNoTurn
	}
	s.steers = append(s.steers, p.SteerID)
	return nil
}

// hearSteers reports the queued steers as heard (outside a command).
func (s *mockSession) hearSteers(turn string) {
	s.mu.Lock()
	if s.inCommand || len(s.steers) == 0 {
		s.mu.Unlock()
		return
	}
	ids := s.steers
	s.steers = nil
	s.mu.Unlock()
	for _, id := range ids {
		s.emitEv(protocol.AgentChatEvent{Kind: protocol.EventSteerHeard, TurnID: turn, MessageID: id})
	}
}

var errMockNoTurn = errors.New("no mock turn is running")
