package controller

import (
	"context"
	"crypto/ed25519"

	"github.com/coder/websocket"

	"github.com/BryanSant/syre/internal/fleet"
	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/store"
	"github.com/BryanSant/syre/internal/transfer/broker"
	"github.com/BryanSant/syre/internal/transfer/broker/brokerhttp"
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
// ends. Relay chunk frames travel over the uncompressed bulk WebSocket.
func (l transferLinks) Forward(ctx context.Context, machine string, frame []byte) error {
	if protocol.IsBulkFrame(frame) {
		wc := l.h.workerConnFor(machine)
		if wc == nil {
			return fleet.ErrNoLink
		}
		return l.h.sendWorkerBulkFrame(ctx, wc, frame)
	}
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

// registerTransferRoutes mounts brokerhttp: move repo state between machines, probe a
// pair (SYR-M32P9).
func (s *Server) registerTransferRoutes() {
	s.mountModule(brokerhttp.New(s.hub.transfer))
}
