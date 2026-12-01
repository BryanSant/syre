package selfupdate

import (
	"io"
	"time"

	"github.com/BryanSant/syre/internal/install"
	"github.com/spf13/cobra"
)

// NewRestartAfterCmd is the hidden `restart-after` command syre and syred share: the
// detached helper Restarter.Prepare starts.
func NewRestartAfterCmd() *cobra.Command {
	var (
		h       Helper
		service string
		w       Watch
	)
	cmd := &cobra.Command{
		Use:    "restart-after --pid <pid> [--service <mechanism>:<name>] [-- <args>]",
		Short:  "Start the service (or the binary) again once a process exits, and watch the update (self-update)",
		Hidden: true,
		RunE: func(cmd *cobra.Command, args []string) error {
			h.Wait = 3 * time.Minute
			h.Args = args
			if service != "" {
				svc, err := ParseService(service)
				if err != nil {
					return err
				}
				env, err := install.DefaultEnv()
				if err != nil {
					return err
				}
				h.Service = svc
				h.Services = install.NewServiceControl(env, io.Discard)
			} else {
				exe, err := Executable()
				if err != nil {
					return err
				}
				h.Exe = exe
			}
			if w.Confirm != "" {
				h.Watch = &w
			}
			return h.Run(cmd.Context())
		},
	}
	f := cmd.Flags()
	f.IntVar(&h.PID, "pid", 0, "The process to wait for")
	f.StringVar(&service, "service", "", "The service to start, as <mechanism>:<name>")
	f.StringVar(&h.Home, "run-home", "", "The Syre home whose processes it restarts")
	f.BoolVar(&h.WatchOnly, "watch-only", false, "Only watch the update; the process restarts by itself")
	f.IntVar(&h.ExecPID, "exec-pid", 0, "The pid an exec'd process keeps")
	f.StringVar(&w.Confirm, "confirm", "", "The file the new binary confirms in")
	f.StringVar(&w.Version, "new-version", "", "The version the new binary confirms")
	f.StringVar(&w.Previous, "previous", "", "The saved old binary")
	f.StringVar(&w.Target, "target", "", "The binary that was replaced")
	f.StringVar(&w.RolledBack, "rolled-back", "", "Where a rollback is recorded")
	f.StringVar(&w.Kind, "kind", "", "hub or syred")
	f.DurationVar(&w.Timeout, "timeout", 2*time.Minute, "How long the new binary has to confirm")
	f.StringVar(&w.DBBackup, "db-backup", "", "The database copy a rollback restores")
	f.StringVar(&w.DB, "db", "", "The database a rollback restores")
	return cmd
}
