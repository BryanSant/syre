package running

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"
	"time"
)

// DefaultWait is how long Stop waits for a process to exit after asking it to, before
// it forces it.
const DefaultWait = 10 * time.Second

// Procs inspects and signals processes (OSProcs; tests fake it).
type Procs interface {
	// Start is pid's start time as ProcessStart reports it; an error when there is no
	// such process.
	Start(pid int) (string, error)
	// Terminate asks the process of e to shut down cleanly: SIGTERM, or on Windows a
	// stop request file the process watches (StopRequested).
	Terminate(e Entry) error
	// Kill forces pid to exit.
	Kill(pid int) error
}

// Services controls logon services (install.ServiceControl; tests fake it).
type Services interface {
	// Stop stops svc for now, leaving it installed: launchctl bootout, systemctl --user
	// stop, schtasks /End, or a service stop request.
	Stop(ctx context.Context, svc Service) error
	// Start starts an installed svc again.
	Start(ctx context.Context, svc Service) error
	// Runs reports whether svc runs e's process now: its main pid is e's (launchd,
	// systemd, a Windows service), or, for a Scheduled Task, which has no pid, the task
	// runs and its command line is e's. A service of the same name may run another
	// home's hub or syred, which must be left alone.
	Runs(ctx context.Context, svc Service, e Entry) bool
}

// Stopper stops the processes of a home.
type Stopper struct {
	Procs    Procs
	Services Services
	// ServiceOf names the service a record's process runs under, as the stopping side
	// sees it ("" mechanism: none). nil uses the record's own Service. On Windows a task
	// cannot tell the process its name, so the command works it out.
	ServiceOf func(Entry) *Service
	// Wait bounds the wait for a clean exit (DefaultWait when zero); Poll is the
	// interval between checks.
	Wait, Poll time.Duration
	// Sleep waits between checks (tests make it instant).
	Sleep func(time.Duration)
}

// Outcome is what Stop did with one record.
type Outcome struct {
	Entry
	// Stopped: the process was running and is gone now.
	Stopped bool
	// Service is the service it was stopped through (nil: signalled directly).
	Service *Service
	// How says what was done, e.g. "SIGTERM" or "launchctl bootout".
	How string
	// Forced: it did not exit in time and was killed.
	Forced bool
	Err    error
}

// Line is the outcome as one line for the user.
func (o Outcome) Line() string {
	what := o.Kind
	if o.Kind == KindSyred && o.Instance != "" {
		what += " " + o.Instance
	}
	if o.URL != "" {
		what += " at " + o.URL
	}
	what += fmt.Sprintf(" (pid %d)", o.PID)
	switch {
	case o.Err != nil && !o.Stopped:
		return "could not stop the " + what + ": " + o.Err.Error()
	case !o.Stopped:
		return o.How
	}
	how := o.How
	if o.Forced {
		how += fmt.Sprintf(", then forced: it had not exited after %s", DefaultWait)
	}
	if o.Service != nil {
		return "stopped the " + what + ", run by the " + o.Service.String() + ": " + how +
			" (the service stays installed)"
	}
	return "stopped the " + what + ", started by hand: " + how
}

// Stop stops every running process of kind in home and removes the records of those
// that are gone. A pid that now belongs to another process (its start time differs)
// is never signalled. Processes run by a logon service are stopped through it, and a
// stop marker keeps the service stopped until `syre open`, `syre serve` (the hub) or
// `syred install` (syred) starts it again.
func (s *Stopper) Stop(ctx context.Context, home, kind string) []Outcome {
	var out []Outcome
	var stopped []Service
	any := false
	for _, e := range List(home, kind) {
		o := s.stopOne(ctx, home, e)
		if o.Stopped {
			any = true
			if o.Service != nil {
				stopped = append(stopped, *o.Service)
			}
		}
		out = append(out, o)
	}
	// The hub restarts a syred that is down, and `syre open` reads the marker to start a
	// stopped hub service again: keep what was stopped on record.
	if any && (kind == KindSyred || len(stopped) > 0) {
		_ = MarkStopped(home, kind, stopped...)
	}
	return out
}

// StopEntry stops the process of one record of home, as Stop does, without leaving a
// stop marker (`syre uninstall` ends what its services do not stop).
func (s *Stopper) StopEntry(ctx context.Context, home string, e Entry) Outcome {
	return s.stopOne(ctx, home, e)
}

func (s *Stopper) alive(e Entry) bool {
	start, err := s.Procs.Start(e.PID)
	return err == nil && start == e.Start
}

