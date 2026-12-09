package controller

import (
	"context"

	"github.com/BryanSant/syre/internal/fleet"
	"github.com/BryanSant/syre/internal/fleetupdate"
	"github.com/BryanSant/syre/internal/fleetupdate/fleetupdatehttp"
	"github.com/BryanSant/syre/internal/hubchat"
	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/selfupdate"
	"github.com/BryanSant/syre/internal/store"
)

// updatePart is the Hub state of self-update (internal/fleetupdate).
type updatePart struct {
	// version is reported by per-chat MCP servers (and is what machines update to).
	version string
	// updates is the self-update state.
	updates *fleetupdate.Service
}

// init creates the self-update state and registers its machine messages and link
// hooks: a (re)connected syred's version, and the queued sends of a machine that is
// current.
func (p *updatePart) init(h *Hub) {
	p.updates = fleetupdate.New(fleetupdate.Deps{
		Store:      h.store,
		Links:      updateLinks{hubLinks{h.dispatch}},
		Chats:      updateChats{h},
		Sessions:   updateSessions{h},
		Browsers:   updateBrowsers{h},
		Background: hubBackground{h},
		Logger:     h.logger,
		Context:    h.ctx,
		Version:    func() string { return h.version },
		NotePrefix: eventNotePrefix,
	})
	h.dispatch.Handle(protocol.MsgWorkerUpdateStatus, h.onConn(func(ctx context.Context, wc *workerConn, env protocol.Envelope) {
		h.updates.OnStatus(ctx, linkOf(wc), env)
	}))
	h.dispatch.Handle(protocol.MsgWorkerUpdateChunkRequest, h.onConn(func(_ context.Context, wc *workerConn, env protocol.Envelope) {
		h.updates.OnChunkRequest(linkOf(wc), env)
	}))
	h.dispatch.watchAs(partUpdate, "", fleet.Watcher{
		Linked:  h.onLinked(func(_ context.Context, wc *workerConn) { h.updates.OnWorkerHello(wc.id, wc.version) }),
		Current: h.onCurrent(func(_ context.Context, wc *workerConn) { h.updates.OnWorkerCurrent(wc.id) }),
	})
}

// updateLinks is hubLinks with SendOn, a send on one link that does not wait.
type updateLinks struct{ hubLinks }

// SendOn queues a message on link without waiting for room.
func (l updateLinks) SendOn(link fleet.Link, msgType string, payload any) error {
	wc := l.conn(link)
	if wc == nil {
		return fleet.ErrNoLink
	}
	if !l.h.sendWorkerJSON(wc, msgType, payload) {
		return fleet.ErrBusy
	}
	return nil
}

// updateChats is the chat runtime as the update uses it: a turn for a chat it has read.
type updateChats struct{ h *Hub }

// Send sends chat cs a turn.
func (c updateChats) Send(ctx context.Context, cs store.ChatSession, req hubchat.SendRequest) error {
	return c.h.sendAgentChat(ctx, cs, req)
}

// Emit emits ev into chatID.
func (c updateChats) Emit(ctx context.Context, chatID string, ev protocol.AgentChatEvent, o hubchat.EmitOpts) (protocol.AgentChatEvent, bool) {
	return hubChats(c).Emit(ctx, chatID, ev, o)
}

// updateSessions is what runs on the machines, from the hub's activity and links.
type updateSessions struct{ h *Hub }

// ActivityList is every chat's current activity.
func (s updateSessions) ActivityList() []protocol.SessionActivity { return s.h.activityList() }

// PTYTaskCounts is, per connected machine, the terminal tasks it runs.
func (s updateSessions) PTYTaskCounts() map[string]int { return s.h.ptyTaskCounts() }

// updateBrowsers is the hub's connected browsers.
type updateBrowsers struct{ h *Hub }

// BroadcastJSON sends a message to every browser.
func (b updateBrowsers) BroadcastJSON(msgType string, payload any) {
	b.h.broadcastJSON(msgType, payload)
}

// registerUpdateRoutes mounts the self-update REST API (fleetupdatehttp, every route a
// person's) behind a person's authentication.
func (s *Server) registerUpdateRoutes() {
	m := fleetupdatehttp.New(s.hub.updates)
	for _, r := range m.Routes() {
		s.mux.Handle(r.Pattern, s.requireBrowserAuth(m.ServeHTTP))
	}
}

// ConfigureUpdates tells the hub how it runs, so it can update itself (the serve command
// calls it before serving).
func (s *Server) ConfigureUpdates(host fleetupdate.UpdateHost) { s.hub.updates.Configure(host) }

// RestartRequested delivers the restart an update asked for: the caller shuts the hub
// down and runs it.
func (s *Server) RestartRequested() <-chan *selfupdate.Restarter { return s.hub.updates.Restart() }

// UpdateStarted runs once the hub listens: it confirms the version to a rollback watch
// and reports a rollback an earlier update ended in.
func (s *Server) UpdateStarted() { s.hub.updates.Started() }
