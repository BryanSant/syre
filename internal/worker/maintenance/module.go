// Package maintenance is the maintenance domain's syred side (docs/design/maintenance.md;
// docs/design/modules.md). It measures what the hub asks of this machine
// (maintenance.check): a filesystem's free space, the certificate a TLS server presents
// as seen from here, the security updates the package manager has pending, or whether
// every step of a runbook applied here still holds (its checks run again; nothing is
// applied). It answers with the measurement (maintenance.result, spooled); the hub judges
// it against the schedule's thresholds. Everything here only reads.
//
// A check is not work in the placement sense: it holds no slot and is not refused by
// directives or the machine policy (a serving machine is measured like any other), and
// it runs for at most probe.Deadline.
package maintenance

import (
	"context"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/BryanSant/syre/internal/maintenance/probe"
	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/worker/hublink"
	wrunbook "github.com/BryanSant/syre/internal/worker/runbook"
	"github.com/BryanSant/syre/internal/worker/spool"
)

// Config is where the module keeps its files and what it measures with.
type Config struct {
	// Root holds a drift check's working directory while it runs (<state>/maintenance).
	Root string
	// Runner returns the runner of a drift check working in dir (nil: wrunbook.Local, sudo
	// -n for privileged checks).
	Runner func(dir string) wrunbook.Runner
	// Commands runs the package manager (nil: probe.System).
	Commands probe.Commands
	// Updates counts pending security updates (nil: probe.Updates, Linux only).
	Updates func(ctx context.Context, c probe.Commands) (protocol.UpdatesMeasure, error)
	// Disk measures a filesystem (nil: probe.Disk).
	Disk func(path string) (protocol.DiskMeasure, error)
}

// Module measures for the hub.
type Module struct {
	host   hublink.Sender
	cfg    Config
	logger *slog.Logger

	mu      sync.Mutex
	running map[string]bool
}

// NewModule returns the module, registered with r.
func NewModule(r *hublink.Registry, host hublink.Sender, cfg Config, logger *slog.Logger) *Module {
	if logger == nil {
		logger = slog.Default()
	}
	if cfg.Runner == nil {
		cfg.Runner = func(dir string) wrunbook.Runner { return &wrunbook.Local{Dir: dir} }
	}
	if cfg.Commands == nil {
		cfg.Commands = probe.System{}
	}
	if cfg.Updates == nil {
		cfg.Updates = probe.Updates
	}
	if cfg.Disk == nil {
		cfg.Disk = probe.Disk
	}
	m := &Module{host: host, cfg: cfg, logger: logger, running: map[string]bool{}}
	r.Handle(protocol.MsgMaintenanceCheck, m.onCheck)
	r.Spool(protocol.MsgMaintenanceResult, spool.ClassFinalStatus)
	return m
}

// onCheck handles maintenance.check: measured in the background, answered once. The hub
// sends a check again when this machine links while it is outstanding; one already
// running is not started twice.
func (m *Module) onCheck(ctx context.Context, env protocol.Envelope) {
	p, err := protocol.DecodePayload[protocol.MaintenanceCheck](env)
	if err != nil || p.RunID == "" {
		m.logger.Warn("decode maintenance.check failed", "err", err)
		return
	}
	m.mu.Lock()
	if m.running[p.RunID] {
		m.mu.Unlock()
		return
	}
	m.running[p.RunID] = true
	m.mu.Unlock()
	go func() {
		defer func() {
			m.mu.Lock()
			delete(m.running, p.RunID)
			m.mu.Unlock()
		}()
		res := m.Measure(ctx, p)
		m.logger.Info("maintenance check measured", "run", p.RunID, "kind", p.Kind, "err", res.Error)
		m.host.Send(protocol.MsgMaintenanceResult, res)
	}()
}

// Measure measures what a check asks for, within probe.Deadline.
func (m *Module) Measure(ctx context.Context, p protocol.MaintenanceCheck) protocol.MaintenanceResult {
	ctx, cancel := probe.Context(ctx)
	defer cancel()
	res := protocol.MaintenanceResult{RunID: p.RunID, Kind: p.Kind}
	var err error
	switch p.Kind {
	case protocol.MaintenanceDisk:
		path := ""
		if p.Disk != nil {
			path = p.Disk.Path
		}
		var d protocol.DiskMeasure
		if d, err = m.cfg.Disk(path); err == nil {
			res.Measure.Disk = &d
		}
	case protocol.MaintenanceTLS:
		if p.TLS == nil {
			err = errors.New("a tls check without an address")
			break
		}
		var t protocol.TLSMeasure
		if t, err = probe.TLS(ctx, p.TLS.Address, p.TLS.ServerName); err == nil {
			res.Measure.TLS = &t
		}
	case protocol.MaintenanceUpdates:
		var u protocol.UpdatesMeasure
		if u, err = m.cfg.Updates(ctx, m.cfg.Commands); err == nil {
			res.Measure.Updates = &u
		}
	case protocol.MaintenanceDrift:
		if p.Drift == nil {
			err = errors.New("a drift check without a runbook")
			break
		}
		var d protocol.DriftMeasure
		if d, err = m.drift(ctx, *p.Drift); err == nil {
			res.Measure.Drift = &d
		}
	case protocol.MaintenanceBackup:
		err = errors.New("a backup check runs on the hub")
	default:
		err = errors.New("this syred does not know the check kind " + string(p.Kind) + ": update it")
	}
	if err != nil {
		res.Error = err.Error()
	}
	res.ObservedAt = time.Now().UTC()
	return res
}

// drift runs a runbook's checks again in a private working directory, removed after.
func (m *Module) drift(ctx context.Context, p protocol.DriftProbe) (protocol.DriftMeasure, error) {
	out := protocol.DriftMeasure{Repo: p.Repo, SHA: p.SHA, Digest: p.Digest, Environment: p.Environment}
	if err := os.MkdirAll(m.cfg.Root, 0o700); err != nil {
		return out, err
	}
	dir, err := os.MkdirTemp(m.cfg.Root, "drift-")
	if err != nil {
		return out, err
	}
	defer func() {
		if err := os.RemoveAll(dir); err != nil {
			m.logger.Warn("remove a drift check's directory failed", "dir", dir, "err", err)
		}
	}()
	steps, err := wrunbook.Recheck(ctx, m.cfg.Runner(filepath.Clean(dir)), p.Steps)
	if err != nil {
		return out, err
	}
	out.Steps = steps
	return out, nil
}
