package controller

import (
	"context"
	"errors"
	"strings"
	"time"

	"github.com/BryanSant/syre/internal/ids"
	"github.com/BryanSant/syre/internal/machineauth"
	"github.com/BryanSant/syre/internal/store"
)

// The machine credentials, join codes and removals (internal/machineauth), wired to
// the hub.

// machineAuthPart is the Server state of machine credentials and removals.
type machineAuthPart struct {
	// machineAuth is the machine credentials, join codes and pending removals.
	machineAuth *machineauth.Service
	// machineAuthNow is machineAuth's clock (tests replace it).
	machineAuthNow func() time.Time
	// hubKeyFile overrides where the hub's SSH key lives (tests).
	hubKeyFile string
}

// init builds the machineauth service on s.
func (p *machineAuthPart) init(s *Server) {
	p.machineAuthNow = time.Now
	p.machineAuth = machineauth.New(machineauth.Deps{
		Store:       s.store,
		Links:       machineAuthLinks{s.hub},
		Audit:       machineAuthAudit{s.hub},
		Hub:         machineAuthHub{s},
		Background:  hubBackground{s.hub},
		Uninstaller: machineUninstaller{s},
		Now:         func() time.Time { return p.machineAuthNow() },
		Logger:      s.logger,
	})
}

// registerMachineAuthRoutes registers the machine credential and join code routes.
// /api/machines/join is authenticated by the join code itself and rate-limited.
func (s *Server) registerMachineAuthRoutes() {
	m := s.machineAuth
	s.mux.HandleFunc("POST /api/machines/join", m.HandleJoin)
	s.mux.Handle("POST /api/machines/join-codes", s.requireBrowserAuth(m.HandleCreateJoinCode))
	s.mux.Handle("GET /api/machines/join-codes/{id}", s.requireBrowserAuth(m.HandleGetJoinCode))
	s.mux.Handle("POST /api/machines/credentials/rotate", s.requireBrowserAuth(m.HandleRotate))
	s.mux.Handle("GET /api/workers/{id}/credential", s.requireBrowserAuth(s.byRef(ids.Machine, m.HandleGetCredential)))
	s.mux.Handle("POST /api/workers/{id}/credential/revoke", s.requireBrowserAuth(s.byRef(ids.Machine, m.HandleRevokeCredential)))
}

// machineAuthLinks is the machines' links as machineauth asks for them.
type machineAuthLinks struct{ h *Hub }

// Linked reports whether machine is connected.
func (l machineAuthLinks) Linked(machine string) bool { return l.h.IsWorkerConnected(machine) }

// DisconnectWith closes machine's link with code and reason.
func (l machineAuthLinks) DisconnectWith(machine string, code int, reason string) {
	l.h.disconnectWorkerWith(machine, code, reason)
}

// machineAuthAudit is the hub's audit log, with the machine columns machineauth fills.
type machineAuthAudit struct{ h *Hub }

// Record appends e, attributed to the actor in ctx.
func (a machineAuthAudit) Record(ctx context.Context, e store.AuditEvent) { a.h.recordAudit(ctx, e) }

// machineAuthHub is the hub configuration and views machineauth reads and updates. It
// reads the Server when called: the launcher is built after this part.
type machineAuthHub struct{ s *Server }

// NoAuth reports whether the hub runs with --no-auth.
func (h machineAuthHub) NoAuth() bool { return h.s.auth.NoAuth() }

// PublicURL is the configured public URL.
func (h machineAuthHub) PublicURL() string {
	h.s.cfgMu.RLock()
	defer h.s.cfgMu.RUnlock()
	return h.s.cfg.PublicURL
}

// ListenAddr is the address the hub listens on.
func (h machineAuthHub) ListenAddr() string { return h.s.listenAddr() }

// MachineSID is the m- sid of machine id.
func (h machineAuthHub) MachineSID(ctx context.Context, id string) string {
	return h.s.hub.workerSID(ctx, id)
}

// BroadcastMachine sends the browsers machine id's view.
func (h machineAuthHub) BroadcastMachine(ctx context.Context, id string) {
	h.s.hub.broadcastWorkerView(ctx, id)
}

// MarkSetupCompleted records that first-run setup is done.
func (h machineAuthHub) MarkSetupCompleted(ctx context.Context) { h.s.markSetupCompleted(ctx) }

// machineUninstaller runs `syred uninstall --worker <id>` through the launcher.
type machineUninstaller struct{ s *Server }

// UninstallSSH runs it over the user's SSH on target, naming this hub.
func (u machineUninstaller) UninstallSSH(ctx context.Context, target, workerID string) (string, error) {
	hubID, err := u.s.hubID(ctx)
	if err != nil {
		return "", err
	}
	return u.s.launch.uninstallRemote(ctx, target, hubID, workerID)
}

// UninstallLocal runs it on the hub's own machine (nothing under the install dry run).
func (u machineUninstaller) UninstallLocal(ctx context.Context, workerID string) (string, error) {
	l := u.s.launch
	if l.dryRun {
		return "nothing to uninstall (" + InstallDryRunEnv + ": nothing was registered)", nil
	}
	exe := l.findSyred()
	if exe == "" {
		return "", errors.New("syred not found on this machine")
	}
	rctx, cancel := context.WithTimeout(ctx, 90*time.Second)
	defer cancel()
	out, err := l.runner.Run(rctx, "", exe, "uninstall", "--worker", workerID)
	return strings.TrimSpace(out), err
}
