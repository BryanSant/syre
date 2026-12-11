package observed

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/BryanSant/syre/internal/audit"
	"github.com/BryanSant/syre/internal/cause"
	"github.com/BryanSant/syre/internal/hubchat"
	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/shellquote"
	"github.com/BryanSant/syre/internal/store"
)

const (
	releaseRPCTimeout = 60 * time.Second
	// releaseHintTimeout bounds asking a machine for a released session's CLI resume hint.
	releaseHintTimeout = 10 * time.Second
)

// ReleaseChatResult reports the released session's details and optional CLI hint.
type ReleaseChatResult struct {
	OK         bool                `json:"ok"`
	ChatID     string              `json:"chat_id"`
	ChatSID    string              `json:"chat_sid,omitempty"`
	Status     protocol.ChatStatus `json:"status,omitempty"`
	SessionID  string              `json:"session_id,omitempty"`
	Cwd        string              `json:"cwd,omitempty"`
	Agent      string              `json:"agent,omitempty"`
	CLICommand string              `json:"cli_command,omitempty"`
	Env        map[string]string   `json:"env,omitempty"`
	Conflict   bool                `json:"conflict,omitzero"`
	Reason     string              `json:"reason,omitempty"`
}

// --- Release & Re-adopt (managed Agent Chat) -------------------------------------------

// Release closes a managed Agent Chat's engine, unmarks its AgentSessionID from the
// worker's observed ManagedSet, marks the chat released, and returns generic + optional
// CLI resume hints. Releasing a busy chat without force returns 409 Conflict so the UI
// can ask for inline confirmation.
func (s *Service) Release(ctx context.Context, chatID string, force bool) (ReleaseChatResult, int, error) {
	cs, err := s.d.Store.GetChatSession(ctx, chatID)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return ReleaseChatResult{}, http.StatusNotFound, err
		}
		return ReleaseChatResult{}, http.StatusInternalServerError, err
	}
	if cs.Backend != store.ChatBackendAgent {
		return ReleaseChatResult{}, http.StatusBadRequest, errors.New("only agent chats can be released")
	}
	if cs.AgentSessionID == "" {
		return ReleaseChatResult{}, http.StatusBadRequest, errors.New("this chat has no agent session to release yet")
	}
	if cs.Status == protocol.ChatStatusReleased {
		res, err := s.ReleaseHint(ctx, cs.ID)
		if err != nil {
			return ReleaseChatResult{}, http.StatusInternalServerError, err
		}
		return res, http.StatusOK, nil
	}
	busy := cs.Status.Busy() || cs.Status == protocol.ChatStatusSuspended
	if busy && !force {
		return ReleaseChatResult{
			OK:       false,
			ChatID:   cs.ID,
			ChatSID:  cs.SID,
			Status:   cs.Status,
			Conflict: true,
			Reason:   "A turn is still in progress. Stop it and release this session?",
		}, http.StatusConflict, nil
	}

	var workerRes protocol.AgentChatReleaseResult
	if s.d.Links.Linked(cs.WorkerID) {
		workerRes, err = s.releaseOnMachine(ctx, cs, busy)
		if err != nil {
			return ReleaseChatResult{}, http.StatusBadGateway, err
		}
	} else {
		workerRes.CLICommand = fallbackCLIResumeHint(cs.Agent, cs.AgentSessionID, cs.Cwd)
	}
	s.markReleased(ctx, cs)

	return ReleaseChatResult{
		OK:         true,
		ChatID:     cs.ID,
		ChatSID:    cs.SID,
		Status:     protocol.ChatStatusReleased,
		SessionID:  cs.AgentSessionID,
		Cwd:        cs.Cwd,
		Agent:      cs.Agent,
		CLICommand: cmp.Or(workerRes.CLICommand, fallbackCLIResumeHint(cs.Agent, cs.AgentSessionID, cs.Cwd)),
		Env:        workerRes.Env,
	}, http.StatusOK, nil
}

