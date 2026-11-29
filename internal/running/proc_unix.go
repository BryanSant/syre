//go:build darwin || linux

package running

import (
	"errors"
	"syscall"
)

// OSProcs is Procs for this machine.
type OSProcs struct{}

// Start implements Procs.
func (OSProcs) Start(pid int) (string, error) { return ProcessStart(pid) }

// Terminate implements Procs: SIGTERM, which `syre serve` and `syred run` handle by
// shutting down cleanly.
func (OSProcs) Terminate(e Entry) error { return signal(e.PID, syscall.SIGTERM) }

// Kill implements Procs.
func (OSProcs) Kill(pid int) error { return signal(pid, syscall.SIGKILL) }

func signal(pid int, sig syscall.Signal) error {
	if pid <= 0 {
		return errors.New("no pid")
	}
	if err := syscall.Kill(pid, sig); err != nil && !errors.Is(err, syscall.ESRCH) {
		return err
	}
	return nil
}

func terminateVerb() string { return "SIGTERM" }

// SuppressedByStop reports whether this process, started by a logon service, should
// exit at once because its service was stopped. Only a Windows Scheduled Task starts a
// stopped service again on its own (its every-minute keep-alive trigger); launchd and
// systemd leave a stopped service alone, so this is always false here.
func SuppressedByStop(home, kind string) (bool, string) { return false, "" }
