package controller

import (
	"bytes"
	"context"
	"io"

	"github.com/BryanSant/syre/internal/bulkstream"
	"github.com/BryanSant/syre/internal/fleet"
	"github.com/BryanSant/syre/internal/fleetupdate"
	"github.com/BryanSant/syre/internal/fleetupdate/fleetupdatehttp"
	"github.com/BryanSant/syre/internal/hubchat"
	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/selfupdate"
	"github.com/BryanSant/syre/internal/store"
	"github.com/BryanSant/syre/internal/transfer/encoding"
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
		Links:      hubLinks{h.dispatch},
		Chats:      updateChats{h},
		Sessions:   updateSessions{h},
		Browsers:   updateBrowsers{h},
		Background: hubBackground{h},
		Logger:     h.logger,
		Context:    h.ctx,
		Version:    func() string { return h.version },
	})
	h.dispatch.Handle(protocol.MsgWorkerUpdateStatus, h.onConn(func(ctx context.Context, wc *workerConn, env protocol.Envelope) {
		h.updates.OnStatus(ctx, linkOf(wc), env)
	}))
	h.HandleStream(protocol.StreamKindWorkerUpdate, func(ctx context.Context, peer bulkstream.Peer, open protocol.StreamOpen) {
		f, size, err := h.updates.OpenArchive(open.Version, open.Archive)
		if err != nil {
			bulkstream.RefuseOpen(ctx, peer, open.ID, "", err.Error())
			return
		}
		defer f.Close()
		var head []byte
		if size > 0 {
			buf := make([]byte, min(int64(encoding.SampleSize), size))
			n, _ := io.ReadFull(f, buf)
			head = buf[:n]
		}
		enc := bulkstream.ChooseEncoding(peer, open.Archive, head, size)
		var src io.Reader = bytes.NewReader(head)
		if rem := size - int64(len(head)); rem > 0 {
			src = io.MultiReader(bytes.NewReader(head), io.LimitReader(f, rem))
		}
		_ = h.streams.ServePull(ctx, peer, open.ID, protocol.StreamReady{
			Encoding: enc,
			Size:     size,
		}, src)
	})
	h.dispatch.watchAs(partUpdate, "", fleet.Watcher{
		Linked:  h.onLinked(func(_ context.Context, wc *workerConn) { h.updates.OnWorkerHello(wc.id, wc.version) }),
		Current: h.onCurrent(func(_ context.Context, wc *workerConn) { h.updates.OnWorkerCurrent(wc.id) }),
	})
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
// person's).
func (s *Server) registerUpdateRoutes() {
	s.mountModule(fleetupdatehttp.New(s.hub.updates))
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
