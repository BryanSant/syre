package main

import (
	"encoding/json"
	"fmt"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"strings"

	"github.com/BryanSant/syre/internal/controller"
	"github.com/BryanSant/syre/internal/running"
	"github.com/BryanSant/syre/internal/selfupdate"
	"github.com/BryanSant/syre/internal/syrehome"
	"github.com/BryanSant/syre/internal/tray"
	"github.com/BryanSant/syre/internal/worker"
	"github.com/spf13/cobra"
)

// The system tray on a machine (SYR-RREKJ): `syred run` starts `syred tray` for the
// home when no tray runs; on a spoke (no hub here) its menu reads `syred tray-status
// --json`: this machine, its load, active sessions and hub link.

func newTrayCmd() *cobra.Command {
	return &cobra.Command{
		Use:    "tray",
		Short:  "Show the menu bar / system tray icon while syred (or the hub) runs",
		Hidden: true,
		Args:   cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			exe, err := selfupdate.Executable()
			if err != nil {
				return err
			}
			return tray.Run(cmd.Context(), tray.Options{Home: syrehome.StateDir(), Exe: exe, Version: version})
		},
	}
}

func newTrayStatusCmd() *cobra.Command {
	var asJSON bool
	cmd := &cobra.Command{
		Use:    "tray-status",
		Short:  "Print what the tray shows on this machine: its load, active sessions and hub link",
		Hidden: true,
		Args:   cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			s := spokeTraySnapshot(syrehome.StateDir())
			if asJSON {
				return json.NewEncoder(cmd.OutOrStdout()).Encode(s)
			}
			printSpokeSnapshot(cmd.OutOrStdout(), s)
			return nil
		},
	}
	cmd.Flags().BoolVar(&asJSON, "json", false, "Print JSON")
	return cmd
}

// spokeTraySnapshot reads the running syred's link state (worker.LinkStatus).
func spokeTraySnapshot(home string) tray.Snapshot {
	s := tray.Snapshot{Mode: tray.ModeSpoke}
	alive := map[int]bool{}
	for _, e := range running.Running(running.OSProcs{}, home, running.KindSyred) {
		alive[e.PID] = true
	}
	files, _ := filepath.Glob(filepath.Join(running.RunDir(home), "*.link.json"))
	var ls *worker.LinkStatus
	for _, f := range files {
		raw, err := os.ReadFile(f)
		if err != nil {
			continue
		}
		var st worker.LinkStatus
		if json.Unmarshal(raw, &st) != nil || !alive[st.PID] {
			continue
		}
		ls = &st
		break
	}
	if ls == nil {
		s.Error = "syred is not running"
		return s
	}
	s.HubConnected = ls.State == worker.LinkConnected
	switch ls.Transport {
	case "local":
		s.HubHost = "this machine's hub"
	case "ssh":
		s.HubHost = "the hub (over SSH)"
	default:
		s.HubHost = hubHostOf(ls.Peer)
	}
	name := ls.Name
	if name == "" {
		name, _ = os.Hostname()
	}
	m := tray.Machine{Name: name, Status: "online"}
	if !s.HubConnected {
		m.Status = "offline"
	}
	if l := ls.Load; l != nil {
		m.Active = l.Active
		if l.Metrics != nil {
			score, cause := controller.RawLoad(controller.LoadComponents(l.Metrics, l.Cores))
			m.LoadScore, m.LoadLevel, m.LoadCause = score, string(controller.LoadLevelOf(score)), string(cause)
		}
		// A spoke's own row shows its load even while the link is down.
		m.Status = "online"
	}
	s.Machines = []tray.Machine{m}
	s.Sort()
	return s
}

// hubHostOf is the hub's host in a link peer (a URL, or host:port).
func hubHostOf(peer string) string {
	if u, err := url.Parse(peer); err == nil && u.Host != "" {
		return u.Hostname()
	}
	if i := strings.LastIndex(peer, ":"); i > 0 {
		return peer[:i]
	}
	return peer
}

func printSpokeSnapshot(w io.Writer, s tray.Snapshot) {
	fmt.Fprintln(w, tray.LinkLine(s))
	if s.Error != "" {
		fmt.Fprintln(w, s.Error)
	}
	for _, m := range s.Machines {
		fmt.Fprintln(w, tray.MachineLine(m))
	}
}
