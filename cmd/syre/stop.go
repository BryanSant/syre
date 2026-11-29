package main

import (
	"context"
	"fmt"
	"io"
	"net"
	"strconv"
	"strings"

	"github.com/BryanSant/syre/internal/install"
	"github.com/BryanSant/syre/internal/running"
	"github.com/BryanSant/syre/internal/setup"
	"github.com/BryanSant/syre/internal/syrehome"
	"github.com/spf13/cobra"
)

// syre stop (SYR-9K2MB): stop this home's hub, and with --all its syred too, whether
// started by hand or by the logon service `syre setup` installed. The service stays
// installed; `syre open` or `syre serve` starts it again.

// newStopper builds the stopper (tests replace it).
var newStopper = func(out io.Writer) (*running.Stopper, error) { return install.NewStopper(out) }

func newStopCmd() *cobra.Command {
	var all bool
	cmd := &cobra.Command{
		Use:   "stop",
		Short: "Stop this home's hub (--all: and its syred), started by hand or by its logon service",
		Long: `Stop the hub of this Syre home (~/.syre, or --home / $SYRE_HOME), whether it was
started by hand (syre serve, syre open) or by the logon service syre setup installed.
With --all, also stop this home's syred: the one the hub started, and any started by
hand with syred run.

A hub or syred is asked to shut down cleanly (SIGTERM; on Windows a stop request),
given 10 seconds, then forced. One run by a logon service is stopped through it
(launchctl bootout, systemctl --user stop, schtasks /End), so its keep-alive does not
start it again; the service stays installed, and the next syre open or syre serve, or
the next login, starts it again.

Only processes this home started are stopped: each records its pid and start time in
<home>/run. Another user's, or another home's, hub and syred are never touched.
With nothing running it says so and exits 0.`,
		Example: `  syre stop
  syre stop --all
  SYRE_HOME=/var/tmp/syre-dev syre stop --all`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			return runStop(cmd.Context(), cmd.OutOrStdout(), all)
		},
	}
	cmd.Flags().BoolVar(&all, "all", false, "Also stop this home's syred (the hub's, and any started by hand)")
	return cmd
}

func runStop(ctx context.Context, out io.Writer, all bool) error {
	home, err := configDir()
	if err != nil {
		return err
	}
	st, err := newStopper(out)
	if err != nil {
		return err
	}
	if !reportStop(out, "hub", st.Stop(ctx, home, running.KindHub)) {
		if note := unrecordedHub(ctx, home); note != "" {
			fmt.Fprintln(out, "hub: "+note)
		} else {
			fmt.Fprintf(out, "hub: not running (Syre home %s)\n", home)
		}
	}
	if all {
		// syred's side of the home ($SYRE_STATE_DIR narrows it; normally the same).
		state := syrehome.StateDir()
		if !reportStop(out, "syred", st.Stop(ctx, state, running.KindSyred)) {
			fmt.Fprintf(out, "syred: not running (Syre home %s)\n", state)
		}
	}
	return nil
}

// reportStop prints what Stop did and reports whether anything was stopped.
func reportStop(out io.Writer, kind string, outcomes []running.Outcome) bool {
	stopped := false
	for _, o := range outcomes {
		fmt.Fprintln(out, kind+": "+o.Line())
		stopped = stopped || o.Stopped || o.Err != nil
	}
	return stopped
}

// newServiceControl starts and stops installed services (tests replace it).
var newServiceControl = func(out io.Writer) (running.Services, error) {
	env, err := install.DefaultEnv()
	if err != nil {
		return nil, err
	}
	return install.NewServiceControl(env, out), nil
}

// restartStoppedHub starts the hub's logon service again when `syre stop` stopped it
// (the stop marker in home). It returns the services started: none when no service was
// stopped, or when starting it failed (err), so the caller starts the hub itself.
func restartStoppedHub(ctx context.Context, home string, out io.Writer) ([]running.Service, error) {
	if _, ok := running.ReadStopped(home, running.KindHub); !ok {
		return nil, nil
	}
	svcs, err := newServiceControl(out)
	if err != nil {
		return nil, err
	}
	started, err := running.Restart(ctx, svcs, home, running.KindHub)
	if err != nil {
		return nil, err
	}
	return started, nil
}

// hubProcess is the start of a `syre serve`: it records the process in its home
// (running.Record) so `syre stop` finds it, and works out whether a logon service runs
// it. done means the hub must not run here: a stopped Windows task's keep-alive started
// it (running.SuppressedByStop), or this is a `syre serve` by hand after `syre stop`
// stopped the hub's service, which was started again instead. update records the hub's
// address once it listens; cleanup removes the record.
type hubProcess struct {
	home    string
	rec     running.Record
	cleanup func()
}

func startHubProcessRecord(ctx context.Context, home string, out io.Writer) (hp *hubProcess, done bool, note string) {
	svc := running.DetectService(func(m string) string { return install.ServiceNameOf(running.KindHub, m, "") })
	if svc != nil {
		if stop, _ := running.SuppressedByStop(home, running.KindHub); stop {
			return nil, true, ""
		}
	} else {
		started, err := restartStoppedHub(ctx, home, out)
		if err != nil {
			note = err.Error() + "; starting the hub here instead"
		}
		if len(started) > 0 {
			names := make([]string, len(started))
			for i, s := range started {
				names[i] = s.String()
			}
			fmt.Fprintf(out, "syre stop had stopped this home's hub service; started the %s again (the hub runs there, not in this terminal)\n",
				strings.Join(names, ", "))
			return nil, true, ""
		}
	}
	running.ClearStopped(home, running.KindHub)
	hp = &hubProcess{home: home, rec: running.Self(running.KindHub, home, svc), cleanup: func() {}}
	if remove, err := running.Write(hp.rec); err == nil {
		hp.cleanup = remove
	} else if note == "" {
		note = "could not record the hub process (syre stop will not find it): " + err.Error()
	}
	return hp, false, note
}

// listening records the address the hub listens on.
func (hp *hubProcess) listening(addr string) {
	if hp == nil {
		return
	}
	hp.rec.URL = listenURL(addr)
	_, _ = running.Write(hp.rec)
}

// unrecordedHub says when this home's hub answers but left no process record (an older
// syre started it), so the user knows why it was not stopped ("" when none answers, or
// only another user's hub does).
func unrecordedHub(ctx context.Context, home string) string {
	cfg := setupHubConfig(home)
	url := setupHubURL(cfg)
	if !hubHealthy(ctx, url) {
		return ""
	}
	_, ps, err := net.SplitHostPort(strings.TrimPrefix(url, "http://"))
	port, perr := strconv.Atoi(ps)
	if err != nil || perr != nil {
		return ""
	}
	l := setup.Layout{HubDir: home, ConfigDir: home}
	if (systemPorts{tokensFiles: hubTokensFiles(l)}).Holder(ctx, port) != setup.PortOwnHub {
		return ""
	}
	return "a hub of this home answers at " + url + " but left no process record (an older syre started it), " +
		"so it was not stopped: stop it where it runs, or with its logon service"
}
