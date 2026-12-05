package setup

import (
	"context"
	"fmt"
	"time"
)

// The tray icon is a process of its own (`syre tray`, or `syred tray`), started by the
// hub or syred when there is a desktop, one per Syre home (internal/tray). A replaced
// binary makes it hand over to a tray on the new one; setup does not rely on that
// alone: like the hub and syred, the tray is replaced and the new one verified, by the
// build it records in the home's tray lock.

// TrayState is the tray that runs for the home.
type TrayState struct {
	// PID is its process (0 when it does not say: a build before trays recorded it).
	PID     int
	Version string
}

// Tray manages this home's tray (internal/tray).
type Tray interface {
	// Wanted reports whether a tray belongs here (a desktop session, the default home).
	Wanted() bool
	// Current is the tray that runs (false: none).
	Current() (TrayState, bool)
	// RequestStop asks the running tray to exit.
	RequestStop() error
	// Kill ends the tray process pid.
	Kill(pid int) error
	// Start starts the installed binary's tray.
	Start() error
}

// trayStopWait is how long a tray that was asked to exit gets before it is ended.
var trayStopWait = 5 * time.Second

// trayStep makes the tray run this build: a tray of another build is asked to exit
// (it hands over to the new binary by itself too) or ended, and the installed binary's
// tray started. A tray that cannot be replaced fails nothing (it is an icon): setup
// reports it among the processes still on a previous build.
func (s *Setup) trayStep() *step {
	return &step{
		part: PartTray, kind: "process", target: "tray", quiet: true,
		check: func(context.Context) (State, string) {
			if !s.Tray.Wanted() {
				return OK, ""
			}
			cur, ok := s.Tray.Current()
			switch {
			case !ok:
				return Missing, "the tray icon"
			case cur.Version != s.Version:
				return Outdated, fmt.Sprintf("runs %s, not this build's %s", orUnknown(cur.Version), s.Version)
			}
			return OK, ""
		},
		apply: func(ctx context.Context) error {
			if why := s.replaceTray(ctx); why != "" {
				s.stale = append(s.stale, why)
			}
			return nil
		},
	}
}

// replaceTray waits, for at most HubWait, until the tray that runs is this build's:
// "" once it is, else what runs instead.
func (s *Setup) replaceTray(ctx context.Context) string {
	deadline := time.Now().Add(s.hubWait())
	var askedAt, startedAt time.Time
	killed := false
	for {
		cur, ok := s.Tray.Current()
		switch {
		case ok && cur.Version == s.Version:
			s.printf("  %-8s %-9s %-8s %s\n", "running", PartTray, "process", fmt.Sprintf("pid %d, %s", cur.PID, cur.Version))
			return ""
		case !ok:
			// None runs (or the old one has gone): start the installed one, again when a
			// start did not take (a tray that started while the lock was probed exits).
			if startedAt.IsZero() || time.Since(startedAt) > 3*time.Second {
				if err := s.Tray.Start(); err != nil {
					return "the tray icon: could not start it: " + err.Error()
				}
				startedAt = time.Now()
			}
		case askedAt.IsZero():
			_ = s.Tray.RequestStop()
			askedAt = time.Now()
		case !killed && cur.PID > 0 && time.Since(askedAt) > trayStopWait:
			_ = s.Tray.Kill(cur.PID)
			killed = true
		}
		if time.Now().After(deadline) || ctx.Err() != nil {
			if ok && cur.PID > 0 {
				return fmt.Sprintf("the tray icon (pid %d) runs %s; quit it from its menu, and it comes back on this build with the hub", cur.PID, orUnknown(cur.Version))
			}
			if ok {
				return "the tray icon runs an earlier build that does not say which (it holds the tray lock); quit it from its menu, and it comes back on this build with the hub"
			}
			return "the tray icon did not start; it starts again with the hub or syred"
		}
		s.sleep(250 * time.Millisecond)
	}
}
