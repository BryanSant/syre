package main

import (
	"fmt"

	"github.com/BryanSant/syre/internal/selfupdate"
	"github.com/BryanSant/syre/internal/store/sqlite"
	"github.com/spf13/cobra"
)

// newSchemaChecksumCmd is the hidden command a hub runs on a staged release before it
// swaps binaries: a release whose schema checksum differs cannot open this hub's
// database, so the update stops there and says the home must be set up fresh.
func newSchemaChecksumCmd() *cobra.Command {
	return &cobra.Command{
		Use:    selfupdate.SchemaCommand,
		Short:  "Print the checksum of the database schema this build uses",
		Hidden: true,
		Args:   cobra.NoArgs,
		// Touches no home: it only reports a property of the binary.
		PersistentPreRunE: func(*cobra.Command, []string) error { return nil },
		RunE: func(cmd *cobra.Command, _ []string) error {
			_, err := fmt.Fprintln(cmd.OutOrStdout(), sqlite.SchemaChecksum())
			return err
		},
	}
}
