package main

import (
	"fmt"
	"io"

	"github.com/BryanSant/syre/internal/install"
	"github.com/BryanSant/syre/internal/running"
	"github.com/BryanSant/syre/internal/syrehome"
	"github.com/spf13/cobra"
)

// newStopper builds the stopper (tests replace it).
var newStopper = func(out io.Writer) (*running.Stopper, error) { return install.NewStopper(out) }

// newStopCmd is `syred stop` (SYR-9K2MB).
func newStopCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "stop",
		Short: "Stop this home's syred, started by hand or by its logon service (which stays installed)",
		Long: `Stop every syred of this Syre home (~/.syre, or --home / $SYRE_HOME): one started by
hand with syred run, and one run by the logon service syred install registered (or the
hub registered for this machine).

syred is asked to shut down cleanly (SIGTERM; on Windows a stop request), given 10
seconds, then forced. A service is stopped through its service manager (launchctl
bootout, systemctl --user stop, schtasks /End), so its keep-alive does not start it
again, and it stays installed. The hub does not restart a stopped syred on its own;
syre open, Add machine in Syre, syred install, or the next login starts it again.

Only processes this home started are stopped: each records its pid and start time in
<home>/run. Another user's, or another home's, syred is never touched. With nothing
running it says so and exits 0.`,
		Example: `  syred stop
  syred --home /var/tmp/syre-dev stop`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			out := cmd.OutOrStdout()
			st, err := newStopper(out)
			if err != nil {
				return err
			}
			home := syrehome.StateDir()
			stopped := false
			for _, o := range st.Stop(cmd.Context(), home, running.KindSyred) {
				fmt.Fprintln(out, "syred: "+o.Line())
				stopped = stopped || o.Stopped || o.Err != nil
			}
			if !stopped {
				fmt.Fprintf(out, "syred: not running (Syre home %s)\n", home)
			}
			return nil
		},
	}
}
