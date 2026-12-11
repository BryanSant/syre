package main

import (
	"github.com/spf13/cobra"

	"github.com/BryanSant/syre/internal/worker"
)

// newExecHostCmd is the hidden command that hosts one fleet command: syred starts it,
// detached, for each command it is asked to run, so the command outlives syred
// (internal/worker/exec_host.go).
func newExecHostCmd() *cobra.Command {
	var dir string
	cmd := &cobra.Command{
		Use:    worker.ExecHostCommand + " --dir <run dir>",
		Short:  "Host one fleet command: run it, enforce its limits, record its end",
		Hidden: true,
		Args:   cobra.NoArgs,
		// The home is not this command's business: it works in --dir only.
		PersistentPreRunE: func(*cobra.Command, []string) error { return nil },
		RunE: func(*cobra.Command, []string) error {
			return worker.RunExecHost(dir)
		},
	}
	cmd.Flags().StringVar(&dir, "dir", "", "The command's directory (request.json is in it)")
	_ = cmd.MarkFlagRequired("dir")
	return cmd
}
