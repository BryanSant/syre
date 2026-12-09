package runbook

import (
	"context"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/BryanSant/syre/internal/gitutil"
	"github.com/BryanSant/syre/internal/guest"
	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/worker/hublink"
	"github.com/BryanSant/syre/internal/worker/spool"
)

// Active kinds: the applications and proofs this machine is running, in worker.hello
// (the hub's runbook.ActiveKind and runbook.ProofActiveKind).
const (
	ActiveKind      = "runbook"
	ProofActiveKind = "runbook_proof"
)

// Host is what the module needs of the daemon.
type Host interface {
	hublink.Sender
	// Refusal is why this machine refuses new work of class work now (directives, the
	// machine policy); "" admits it.
	Refusal(work string) string
}

// Config is where the module keeps its files and what it runs with.
type Config struct {
	// Root holds each application's scripts while it runs, and the tofu plans a plan pass
	// keeps for its apply (<state>/runbooks).
	Root string
	// Runner returns the runner of an application whose scripts go in dir (nil: Local
	// with sudo -n).
	Runner func(dir string) Runner
	// Refusal is why this machine cannot apply runbooks at all (nil: Linux only).
	Refusal func() string
	// Guests makes proofs' guests (nil: this platform's provisioners, caching under
	// GuestCache).
	Guests     Guests
	GuestCache string
}

// Module applies and proves runbooks for the hub.
type Module struct {
	host   Host
	cfg    Config
	logger *slog.Logger

	mu     sync.Mutex
	apps   map[string]bool
	proofs map[string]bool
}

// NewModule returns the module, registered with r.
func NewModule(r *hublink.Registry, host Host, cfg Config, logger *slog.Logger) *Module {
	if logger == nil {
		logger = slog.Default()
	}
	if cfg.Runner == nil {
		cfg.Runner = func(dir string) Runner { return &Local{Dir: dir} }
	}
	if cfg.Refusal == nil {
		cfg.Refusal = platformRefusal
	}
	if cfg.Guests == nil {
		ps := guest.Provisioners(guest.ProvisionerConfig{CacheDir: cfg.GuestCache})
		cfg.Guests = func(ctx context.Context, img guest.Image) (guest.Disposable, error) {
			return guest.NewDisposable(ctx, ps, img)
		}
	}
	m := &Module{host: host, cfg: cfg, logger: logger, apps: map[string]bool{}, proofs: map[string]bool{}}
	r.Handle(protocol.MsgRunbookApply, m.onApply)
	r.Handle(protocol.MsgRunbookProve, m.onProve)
	r.Spool(protocol.MsgRunbookStep, spool.ClassTaskEvent)
	r.Spool(protocol.MsgRunbookResult, spool.ClassFinalStatus)
	r.Spool(protocol.MsgRunbookProof, spool.ClassFinalStatus)
	r.ReportActive(ActiveKind, func() []string { return m.ids(m.apps) })
	r.ReportActive(ProofActiveKind, func() []string { return m.ids(m.proofs) })
	return m
}

func (m *Module) ids(set map[string]bool) []string {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]string, 0, len(set))
	for id := range set {
		out = append(out, id)
	}
	slices.Sort(out)
	return out
}

// add records id as running in set; false when it is already (a repeated message).
func (m *Module) add(set map[string]bool, id string) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	if set[id] {
		return false
	}
	set[id] = true
	return true
}

func (m *Module) remove(set map[string]bool, id string) {
	m.mu.Lock()
	delete(set, id)
	m.mu.Unlock()
}

// onApply handles runbook.apply: admitted like a deploy (directives, the machine policy
// for class deploy), then applied in the background.
func (m *Module) onApply(ctx context.Context, env protocol.Envelope) {
	p, err := protocol.DecodePayload[protocol.RunbookApply](env)
	if err != nil || p.ApplicationID == "" {
		m.logger.Warn("decode runbook.apply failed", "err", err)
		return
	}
	refuse := func(msg string) {
		now := time.Now().UTC()
		m.host.Send(protocol.MsgRunbookResult, protocol.RunbookResult{ApplicationID: p.ApplicationID, Outcome: protocol.RunbookFailed,
			Error: msg, StartedAt: now, FinishedAt: now})
	}
	if msg := m.cfg.Refusal(); msg != "" {
		refuse(msg)
		return
	}
	// The application id names its plan directory (apply).
	if err := gitutil.ValidatePathSegment(p.ApplicationID); err != nil {
		refuse("application id: " + err.Error())
		return
	}
	if msg := m.host.Refusal(protocol.WorkDeploy); msg != "" {
		m.logger.Info("refused a runbook", "application", p.ApplicationSID, "reason", msg)
		refuse(msg)
		return
	}
	if !m.add(m.apps, p.ApplicationID) {
		return
	}
	go func() {
		defer m.remove(m.apps, p.ApplicationID)
		res := m.apply(ctx, p)
		m.logger.Info("runbook applied", "application", p.ApplicationSID, "repo", p.Repo, "outcome", res.Outcome, "err", res.Error)
		m.host.Send(protocol.MsgRunbookResult, res)
	}()
}

