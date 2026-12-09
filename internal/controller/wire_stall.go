package controller

import (
	"context"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/BryanSant/syre/internal/forge"
	"github.com/BryanSant/syre/internal/hubchat"
	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/stall"
	"github.com/BryanSant/syre/internal/store"
)

// stallPart is the Hub state of stall handling (internal/stall): the Service, its clock
// (nil: time.Now) and its test knobs.
type stallPart struct {
	stalls   *stall.Service
	stallNow func() time.Time
	// StallMinute, when set, is the length of one minute of the stall settings (the
	// e2e suites run the ladder in seconds; stall.MinuteEnv); the sweep runs four times
	// per such minute.
	StallMinute time.Duration
	// stallCIPoll overrides how often a CI-checks condition reads the forge (tests).
	stallCIPoll time.Duration
}

// init builds the stall Service and registers the declared-wait tools of a chat's MCP
// server: every session Syre runs may declare one (the Orchestrator waits on pulses
// instead).
func (p *stallPart) init(h *Hub) {
	p.stalls = stall.New(stall.Deps{
		Store:      h.store,
		Links:      hubLinks{h.dispatch},
		Chats:      stallChats{h},
		Audit:      stallAudit{h},
		Updates:    browserUpdates{h},
		Background: hubBackground{h},
		Questions:  stallQuestions{h},
		Pulse:      stallPulse{h},
		Forge:      stallForge{h},
		Now: func() time.Time {
			if p.stallNow != nil {
				return p.stallNow()
			}
			return time.Now()
		},
		Minute: func() time.Duration { return p.StallMinute },
		CIPoll: func() time.Duration { return p.stallCIPoll },
		Logger: h.logger,
	})
	h.addChatTools(func(srv *mcp.Server, c chatMCPContext) {
		if !c.cs.FleetTools {
			p.stalls.AddTools(srv, c.cs.ID)
		}
	})
}

// stallChats is the agent chat runtime as stall handling uses it.
type stallChats struct{ h *Hub }

// Send sends cs a turn.
func (c stallChats) Send(ctx context.Context, cs store.ChatSession, req hubchat.SendRequest) error {
	return c.h.sendAgentChat(ctx, cs, req)
}

// Emit emits ev into chatID.
func (c stallChats) Emit(ctx context.Context, chatID string, ev protocol.AgentChatEvent, o hubchat.EmitOpts) (protocol.AgentChatEvent, bool) {
	return c.h.emitChatEvent(ctx, chatID, ev, o)
}

// Error ends chatID's turn with a hub-side error.
func (c stallChats) Error(ctx context.Context, chatID string, e protocol.AgentChatError) {
	c.h.hubError(ctx, chatID, e)
}

// Close closes chatID's engine.
func (c stallChats) Close(ctx context.Context, chatID string) { c.h.closeChat(ctx, chatID) }

// Runtime is chatID's in-memory chat state.
func (c stallChats) Runtime(chatID string) stall.Runtime { return stallRuntime{c.h.chatRT(chatID)} }

// stallRuntime is one chat's turn state, read under its lock.
type stallRuntime struct{ rt *agentChatRT }

// Turn is the running turn, whether the engine runs one, and the asks waiting.
func (r stallRuntime) Turn() (turnID string, active bool, asks int) {
	r.rt.mu.Lock()
	defer r.rt.mu.Unlock()
	return r.rt.turnID, r.rt.turnActive, len(r.rt.asks)
}

// FollowUp queues text as the next prompt when a turn runs, and reports whether one does.
func (r stallRuntime) FollowUp(text string) bool {
	r.rt.mu.Lock()
	defer r.rt.mu.Unlock()
	mid := r.rt.turnActive || r.rt.turnID != ""
	if mid && text != "" {
		r.rt.followUps = append(r.rt.followUps, text)
	}
	return mid
}

// stallAudit is the hub's audit log, taking the whole event.
type stallAudit struct{ h *Hub }

// Record appends e.
func (a stallAudit) Record(ctx context.Context, e store.AuditEvent) { a.h.recordAudit(ctx, e) }

// stallQuestions are the chats' questions to the user.
type stallQuestions struct{ h *Hub }

// Pending reports a question of chatID waiting for its answer.
func (q stallQuestions) Pending(ctx context.Context, chatID string) bool {
	_, ok := q.h.questions.PendingChatQuestion(ctx, chatID)
	return ok
}

// stallPulse raises the stalled_session pulse trigger.
type stallPulse struct{ h *Hub }

// StalledSession records the trigger for the Orchestrator.
func (p stallPulse) StalledSession(ctx context.Context, w stall.Wake) {
	p.h.recordPulseTrigger(ctx, pulseTriggerMeta{
		Kind:        protocol.PulseTriggerStalledSession,
		ProjectID:   w.ProjectID,
		ProjectName: w.ProjectName,
		IssueID:     w.IssueID,
		IssueSID:    w.IssueSID,
		Summary:     w.Summary,
	}, w.WorkerID, w.TaskID, w.TargetChat)
}

// stallForge finds a remote's forge client.
type stallForge struct{ h *Hub }

// ClientFor returns remoteURL's forge repo and client.
func (f stallForge) ClientFor(ctx context.Context, remoteURL string) (forge.Repo, forge.Client, error) {
	return f.h.resolveForgeClient(ctx, remoteURL)
}
