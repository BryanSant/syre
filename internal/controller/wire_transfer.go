package controller

import (
	"context"
	"crypto/ed25519"
	"net/http"

	"github.com/coder/websocket"

	"github.com/BryanSant/syre/internal/fleet"
	"github.com/BryanSant/syre/internal/hubapi"
	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/store"
	"github.com/BryanSant/syre/internal/transfer/broker"
)

// transferPart is the Hub state of the fleet transfer channel: its broker, and how the
// broker loads the grant signing key.
type transferPart struct {
	// transferSignerLoad, when set, loads the grant signing key on first use (nil: a key
	// for this process only).
	transferSignerLoad func() ed25519.PrivateKey
	transfer           *broker.Service
}

// knownHostsFor is the host key lines the hub trusts for an ssh target (tests replace
// it).
var knownHostsFor = broker.SystemKnownHosts

// init builds the broker and registers the relay's control messages.
func (p *transferPart) init(h *Hub) {
	p.transfer = broker.New(broker.Deps{
		Store:      h.store,
		Links:      transferLinks{hubLinks{h.dispatch}},
		Audit:      transferAudit{h},
		Background: hubBackground{h},
		HubID:      h.hubID,
		LoadSigner: func() ed25519.PrivateKey {
			if p.transferSignerLoad == nil {
				return nil
			}
			return p.transferSignerLoad()
		},
		KnownHosts: func(ctx context.Context, target string) []string { return knownHostsFor(ctx, target) },
		Logger:     h.logger,
	})
	for _, t := range broker.RelayMessages {
		h.dispatch.Handle(t, p.transfer.HandleRelay)
	}
}

// transferLinks is broker.Links: the kernel's links, and sends on one link, to every
// machine, and waiting for room on a machine's current link.
type transferLinks struct{ hubLinks }

// SendOn queues a message on link without waiting.
func (l transferLinks) SendOn(link fleet.Link, msgType string, payload any) error {
	wc := l.h.dispatch.conn(link)
	if wc == nil {
		return fleet.ErrNoLink
	}
	if !l.h.sendWorkerJSON(wc, msgType, payload) {
		return fleet.ErrBusy
	}
	return nil
}

// Current lists the current link of every linked machine.
func (l transferLinks) Current() []fleet.Link {
	l.h.mu.RLock()
	defer l.h.mu.RUnlock()
	links := make([]fleet.Link, 0, len(l.h.workers))
	for _, wc := range l.h.workers {
		links = append(links, linkOf(wc))
	}
	return links
}

// Forward queues a binary frame for machine's current link, waiting for room until ctx
// ends.
func (l transferLinks) Forward(ctx context.Context, machine string, frame []byte) error {
	return l.forward(ctx, machine, wsFrame{msgType: websocket.MessageBinary, data: frame})
}

// ForwardJSON queues a message for machine's current link, waiting for room until ctx
// ends.
func (l transferLinks) ForwardJSON(ctx context.Context, machine, msgType string, payload any) error {
	raw, err := protocol.NewEnvelope(msgType, "", payload)
	if err != nil {
		return err
	}
	return l.forward(ctx, machine, wsFrame{msgType: websocket.MessageText, data: raw})
}

// forward queues f for machine's current link, waiting for room until ctx ends.
func (l transferLinks) forward(ctx context.Context, machine string, f wsFrame) error {
	wc := l.h.workerConnFor(machine)
	if wc == nil {
		return fleet.ErrNoLink
	}
	select {
	case wc.sendCh <- f:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// Hostname is the hostname machine's current link reported in its hello.
func (l transferLinks) Hostname(machine string) string {
	if wc := l.h.workerConnFor(machine); wc != nil {
		return wc.hostname
	}
	return ""
}

// transferAudit is the hub's audit log as the broker records to it: whole rows, with
// the machine they concern.
type transferAudit struct{ h *Hub }

// Record appends e, attributed to the actor in ctx.
func (a transferAudit) Record(ctx context.Context, e store.AuditEvent) { a.h.recordAudit(ctx, e) }

// handleMoveFiles is POST /api/transfers: one move for an operator or tooling. The
// audit log records it.
func (s *Server) handleMoveFiles(w http.ResponseWriter, r *http.Request) {
	var req broker.MoveRequest
	if !hubapi.DecodeJSON(w, r, &req) {
		return
	}
	res, err := s.hub.transfer.Move(r.Context(), req)
	if err != nil {
		hubapi.WriteJSON(w, http.StatusBadGateway, map[string]any{"error": err.Error(), "result": res})
		return
	}
	hubapi.WriteJSON(w, http.StatusOK, res)
}

// handleProbeTransfer is POST /api/transfers/probe.
func (s *Server) handleProbeTransfer(w http.ResponseWriter, r *http.Request) {
	var req struct {
		From         string `json:"from"`
		To           string `json:"to"`
		DirectTarget string `json:"direct_target,omitempty"`
		Fresh        bool   `json:"fresh,omitzero"`
	}
	if !hubapi.DecodeJSON(w, r, &req) {
		return
	}
	p, err := s.hub.transfer.Probe(r.Context(), req.From, req.To, req.DirectTarget, req.Fresh)
	if err != nil {
		hubapi.WriteJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	hubapi.WriteJSON(w, http.StatusOK, p)
}

// registerTransferRoutes registers the transfer execution routes (SYR-M32P9): move repo state between machines, probe a pair.
func (s *Server) registerTransferRoutes() {
	// Transfer execution (SYR-M32P9): move repo state between machines, probe a pair.
	s.mux.Handle("POST /api/transfers", s.requireBrowserAuth(s.handleMoveFiles))
	s.mux.Handle("POST /api/transfers/probe", s.requireBrowserAuth(s.handleProbeTransfer))
}