// apply runs one application in a private script directory, removed after.
func (m *Module) apply(ctx context.Context, p protocol.RunbookApply) protocol.RunbookResult {
	fail := func(msg string) protocol.RunbookResult {
		now := time.Now().UTC()
		return protocol.RunbookResult{ApplicationID: p.ApplicationID, Outcome: protocol.RunbookFailed, Error: msg, StartedAt: now, FinishedAt: now}
	}
	if err := os.MkdirAll(m.cfg.Root, 0o700); err != nil {
		return fail("could not make the script directory: " + err.Error())
	}
	dir, err := os.MkdirTemp(m.cfg.Root, filepath.Base(p.ApplicationSID)+"-")
	if err != nil {
		return fail("could not make the script directory: " + err.Error())
	}
	defer func() {
		if err := os.RemoveAll(dir); err != nil {
			m.logger.Warn("remove a runbook's scripts failed", "dir", dir, "err", err)
		}
	}()
	// Tofu plans of a plan pass wait under plans/<application> for its apply.
	m.sweepPlans()
	plans := filepath.Join(m.cfg.Root, plansDir, p.ApplicationID)
	if err := os.MkdirAll(plans, 0o700); err != nil {
		return fail("could not make the plan directory: " + err.Error())
	}
	opts := Options{Plan: p.Plan, PlanDir: plans}
	if !p.Plan {
		opts.Saved = savedPlans(plans)
	}
	res := ApplyWith(ctx, m.cfg.Runner(dir), p.Steps, p.Scripts, opts, func(s protocol.RunbookStepReport) {
		s.ApplicationID = p.ApplicationID
		m.host.Send(protocol.MsgRunbookStep, s)
	})
	res.ApplicationID = p.ApplicationID
	if p.Plan && res.Outcome == protocol.RunbookSucceeded {
		for _, s := range res.Steps {
			if s.Outcome != protocol.RunbookStepPlanned || s.Plan == "" {
				continue
			}
			if err := os.WriteFile(filepath.Join(plans, s.Name+planTextSuffix), []byte(s.Plan), 0o600); err != nil {
				return fail("could not keep the plan of step " + s.Name + ": " + err.Error())
			}
		}
		return res
	}
	if err := os.RemoveAll(plans); err != nil {
		m.logger.Warn("remove a runbook's plans failed", "dir", plans, "err", err)
	}
	return res
}

// plansDir holds the plans a plan pass keeps for its application's apply (under Root);
// planTextSuffix marks a step's kept plan (its text, beside its plan file).
const (
	plansDir       = "plans"
	planTextSuffix = ".plan.txt"
	// planLife is how long a kept plan waits for its apply (an application denied, or never
	// approved, leaves its plans behind).
	planLife = 7 * 24 * time.Hour
)

// savedPlans are the plans a plan pass kept in dir, by step.
func savedPlans(dir string) map[string]string {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil
	}
	out := map[string]string{}
	for _, e := range entries {
		step, ok := strings.CutSuffix(e.Name(), planTextSuffix)
		if !ok {
			continue
		}
		if _, err := os.Stat(filepath.Join(dir, planFileName(step))); err != nil {
			continue // its plan file is gone: the step plans anew
		}
		if b, err := os.ReadFile(filepath.Join(dir, e.Name())); err == nil {
			out[step] = string(b)
		}
	}
	return out
}

// sweepPlans removes kept plans older than planLife.
func (m *Module) sweepPlans() {
	root := filepath.Join(m.cfg.Root, plansDir)
	entries, err := os.ReadDir(root)
	if err != nil {
		return // none kept yet
	}
	for _, e := range entries {
		fi, err := e.Info()
		if err != nil || time.Since(fi.ModTime()) < planLife {
			continue
		}
		if err := os.RemoveAll(filepath.Join(root, e.Name())); err != nil {
			m.logger.Warn("remove old runbook plans failed", "dir", e.Name(), "err", err)
		}
	}
}

// onProve handles runbook.prove: admitted like a pipeline run (it runs a repo's code,
// in a guest), then proven in the background.
func (m *Module) onProve(ctx context.Context, env protocol.Envelope) {
	p, err := protocol.DecodePayload[protocol.RunbookProve](env)
	if err != nil || p.ProofID == "" {
		m.logger.Warn("decode runbook.prove failed", "err", err)
		return
	}
	if msg := m.host.Refusal(protocol.WorkPipeline); msg != "" {
		now := time.Now().UTC()
		m.host.Send(protocol.MsgRunbookProof, protocol.RunbookProof{ProofID: p.ProofID, State: protocol.ProofError, Refused: true,
			Error: msg, StartedAt: now, FinishedAt: now})
		return
	}
	if !m.add(m.proofs, p.ProofID) {
		return
	}
	go func() {
		defer m.remove(m.proofs, p.ProofID)
		res := Prove(ctx, m.cfg.Guests, p)
		m.logger.Info("runbook proven", "proof", p.ProofSID, "image", p.Image, "state", res.State, "backend", res.Backend, "err", res.Error)
		m.host.Send(protocol.MsgRunbookProof, res)
	}()
}