func (s *Stopper) stopOne(ctx context.Context, home string, e Entry) Outcome {
	o := Outcome{Entry: e}
	start, err := s.Procs.Start(e.PID)
	if err != nil {
		_ = os.Remove(e.Path)
		o.How = fmt.Sprintf("removed the record of %s pid %d: it is no longer running", e.Kind, e.PID)
		return o
	}
	if start != e.Start {
		_ = os.Remove(e.Path)
		o.How = fmt.Sprintf("removed the record of %s pid %d: that pid now belongs to another process, which was left alone", e.Kind, e.PID)
		return o
	}
	svc := e.Service
	if s.ServiceOf != nil {
		svc = s.ServiceOf(e)
	}
	if svc == nil || svc.Mechanism == "" || s.Services == nil || !s.Services.Runs(ctx, *svc, e) {
		// Only a service that runs this very process is stopped: one of the same name
		// may run another home's hub or syred (or nothing).
		svc = nil
	}
	if svc != nil {
		o.Service = svc
		// Mark first: a Windows task's keep-alive and the hub's restart of a down syred
		// must see it before the process is gone.
		_ = MarkStopped(home, e.Kind, *svc)
		o.How = stopVerb(*svc)
		if err := s.Services.Stop(ctx, *svc); err != nil {
			o.How += " failed (" + err.Error() + "), so " + terminateVerb()
			if terr := s.Procs.Terminate(e); terr != nil {
				o.Err = terr
			}
		}
	} else {
		o.How = terminateVerb()
		if err := s.Procs.Terminate(e); err != nil {
			o.Err = err
		}
	}
	if !s.waitGone(e, s.wait()) {
		o.Forced = true
		if err := s.Procs.Kill(e.PID); err != nil && o.Err == nil {
			o.Err = err
		}
		if !s.waitGone(e, 3*time.Second) {
			if o.Err == nil {
				o.Err = errors.New("it is still running after being killed")
			}
			return o
		}
	}
	o.Stopped = true
	o.Err = nil
	_ = os.Remove(e.Path)
	_ = os.Remove(StopRequestPath(e))
	return o
}

func (s *Stopper) wait() time.Duration {
	if s.Wait > 0 {
		return s.Wait
	}
	return DefaultWait
}

func (s *Stopper) waitGone(e Entry, d time.Duration) bool {
	poll := s.Poll
	if poll <= 0 {
		poll = 100 * time.Millisecond
	}
	sleep := s.Sleep
	if sleep == nil {
		sleep = time.Sleep
	}
	for waited := time.Duration(0); ; waited += poll {
		if !s.alive(e) {
			return true
		}
		if waited >= d {
			return false
		}
		sleep(poll)
	}
}

func stopVerb(svc Service) string {
	switch svc.Mechanism {
	case Launchd:
		return "launchctl bootout"
	case Systemd:
		return "systemctl --user stop"
	case Schtasks:
		return "schtasks /End"
	case WinSvc:
		return "service stop"
	}
	return "stop " + svc.Mechanism
}

// StopRequestPath is the file whose appearance asks e's process to shut down
// (StopRequested): how a process without signals (Windows) is stopped cleanly.
func StopRequestPath(e Entry) string {
	return strings.TrimSuffix(e.Path, ".json") + ".stop"
}

// ErrStopRequested is the cause (context.Cause) of a StopRequested context canceled by
// a stop request.
var ErrStopRequested = errors.New("a stop was requested (`syred stop` or `syre stop`)")

// StopRequested returns a context that is canceled, with cause ErrStopRequested, when a
// stop request for this process appears in home (StopRequestPath), checked every poll.
func StopRequested(ctx context.Context, home, kind string, poll time.Duration) (context.Context, context.CancelFunc) {
	ctx, cancel := context.WithCancelCause(ctx)
	path := StopRequestPath(Entry{Path: recordPath(home, kind, os.Getpid())})
	go func() {
		t := time.NewTicker(poll)
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-t.C:
				if _, err := os.Stat(path); err == nil {
					_ = os.Remove(path)
					cancel(ErrStopRequested)
					return
				}
			}
		}
	}()
	return ctx, func() { cancel(nil) }
}

// Restart starts the services of kind in home that a stop left stopped (the stop
// marker) and removes the marker first, so a Windows task's process does not exit at
// once. It returns the services it started; err says which one failed, and the marker
// is then gone anyway: the caller starts the process directly instead.
func Restart(ctx context.Context, svcs Services, home, kind string) ([]Service, error) {
	m, ok := ReadStopped(home, kind)
	if !ok {
		return nil, nil
	}
	ClearStopped(home, kind)
	var started []Service
	for _, svc := range m.Services {
		if err := svcs.Start(ctx, svc); err != nil {
			return started, fmt.Errorf("start the %s again: %w", svc, err)
		}
		started = append(started, svc)
	}
	return started, nil
}

// Running returns the records of kind in home whose process still runs (stale records
// are removed).
func Running(p Procs, home, kind string) []Entry {
	var out []Entry
	for _, e := range List(home, kind) {
		start, err := p.Start(e.PID)
		if err != nil || start != e.Start {
			_ = os.Remove(e.Path)
			continue
		}
		out = append(out, e)
	}
	return out
}
