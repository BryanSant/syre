package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/url"
	"strings"
	"time"

	"github.com/BryanSant/syre/internal/audit"
	"github.com/BryanSant/syre/internal/fleetupdate"
	"github.com/BryanSant/syre/internal/release"
	"github.com/BryanSant/syre/internal/selfupdate"
	"github.com/BryanSant/syre/internal/syrehome"
	"github.com/BryanSant/syre/internal/tray"
	"github.com/spf13/cobra"
)

// The system tray (SYR-RREKJ): `syre serve` starts `syre tray` for the home; its menu
// reads `syre tray-status --json` each time it opens.

func newTrayCmd() *cobra.Command {
	return &cobra.Command{
		Use:    "tray",
		Short:  "Show Syre's menu bar / system tray icon while the hub or syred runs",
		Hidden: true,
		Args:   cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			home, err := configDir()
			if err != nil {
				return err
			}
			syrehome.LeaveHome(home)
			exe, err := selfupdate.Executable()
			if err != nil {
				return err
			}
			return tray.Run(cmd.Context(), tray.Options{Home: home, Exe: exe, Version: version})
		},
	}
}

func newTrayStatusCmd() *cobra.Command {
	var asJSON bool
	cmd := &cobra.Command{
		Use:    "tray-status",
		Short:  "Print what the tray shows: the fleet's machines, their load and active sessions",
		Hidden: true,
		Args:   cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			s := hubTraySnapshot(cmd.Context())
			return printTraySnapshot(cmd.OutOrStdout(), s, asJSON)
		},
	}
	cmd.Flags().BoolVar(&asJSON, "json", false, "Print JSON")
	return cmd
}

// hubTraySnapshot reads the fleet from this machine's hub.
func hubTraySnapshot(ctx context.Context) tray.Snapshot {
	ctx, cancel := context.WithTimeout(ctx, 6*time.Second)
	defer cancel()
	t := resolveHub("", "", "")
	c := newHubClient(t, audit.SourceCLI)
	s := tray.Snapshot{Mode: tray.ModeHub, HubConnected: true}
	if u, err := url.Parse(t.URL); err == nil {
		s.HubHost = u.Host
	}
	fleet, err := c.FleetStatus(ctx)
	if err != nil {
		s.Error = "The hub does not answer"
		return s
	}
	for _, w := range fleet.Workers {
		m := tray.Machine{Name: w.Name, SID: w.SID, Status: string(w.Status), Active: w.ActiveTasks}
		if w.Load != nil {
			m.LoadScore, m.LoadLevel, m.LoadCause = w.Load.Score, string(w.Load.Level), string(w.Load.Cause)
		}
		s.Machines = append(s.Machines, m)
	}
	var upd fleetupdate.UpdateStatus
	if err := c.DoJSON(ctx, "GET", "/api/update", nil, &upd); err == nil && upd.Latest != "" && release.Newer(upd.Latest, upd.Current) {
		s.UpdateAvailable = upd.Latest
	}
	s.Sort()
	return s
}

func printTraySnapshot(w io.Writer, s tray.Snapshot, asJSON bool) error {
	if asJSON {
		return json.NewEncoder(w).Encode(s)
	}
	if s.Mode == tray.ModeSpoke {
		fmt.Fprintln(w, tray.LinkLine(s))
	}
	if s.Error != "" {
		fmt.Fprintln(w, s.Error)
	}
	for _, m := range s.Machines {
		fmt.Fprintln(w, strings.TrimSpace(tray.MachineLine(m)))
	}
	return nil
}
