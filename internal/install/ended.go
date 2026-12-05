package install

import (
	"context"
	"fmt"
	"net"
	"os"
	"strings"
	"time"

	"github.com/BryanSant/syre/internal/running"
)

// Replacing a running syred (or hub) ends the old process, then starts the new one. The
// new one needs what the old one holds until it has shut down (a syred its local socket,
// a hub its port and database), which takes it a moment after its service manager tells
// it to end (a Scheduled Task's /End only ends its conhost, which the process then
// notices; launchctl bootout can return before the job's process has exited). So the
// install waits, bounded, until every old process is gone before it starts the new one,
// and fails with a clear message when one does not go: starting the new one anyway
// leaves it unable to serve, and the machine (or the hub) down.
//
// The old processes are found by their process records (running.Write), whoever started
// them: the service being installed, a different mechanism, `syre open`, a terminal, or
// an older build of syred or syre (every build since the records exist writes them the
// same way). Ending the service ends only the process it runs; any other one is asked
// to stop directly (SIGTERM, or on Windows the stop request file every build watches).
// A syred that left no record is still caught: the install also waits until nothing
// accepts connections on the instance's local socket.

// daemonGoneWait bounds the wait for an ended daemon to exit: syred stops its agent
// sessions first, which its service gives 25 s (serviceStopTimeout).
var daemonGoneWait = 35 * time.Second

// hubGoneWait bounds the wait for an ended hub to exit: it drains for at most its
// shutdown timeout (10 s), plus closing its database.
var hubGoneWait = 30 * time.Second

// daemonGonePoll is how often the waits check.
const daemonGonePoll = 100 * time.Millisecond

// liveRecords are the running processes of kind in home (records whose pid still has
// the recorded start time), other than this process, for which keep is true (nil: all).
func liveRecords(home, kind string, keep func(running.Entry) bool) []running.Entry {
	if home == "" {
		return nil
	}
	var out []running.Entry
	for _, e := range running.List(home, kind) {
		if e.PID == os.Getpid() || (keep != nil && !keep(e)) {
			continue
		}
		if start, err := running.ProcessStart(e.PID); err == nil && start == e.Start {
			out = append(out, e)
		}
	}
	return out
}

// instanceDaemons are the running syred processes of instance in this home, whatever
// started them: each one holds, or competes for, the instance's local socket.
func (in *Installer) instanceDaemons(instance string) []running.Entry {
	return liveRecords(in.Env.ConfigDir, running.KindSyred, func(e running.Entry) bool { return e.Instance == instance })
}

// runBy reports whether svc runs e's process (as its record says).
func runBy(e running.Entry, svc running.Service) bool {
	return e.Service != nil && e.Service.Mechanism == svc.Mechanism && strings.EqualFold(e.Service.Name, svc.Name)
}

// endOthers asks every process of olds that svc does not run to stop: stopping svc
// does not end it.
func (in *Installer) endOthers(olds []running.Entry, svc running.Service) {
	for _, e := range olds {
		if runBy(e, svc) {
			continue
		}
		how := "started by hand or by another service"
		if e.Service != nil {
			how = "run by the " + e.Service.String()
		}
		if err := (running.OSProcs{}).Terminate(e); err != nil {
			in.printf("Could not ask the %s (pid %d, %s) to stop: %v\n", e.Kind, e.PID, how, err)
			continue
		}
		in.printf("Asked the running %s (pid %d, %s) to stop\n", e.Kind, e.PID, how)
	}
}

// replaceDaemons ends every running syred of spec's instance and waits until they are
// all gone and nothing serves the instance's local socket (spec.Socket), so the daemon
// the install starts next can listen. stop is the mechanism's own stop of the daemon
// svc runs (schtasks /End, launchctl bootout, systemctl stop).
func (in *Installer) replaceDaemons(ctx context.Context, spec Spec, svc running.Service, stop func()) error {
	olds := in.instanceDaemons(spec.Instance)
	stop()
	in.endOthers(olds, svc)
	if err := in.waitDaemonsGone(ctx, olds); err != nil {
		return err
	}
	return in.waitSocketFree(ctx, spec.Socket)
}

// waitDaemonsGone waits, up to daemonGoneWait, until every process of olds has exited
// (or its pid belongs to another process now).
func (in *Installer) waitDaemonsGone(ctx context.Context, olds []running.Entry) error {
	if err := in.waitGone(ctx, olds, daemonGoneWait, func(e running.Entry) error {
		return fmt.Errorf("the previous syred (pid %d) has not exited %s after it was told to end, and it holds the local socket the new one needs; end it (syred stop, or kill pid %d) and run the install again",
			e.PID, daemonGoneWait, e.PID)
	}); err != nil {
		return err
	}
	if len(olds) > 0 {
		in.printf("The previous syred has exited.\n")
	}
	return nil
}

// waitHubsGone waits, up to hubGoneWait, until every hub of olds has exited.
func (in *Installer) waitHubsGone(ctx context.Context, olds []running.Entry) error {
	if err := in.waitGone(ctx, olds, hubGoneWait, func(e running.Entry) error {
		return fmt.Errorf("the previous hub (pid %d) has not exited %s after it was told to stop, and it holds the port and the database the new one needs; end it (syre stop, or kill pid %d) and run syre setup again",
			e.PID, hubGoneWait, e.PID)
	}); err != nil {
		return err
	}
	if len(olds) > 0 {
		in.printf("The previous hub has exited.\n")
	}
	return nil
}

func (in *Installer) waitGone(ctx context.Context, olds []running.Entry, wait time.Duration, stuck func(running.Entry) error) error {
	deadline := time.Now().Add(wait)
	for _, e := range olds {
		for {
			start, err := running.ProcessStart(e.PID)
			if err != nil || start != e.Start {
				break
			}
			if time.Now().After(deadline) {
				return stuck(e)
			}
			if err := in.sleep(ctx, daemonGonePoll); err != nil {
				return err
			}
		}
	}
	return nil
}

// waitSocketFree waits, up to daemonGoneWait, until nothing accepts connections on the
// local socket path ("" or a missing file: nothing to wait for). Every recorded daemon
// is gone by then, so one that still answers left no record this install can name.
func (in *Installer) waitSocketFree(ctx context.Context, path string) error {
	if path == "" {
		return nil
	}
	deadline := time.Now().Add(daemonGoneWait)
	for socketAnswers(path) {
		if time.Now().After(deadline) {
			return fmt.Errorf("a syred still serves %s %s after every recorded one has exited (it has no process record in %s); the new one cannot listen there. End that process (syred stop, or end it in the task manager / with kill) and run the install again",
				path, daemonGoneWait, running.RunDir(in.Env.ConfigDir))
		}
		if err := in.sleep(ctx, daemonGonePoll); err != nil {
			return err
		}
	}
	return nil
}

// socketAnswers reports whether a process accepts connections on the AF_UNIX socket
// at path.
func socketAnswers(path string) bool {
	if _, err := os.Lstat(path); err != nil {
		return false
	}
	c, err := net.DialTimeout("unix", path, time.Second)
	if err != nil {
		return false
	}
	_ = c.Close()
	return true
}