// releaseOnMachine asks cs's machine to close its engine and release the session
// (stopping a turn in flight when cancelTurn), and returns its resume hint.
func (s *Service) releaseOnMachine(ctx context.Context, cs store.ChatSession, cancelTurn bool) (protocol.AgentChatReleaseResult, error) {
	rctx, cancel := context.WithTimeout(ctx, releaseRPCTimeout)
	defer cancel()
	env, err := s.d.Links.Request(rctx, cs.WorkerID, protocol.MsgAgentChatRelease, protocol.AgentChatReleaseRequest{
		ChatID:         cs.ID,
		Agent:          cs.Agent,
		AccountID:      cs.AccountID,
		AgentSessionID: cs.AgentSessionID,
		Cwd:            cs.Cwd,
		CancelTurn:     cancelTurn,
		GraceS:         protocol.DefaultStopGraceS,
	})
	if err != nil {
		return protocol.AgentChatReleaseResult{}, err
	}
	res, err := protocol.DecodePayload[protocol.AgentChatReleaseResult](env)
	if err != nil {
		return protocol.AgentChatReleaseResult{}, err
	}
	if !res.OK {
		return protocol.AgentChatReleaseResult{}, errors.New(cmp.Or(res.Error, "worker failed to release chat"))
	}
	return res, nil
}

// markReleased ends the released chat's asks, tells it it was released (its status
// becomes released) and records the release in the audit log.
func (s *Service) markReleased(ctx context.Context, cs store.ChatSession) {
	causedBy := cause.From(ctx)
	s.d.Chats.ResolveAsks(cs.ID, "chat released", true)
	s.d.Chats.Emit(ctx, cs.ID, protocol.AgentChatEvent{
		Kind: protocol.EventNotice,
		Text: "Released from Syre — another client can now resume this session.",
	}, hubchat.EmitOpts{Cause: &causedBy})
	s.d.Chats.Emit(ctx, cs.ID, protocol.AgentChatEvent{
		Kind:   protocol.EventStatus,
		Status: protocol.ChatStatusReleased,
		Text:   "Released by " + cause.DescribeActor(causedBy),
	}, hubchat.EmitOpts{
		Cause: &causedBy,
		Update: func(s *store.ChatSession) {
			s.Status = protocol.ChatStatusReleased
			s.SuspendedBy, s.SuspendedPrev = "", ""
		},
	})

	s.d.Audit.Record(ctx, store.AuditEvent{
		Action:   AuditChatRelease,
		WorkerID: cs.WorkerID,
		Message:  fmt.Sprintf("Released chat %s (%s) from Syre", cs.SID, cs.Agent),
		MetaJSON: audit.Meta(map[string]any{"chat_id": cs.ID, "agent_session_id": cs.AgentSessionID}),
	})
}

// ReleaseHint returns the generic session metadata and optional CLI resume hint for a
// released (or releasable) chat without closing any running engine.
func (s *Service) ReleaseHint(ctx context.Context, chatID string) (ReleaseChatResult, error) {
	cs, err := s.d.Store.GetChatSession(ctx, chatID)
	if err != nil {
		return ReleaseChatResult{}, err
	}
	res := ReleaseChatResult{
		OK:        true,
		ChatID:    cs.ID,
		ChatSID:   cs.SID,
		Status:    cs.Status,
		SessionID: cs.AgentSessionID,
		Cwd:       cs.Cwd,
		Agent:     cs.Agent,
	}
	if cs.AgentSessionID == "" {
		return res, nil
	}
	if s.d.Links.Linked(cs.WorkerID) {
		rctx, cancel := context.WithTimeout(ctx, releaseHintTimeout)
		defer cancel()
		if env, err := s.d.Links.Request(rctx, cs.WorkerID, protocol.MsgAgentChatRelease, protocol.AgentChatReleaseRequest{
			ChatID:         cs.ID,
			Agent:          cs.Agent,
			AccountID:      cs.AccountID,
			AgentSessionID: cs.AgentSessionID,
			Cwd:            cs.Cwd,
			HintOnly:       true,
		}); err == nil {
			if wr, derr := protocol.DecodePayload[protocol.AgentChatReleaseResult](env); derr == nil && wr.OK {
				res.CLICommand = wr.CLICommand
				res.Env = wr.Env
				return res, nil
			}
		}
	}
	res.CLICommand = fallbackCLIResumeHint(cs.Agent, cs.AgentSessionID, cs.Cwd)
	return res, nil
}

