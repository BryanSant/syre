package observed

import (
	"context"
	"sync"
	"time"

	"github.com/BryanSant/syre/internal/fleet"
	"github.com/BryanSant/syre/internal/protocol"
)

// Listening ports (SYR-G8WA3). Listing ports forks lsof / ss on the machine, so they are
// not in heartbeats: syred sends worker.ports every 5 minutes, and a machine's Details
// asks for fresh ones (GET /api/workers/{id}/ports -> worker.ports.request). The hub
// keeps the latest list per machine in memory for when the daemon cannot answer.

// portsRequestTimeout bounds the on-demand request to the daemon.
const portsRequestTimeout = 8 * time.Second

type portsCache struct {
	mu sync.Mutex
	m  map[string]protocol.WorkerPortsPayload
}

// put stores a machine's latest ports.
func (c *portsCache) put(workerID string, p protocol.WorkerPortsPayload) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.m == nil {
		c.m = map[string]protocol.WorkerPortsPayload{}
	}
	c.m[workerID] = p
}

// get returns a machine's latest ports.
func (c *portsCache) get(workerID string) (protocol.WorkerPortsPayload, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	p, ok := c.m[workerID]
	return p, ok
}

// OnPorts handles an unsolicited worker.ports: it caches the list.
func (s *Service) OnPorts(_ context.Context, from fleet.Link, env protocol.Envelope) {
	if p, err := protocol.DecodePayload[protocol.WorkerPortsPayload](env); err == nil {
		s.ports.put(from.Machine, p)
	}
}

// CachedPorts returns the last ports list a machine sent.
func (s *Service) CachedPorts(workerID string) (protocol.WorkerPortsPayload, bool) {
	return s.ports.get(workerID)
}

// ForgetPorts drops a machine's cached ports (it left).
func (s *Service) ForgetPorts(workerID string) {
	s.ports.mu.Lock()
	defer s.ports.mu.Unlock()
	delete(s.ports.m, workerID)
}

// Ports asks a connected worker for its listening ports, falling back to the last list
// it sent. fresh reports whether the list came from the worker just now.
func (s *Service) Ports(ctx context.Context, workerID string) (p protocol.WorkerPortsPayload, fresh bool, err error) {
	rctx, cancel := context.WithTimeout(ctx, portsRequestTimeout)
	defer cancel()
	env, err := s.d.Links.Request(rctx, workerID, protocol.MsgWorkerPortsRequest, struct{}{})
	if err == nil {
		p, err = protocol.DecodePayload[protocol.WorkerPortsPayload](env)
		if err == nil {
			s.ports.put(workerID, p)
			return p, true, nil
		}
	}
	if cached, ok := s.ports.get(workerID); ok {
		return cached, false, nil
	}
	return protocol.WorkerPortsPayload{}, false, err
}
