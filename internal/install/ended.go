package install

import (
	"context"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/BryanSant/syre/internal/running"
)

// Replacing a running syred ends the old daemon, then starts the new one. The new one
// needs the local socket the old one holds until it has shut down, which takes it a
// moment after its service manager tells it to end (a Scheduled Task's /End only ends
// its conhost, which the daemon then notices). So the install waits, bounded, until the
// old daemon's process is gone before it starts the new one, and fails with a clear
// message when it does not go: starting the new one anyway would leave it unable to
// serve, and the machine offline.

// daemonGoneWait bounds the wait for an ended daemon to exit: syred stops its agent
// sessions first, which its service gives 25 s (serviceStopTimeout).
var daemonGoneWait = 35 * time.Second

// daemonGonePoll is how often the wait checks.
const daemonGonePoll = 100 * time.Millisecond

// serviceDaemons are the running syred processes of the Syre home that svc runs (their
// process records, running.Write), other than this process.
func (in *Installer) serviceDaemons(svc running.Service) []running.Entry {
	var out []running.Entry
	for _, e := range running.List(in.Env.ConfigDir, running.KindSyred) {
		if e.PID == os.Getpid() || e.Service == nil || e.Service.Mechanism != svc.Mechanism ||
			!strings.EqualFold(e.Service.Name, svc.Name) {
			continue
		}
		if start, err := running.ProcessStart(e.PID); err == nil && start == e.Start {
			out = append(out, e)
		}
	}
	return out
}

// waitDaemonsGone waits, up to daemonGoneWait, until every process of olds has exited
// (or its pid belongs to another process now).
func (in *Installer) waitDaemonsGone(ctx context.Context, olds []running.Entry) error {
	deadline := time.Now().Add(daemonGoneWait)
	for _, e := range olds {
		for {
			start, err := running.ProcessStart(e.PID)
			if err != nil || start != e.Start {
				break
			}
			if time.Now().After(deadline) {
				return fmt.Errorf("the previous syred (pid %d) has not exited %s after it was told to end, and it holds the local socket the new one needs; end it (syred stop, or kill pid %d) and run the install again",
					e.PID, daemonGoneWait, e.PID)
			}
			if err := in.sleep(ctx, daemonGonePoll); err != nil {
				return err
			}
		}
	}
	if len(olds) > 0 {
		in.printf("The previous syred has exited.\n")
	}
	return nil
}