// Readopt brings a previously released Syre Agent Chat back under Syre's management.
// If another client opened the underlying session meanwhile, it follows the same
// live-PID conflict / interrupt rules as Adopt (mode "", AdoptAuto or AdoptInterrupt).
func (s *Service) Readopt(ctx context.Context, chatID string, mode AdoptMode) (AdoptObservedResult, int, error) {
	if mode == "" {
		mode = AdoptAuto
	}
	switch mode {
	case AdoptAuto, AdoptInterrupt:
	case AdoptWhenIdle:
		fallthrough
	default:
		return AdoptObservedResult{}, http.StatusBadRequest, fmt.Errorf("unknown readopt mode %q (want auto or interrupt)", mode)
	}
	cs, err := s.d.Store.GetChatSession(ctx, chatID)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return AdoptObservedResult{}, http.StatusNotFound, err
		}
		return AdoptObservedResult{}, http.StatusInternalServerError, err
	}
	if cs.Backend != store.ChatBackendAgent || cs.AgentSessionID == "" {
		return AdoptObservedResult{}, http.StatusBadRequest, errors.New("chat has no agent session to re-adopt")
	}
	if cs.Status != protocol.ChatStatusReleased {
		return AdoptObservedResult{OK: true, State: AdoptStateAdopted, ChatID: cs.ID, ChatSID: cs.SID}, http.StatusOK, nil
	}
	if !s.d.Links.Linked(cs.WorkerID) {
		return AdoptObservedResult{}, http.StatusConflict, fmt.Errorf("%s is not connected", s.d.Links.Label(ctx, cs.WorkerID))
	}
	res, err := s.requestAdoptSession(ctx, cs.WorkerID, cs.AgentSessionID, cs.Agent, mode == AdoptInterrupt)
	if err != nil {
		return AdoptObservedResult{}, http.StatusBadGateway, err
	}
	if !res.OK {
		out := adoptConflictResult("", res)
		out.ChatID, out.ChatSID = cs.ID, cs.SID
		return out, http.StatusConflict, nil
	}
	s.markReadopted(ctx, cs)
	return AdoptObservedResult{OK: true, State: AdoptStateAdopted, ChatID: cs.ID, ChatSID: cs.SID, StoppedPID: res.StoppedPID}, http.StatusOK, nil
}

// markReadopted tells the re-adopted chat it is back (its status becomes idle), opens
// its engine on its machine, and retires the external task observe made of the session
// while it was released.
func (s *Service) markReadopted(ctx context.Context, cs store.ChatSession) {
	causedBy := cause.From(ctx)
	s.d.Chats.Emit(ctx, cs.ID, protocol.AgentChatEvent{
		Kind: protocol.EventNotice,
		Text: "Re-adopted into Syre.",
	}, hubchat.EmitOpts{Cause: &causedBy})
	s.d.Chats.Emit(ctx, cs.ID, protocol.AgentChatEvent{
		Kind:   protocol.EventStatus,
		Status: protocol.ChatStatusIdle,
		Text:   "Re-adopted by " + cause.DescribeActor(causedBy),
	}, hubchat.EmitOpts{
		Cause: &causedBy,
		Update: func(s *store.ChatSession) {
			s.Status = protocol.ChatStatusIdle
		},
	})
	s.openOnMachine(ctx, cs)
	// If observe had picked it back up as an external task while released, retire it.
	if ext, err := s.d.Store.GetExternalTask(ctx, cs.WorkerID, cs.AgentSessionID); err == nil && !protocol.IsTerminalTaskStatus(ext.Status) {
		_, _ = s.d.Tasks.SetStatus(ctx, ext.ID, protocol.TaskStatusCompleted, "re-adopted into chat "+cs.SID, causedBy)
	}
}

// fallbackCLIResumeHint is the command that resumes an agent's session in a terminal,
// for the agents whose CLI can ("" for the others).
func fallbackCLIResumeHint(agent, sessionID, cwd string) string {
	sessionID = strings.TrimSpace(sessionID)
	if sessionID == "" {
		return ""
	}
	var cmd string
	switch strings.ToLower(strings.TrimSpace(agent)) {
	case "claude":
		cmd = "claude --resume " + shellquote.POSIXWord(sessionID)
	case "codex":
		cmd = "codex resume " + shellquote.POSIXWord(sessionID)
	case "grok":
		cmd = "grok -r " + shellquote.POSIXWord(sessionID)
	case "agy":
		cmd = "agy -c " + shellquote.POSIXWord(sessionID)
	case "copilot":
		cmd = "copilot --resume " + shellquote.POSIXWord(sessionID)
	default:
		return ""
	}
	if dir := strings.TrimSpace(cwd); dir != "" {
		return "cd " + shellquote.POSIXWord(dir) + " && " + cmd
	}
	return cmd
}
