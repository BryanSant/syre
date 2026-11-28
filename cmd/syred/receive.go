package main

import (
	"os"
	"os/signal"
	"syscall"

	"github.com/BryanSant/syre/internal/worker"
	"github.com/spf13/cobra"
)

// newReceiveCmd is the forced command of a peer daemon's line in authorized_keys
// (SYR-M32P9): it takes one hub-granted transfer from that peer on stdin and stages it.
func newReceiveCmd() *cobra.Command {
	var from, stateDir string
	cmd := &cobra.Command{
		Use:    "receive --from=<peer worker id>",
		Short:  "Receive one granted transfer from a peer daemon (the forced command of its peer line)",
		Hidden: true,
		Args:   cobra.ArbitraryArgs, // sshd passes nothing; the sender's request is ignored
		RunE: func(cmd *cobra.Command, _ []string) error {
			_, forced := os.LookupEnv("SSH_ORIGINAL_COMMAND")
			ctx, cancel := signal.NotifyContext(cmd.Context(), os.Interrupt, syscall.SIGTERM)
			defer cancel()
			cmd.SilenceUsage = true
			return worker.RunReceive(ctx, worker.ReceiveOptions{
				StateDir: worker.ReceiveStateDir(stateDir),
				From:     from,
				Forced:   forced,
			}, os.Stdin, os.Stdout)
		},
	}
	cmd.Flags().StringVar(&from, "from", "", "The sending peer's worker id (set in authorized_keys)")
	cmd.Flags().StringVar(&stateDir, "state-dir", "", "The receiving daemon's state directory (set in authorized_keys when not the default)")
	return cmd
}
