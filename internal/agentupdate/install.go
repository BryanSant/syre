package agentupdate

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sync"

	"github.com/BryanSant/syre/internal/audit"
	"github.com/BryanSant/syre/internal/fleet"
	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/store"
)

// installState tracks which (worker, agent) pairs have already been requested for
// automatic fleet-wide provisioning during a worker's current connection so unsupported
// or failed installs are never retried in a loop.
type installState struct {
	mu        sync.Mutex
	attempted map[string]map[protocol.AgentCLI]bool
}

func (s *installState) markAttempted(workerID string, agent protocol.AgentCLI) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.attempted == nil {
		s.attempted = map[string]map[protocol.AgentCLI]bool{}
	}
	if s.attempted[workerID] == nil {
		s.attempted[workerID] = map[protocol.AgentCLI]bool{}
	}
	if s.attempted[workerID][agent] {
		return false
	}
	s.attempted[workerID][agent] = true
	return true
}

func (s *installState) forget(workerID string) {
	s.mu.Lock()
	delete(s.attempted, workerID)
	s.mu.Unlock()
}

// MsgAgentInstallStatus (hub -> browsers) relays a machine's progress installing an
// agent's CLI (the Add Agent wizard).
const MsgAgentInstallStatus = "agent_install.status"

// AuditAgentInstall records that the user asked a machine to install an agent's CLI.
const AuditAgentInstall = "worker.agent_install"

// AgentInstallStatus is a machine's install progress, as browsers get it.
type AgentInstallStatus struct {
	WorkerID string `json:"worker_id"`
	protocol.WorkerAgentInstallStatus
}

// InstallAgent asks a connected machine to install agent's CLI. Its progress reaches
// browsers as agent_install.status; once installed, the machine reports its agents again
// and its sign-in is detected like any other.
func (s *Service) InstallAgent(ctx context.Context, workerID string, agent protocol.AgentCLI) error {
	if !agent.Valid() {
		return fmt.Errorf("syre does not install %q", agent)
	}
	w, err := s.store.GetWorker(ctx, workerID)
	if err != nil {
		return err
	}
	if !s.links.Linked(w.ID) {
		return errors.New(w.Name + " is not connected")
	}
	if s.links.Send(w.ID, protocol.MsgWorkerAgentInstall, protocol.WorkerAgentInstall{Agent: agent}) != nil {
		return errors.New(w.Name + " did not take the request; try again")
	}
	s.audit.Record(ctx, store.AuditEvent{
		Action: AuditAgentInstall, WorkerID: w.ID,
		Message:  fmt.Sprintf("Install %s on %s", agent, w.Name),
		MetaJSON: audit.Meta(map[string]any{"agent": string(agent)}),
	})
	return nil
}

// onInstallStatus relays a machine's install progress to browsers.
func (s *Service) onInstallStatus(_ context.Context, from fleet.Link, env protocol.Envelope) {
	st, err := protocol.DecodePayload[protocol.WorkerAgentInstallStatus](env)
	if err != nil {
		return
	}
	if st.State.Done() {
		s.logger.Info("agent CLI install", "worker_id", from.Machine, "agent", st.Agent, "state", st.State, "version", st.Version, "err", st.Error)
	}
	s.browsers.BroadcastJSON(MsgAgentInstallStatus, AgentInstallStatus{WorkerID: from.Machine, WorkerAgentInstallStatus: st})
}

// onAgents takes a connected machine's new agents (one was installed): the row is
// stored, and OnAgentsChanged tells the fleet and detects a new one's sign-in as at
// connect.
func (s *Service) onAgents(ctx context.Context, from fleet.Link, env protocol.Envelope) {
	p, err := protocol.DecodePayload[protocol.WorkerAgents](env)
	if err != nil {
		return
	}
	w, err := s.store.GetWorker(ctx, from.Machine)
	if err != nil {
		return
	}
	var added []string
	for _, a := range p.Agents {
		if !slices.Contains(w.Agents, a) {
			added = append(added, a)
		}
	}
	if err := s.store.SetWorkerAgents(ctx, from.Machine, p.Agents); err != nil {
		s.logger.Warn("store worker agents failed", "worker_id", from.Machine, "err", err)
		return
	}
	w.Agents = p.Agents
	if s.onAgentsChanged != nil {
		s.onAgentsChanged(ctx, from, w, added)
	}
}

// desiredFleetAgents returns the sorted list of installable agent CLIs that have at least
// one non-disabled subscription in the fleet.
func (s *Service) desiredFleetAgents(ctx context.Context) []protocol.AgentCLI {
	subs, err := s.store.ListSubscriptions(ctx, store.SubscriptionFilter{})
	if err != nil {
		return nil
	}
	seen := map[protocol.AgentCLI]bool{}
	var out []protocol.AgentCLI
	for _, sub := range subs {
		if sub.Status == protocol.SubscriptionStatusDisabled {
			continue
		}
		agent, ok := protocol.ParseAgentCLI(sub.Provider)
		if !ok || seen[agent] {
			continue
		}
		seen[agent] = true
		out = append(out, agent)
	}
	slices.Sort(out)
	return out
}

// ForgetInstalls starts machine's install attempts over: it has a new connection (a new
// syred state), or none.
func (s *Service) ForgetInstalls(machine string) { s.installs.forget(machine) }

// ReconcileMachine ensures a connected machine has every agent CLI backed by an active
// fleet subscription, automatically queuing installs for missing CLIs (installed lists
// what it has) at most once per connection.
func (s *Service) ReconcileMachine(ctx context.Context, m fleet.Machine, installed []string) {
	desired := s.desiredFleetAgents(ctx)
	for _, agent := range desired {
		if slices.Contains(installed, string(agent)) {
			continue
		}
		if !s.installs.markAttempted(m.ID, agent) {
			continue
		}
		if s.links.Send(m.ID, protocol.MsgWorkerAgentInstall, protocol.WorkerAgentInstall{Agent: agent}) != nil {
			continue
		}
		s.logger.Info("auto-provisioning agent CLI on worker", "worker_id", m.ID, "machine", m.Name, "agent", agent)
		s.audit.Record(ctx, store.AuditEvent{
			Action:   AuditAgentInstall,
			WorkerID: m.ID,
			Message:  fmt.Sprintf("Auto-install %s on %s", agent, m.Name),
			MetaJSON: audit.Meta(map[string]any{"agent": string(agent), "auto": true}),
		})
	}
}

// ReconcileFleet queues missing subscribed agent CLIs across all connected workers.
func (s *Service) ReconcileFleet(ctx context.Context) {
	workers, err := s.store.ListWorkers(ctx)
	if err != nil {
		return
	}
	for _, w := range workers {
		if s.links.Linked(w.ID) {
			s.ReconcileMachine(ctx, fleet.Machine{ID: w.ID, Name: w.Name}, w.Agents)
		}
	}
}
