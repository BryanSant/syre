// Package check is the check domain's syred side (docs/design/factory.md, "Checks and
// incidents"; docs/design/modules.md): on a deploy target it runs the checks of every
// service syred deployed there, and sends a check's state to the hub (check.state,
// spooled) only when it changes. The hub's incident domain (internal/incident) turns
// failing checks into incidents.
//
// A deployed service has up to three kinds of check, all run locally:
//
//   - health: its deploy file's HTTP probe, every health.interval, judged while its unit
//     is active (a unit that is down is the unit check's failure, not a second one);
//   - unit: its systemd user unit is active, every interval (the health interval, else the
//     deploy file's default);
//   - log: its deploy file's matchers over its journal, read by cursor every few seconds.
//     Each matching line's signature (internal/incident/signature) is a check of its own.
//
// Checks follow what the applier runs (internal/worker/deploy, Deployed): they start once
// an apply's health gate is over (an environment with an operation in progress is left
// alone), follow its current release (a rollback included), and stop when a service or
// an environment goes. Their state is kept beside the environment's (checks.json), so a
// restarted syred neither loses a failing check nor repeats a report.
//
// Debounce. A health or unit check reports a new state once it saw it on 2 observations
// in a row (one bad probe is not an incident). A log check fails at the first matching
// line and is ok again once its signature has not matched for a whole interval. A check
// that changed state 4 times within 10 intervals is flapping: its next failure is
// reported with Flapping set, and it is ok again only after 10 good observations in a
// row (for a log signature: 10 quiet intervals). A service tracks at most 20 log
// signatures at once; a line with a new one beyond that is only logged here.
package check

import (
	"context"
	"log/slog"
	"time"

	"github.com/BryanSant/syre/internal/protocol"
	wdeploy "github.com/BryanSant/syre/internal/worker/deploy"
	"github.com/BryanSant/syre/internal/worker/hublink"
	"github.com/BryanSant/syre/internal/worker/spool"
)

// Host is what the module needs of the daemon: sending a spooled message.
type Host interface {
	hublink.Sender
}

// Config sets up the module.
type Config struct {
	// Deployed lists what runs here (the deploy module's Deployed).
	Deployed func() ([]wdeploy.Deployed, error)
	// Runner runs systemctl and journalctl (nil: this machine's).
	Runner wdeploy.Runner
	// Every is how often the checks are looked at (0: tickEvery).
	Every time.Duration
}

// tickEvery is how often the module looks at its checks: each runs when its interval
// is due, log checks every logPoll.
const tickEvery = 2 * time.Second

// Module runs the checks of the services deployed here.
type Module struct {
	c     *Checker
	every time.Duration
	kick  chan struct{}
}

// NewModule returns the module, registered with r: check.state is spooled (a check that
// failed while the hub slept is reported when it wakes).
func NewModule(r *hublink.Registry, host Host, cfg Config, logger *slog.Logger) *Module {
	if logger == nil {
		logger = slog.Default()
	}
	r.Spool(protocol.MsgCheckState, spool.ClassTaskEvent)
	run := cfg.Runner
	if run == nil {
		run = wdeploy.NewRunner()
	}
	every := cfg.Every
	if every <= 0 {
		every = tickEvery
	}
	c := NewChecker(cfg.Deployed, run, func(rep protocol.CheckReport) { host.Send(protocol.MsgCheckState, rep) }, logger)
	return &Module{c: c, every: every, kick: make(chan struct{}, 1)}
}

// Kick asks for a look at once (an apply or a rollback ended).
func (m *Module) Kick() {
	select {
	case m.kick <- struct{}{}:
	default:
	}
}

// Run runs the checks until ctx ends.
func (m *Module) Run(ctx context.Context) {
	t := time.NewTicker(m.every)
	defer t.Stop()
	for {
		m.c.Tick(ctx, time.Now())
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		case <-m.kick:
		}
	}
}
