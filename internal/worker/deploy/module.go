// Package deploy is the deploy domain's syred side (docs/design/factory.md, "The
// applier"; docs/design/modules.md): it applies the hub's deploy.apply on this machine
// (fetch the release's artifacts over the link, lay them out, run the services as
// systemd user units, gate them on their health, roll back by itself when the gate
// fails) and answers deploy.rollback. Only this deterministic code touches a deploy
// target (decision 3: syred applies, agents author). Linux only; elsewhere every apply
// is refused with a message that says so.
package deploy

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"sync"
	"time"

	"github.com/BryanSant/syre/internal/ids"
	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/worker/hublink"
	"github.com/BryanSant/syre/internal/worker/spool"
)

// ActiveKind keys the deploys this machine is applying in worker.hello (the hub's
// deploy.ActiveKind).
const ActiveKind = "deploy"

// Host is what the module needs of the daemon.
type Host interface {
	hublink.Sender
	// Refusal is why this machine refuses new work of class work now (directives, the
	// machine policy); "" admits it.
	Refusal(work string) string
	// Download fetches a blob from the hub's blob store into dst, digest-verified, for
	// scope (the deploy it belongs to).
	Download(ctx context.Context, scope, digest, dst string) (int64, error)
}

// Module applies deploys for the hub.
type Module struct {
	host   Host
	ap     *Applier
	logger *slog.Logger

	mu     sync.Mutex
	active map[string]bool // deploys being applied or repaired here
	// asked are the deploy.credential requests waiting for the hub's answer, by id.
	asked map[string]chan protocol.DeployCredential
}

// NewModule returns the module, registered with r. cfg's Download, Report and Status are
// the host's.
func NewModule(r *hublink.Registry, host Host, cfg Config, logger *slog.Logger) *Module {
	if logger == nil {
		logger = slog.Default()
	}
	cfg.Logger = logger
	cfg.Download = host.Download
	cfg.Report = func(res protocol.DeployResult) { host.Send(protocol.MsgDeployResult, res) }
	cfg.Status = func(st protocol.DeployStatus) { host.Send(protocol.MsgDeployStatus, st) }
	m := &Module{host: host, logger: logger, active: map[string]bool{}, asked: map[string]chan protocol.DeployCredential{}}
	cfg.Credential = m.credential
	m.ap = NewApplier(cfg)
	r.Handle(protocol.MsgDeployApply, m.onApply)
	r.Handle(protocol.MsgDeployRollback, m.onRollback)
	r.Handle(protocol.MsgDeployCredentialResult, m.onCredential)
	r.Spool(protocol.MsgDeployStatus, spool.ClassTaskEvent)
	r.Spool(protocol.MsgDeployResult, spool.ClassFinalStatus)
	r.ReportActive(ActiveKind, m.ids)
	return m
}

// Start finishes, in the background, what a stopped syred left in progress (a deploy
// half applied goes back to the release before it, and is reported). Until then those
// deploys are listed as active, so the hub waits for their result instead of taking
// them for lost. Call it once, before the first link.
func (m *Module) Start(ctx context.Context) {
	ids := m.ap.Interrupted()
	if len(ids) == 0 {
		return
	}
	m.mu.Lock()
	for _, id := range ids {
		m.active[id] = true
	}
	m.mu.Unlock()
	go func() {
		m.ap.Recover(ctx)
		m.mu.Lock()
		for _, id := range ids {
			delete(m.active, id)
		}
		m.mu.Unlock()
	}()
}

// ids lists the deploys being applied (worker.hello).
func (m *Module) ids() []string {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]string, 0, len(m.active))
	for id := range m.active {
		out = append(out, id)
	}
	slices.Sort(out)
	return out
}

// add records a deploy being applied; false when it is already (a repeated apply).
func (m *Module) add(id string) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.active[id] {
		return false
	}
	m.active[id] = true
	return true
}

func (m *Module) remove(id string) {
	m.mu.Lock()
	delete(m.active, id)
	m.mu.Unlock()
}

// onApply handles deploy.apply: admitted like any new work (directives, the machine
// policy for class deploy), then applied in the background.
func (m *Module) onApply(ctx context.Context, env protocol.Envelope) {
	p, err := protocol.DecodePayload[protocol.DeployApply](env)
	if err != nil || p.DeployID == "" {
		m.logger.Warn("decode deploy.apply failed", "err", err)
		return
	}
	if msg := m.host.Refusal(protocol.WorkDeploy); msg != "" {
		m.logger.Info("refused a deploy", "deploy", p.DeploySID, "reason", msg)
		now := time.Now().UTC()
		m.host.Send(protocol.MsgDeployResult, protocol.DeployResult{DeployID: p.DeployID, State: protocol.DeployFailed, Error: msg, StartedAt: now, FinishedAt: now})
		return
	}
	if !m.add(p.DeployID) {
		return
	}
	go func() {
		defer m.remove(p.DeployID)
		m.ap.Apply(ctx, p)
	}()
}

// onRollback handles deploy.rollback in the background. It needs no admission: it puts
// back what ran before.
func (m *Module) onRollback(ctx context.Context, env protocol.Envelope) {
	p, err := protocol.DecodePayload[protocol.DeployRollback](env)
	if err != nil || p.DeployID == "" {
		m.logger.Warn("decode deploy.rollback failed", "err", err)
		return
	}
	go m.ap.Rollback(ctx, p)
}

// credentialWait bounds waiting for the hub's answer to deploy.credential (it may mint
// the credential with another service first).
const credentialWait = 90 * time.Second

// credential asks the hub for a credential to pull an external image deployID pins
// (deploy.credential, on the current link) and waits for its answer.
func (m *Module) credential(ctx context.Context, deployID, reference string) (protocol.DeployCredential, error) {
	id := ids.UUID()
	ch := make(chan protocol.DeployCredential, 1)
	m.mu.Lock()
	m.asked[id] = ch
	m.mu.Unlock()
	defer func() {
		m.mu.Lock()
		delete(m.asked, id)
		m.mu.Unlock()
	}()
	m.host.Send(protocol.MsgDeployCredential, protocol.DeployCredentialRequest{ID: id, DeployID: deployID, Reference: reference})
	timer := time.NewTimer(credentialWait)
	defer timer.Stop()
	select {
	case c := <-ch:
		if c.Error != "" {
			return c, fmt.Errorf("the hub gives no credential for %s: %s", reference, c.Error)
		}
		return c, nil
	case <-ctx.Done():
		return protocol.DeployCredential{}, ctx.Err()
	case <-timer.C:
		return protocol.DeployCredential{}, errors.New("the hub did not answer for a registry credential (is it linked?)")
	}
}

// onCredential hands the hub's deploy.credential.result to the request waiting for it.
func (m *Module) onCredential(_ context.Context, env protocol.Envelope) {
	c, err := protocol.DecodePayload[protocol.DeployCredential](env)
	if err != nil {
		m.logger.Warn("decode deploy.credential.result failed", "err", err)
		return
	}
	m.mu.Lock()
	ch, ok := m.asked[c.ID]
	m.mu.Unlock()
	if ok {
		select {
		case ch <- c:
		default:
		}
	}
}
