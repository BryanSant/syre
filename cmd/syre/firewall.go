package main

import (
	"fmt"
	"net"
	"net/url"
	"os"
	"strconv"

	"github.com/BryanSant/syre/internal/config"
	"github.com/BryanSant/syre/internal/firewall"
	"github.com/spf13/cobra"
)

func newFirewallCmd() *cobra.Command {
	fwCmd := &cobra.Command{
		Use:   "firewall",
		Short: "Check or open the OS firewall for the Syre hub",
		Long: "Inspect the host OS firewall (Windows Defender Firewall, macOS Application\n" +
			"Firewall, or Linux ufw/firewalld) and optionally add an inbound allow rule for\n" +
			"the Syre hub's TCP port so phones and remote machines on your network can reach it.",
	}

	var statusPort int
	var asJSON bool
	statusCmd := &cobra.Command{
		Use:   "status",
		Short: "Check whether the OS firewall allows inbound connections to the hub",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			port := resolveFirewallPort(statusPort)
			exe, _ := os.Executable()
			st := firewall.Detect(exe, port)
			out := cmd.OutOrStdout()
			if asJSON {
				return writeJSONOut(out, st)
			}
			fmt.Fprintf(out, "%s (%s): %s\n", st.Firewall, st.State, st.Summary)
			if st.OpenCommand != "" {
				fmt.Fprintf(out, "To allow inbound connections: %s\n", st.OpenCommand)
			}
			return nil
		},
	}
	statusCmd.Flags().IntVar(&statusPort, "port", 0, "Hub TCP port (default: local hub port or "+config.DefaultPort+")")
	statusCmd.Flags().BoolVar(&asJSON, "json", false, "Output raw JSON")

	var openPort int
	var publicProfile bool
	openCmd := &cobra.Command{
		Use:   "open",
		Short: "Allow inbound TCP connections to the Syre hub in the OS firewall",
		Long: "Add an inbound firewall rule for the Syre hub binary and TCP port.\n" +
			"On Windows this opens the Private network profile by default (use --public to\n" +
			"include Public networks) and triggers a UAC elevation prompt if needed.\n" +
			"On macOS and Linux this uses sudo with socketfilterfw, ufw, or firewall-cmd.",
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			port := resolveFirewallPort(openPort)
			exe, _ := os.Executable()
			if err := firewall.Open(exe, port, firewall.OpenOptions{PublicProfile: publicProfile}); err != nil {
				return err
			}
			st := firewall.Detect(exe, port)
			fmt.Fprintf(cmd.OutOrStdout(), "Firewall updated: %s\n", st.Summary)
			return nil
		},
	}
	openCmd.Flags().IntVar(&openPort, "port", 0, "Hub TCP port (default: local hub port or "+config.DefaultPort+")")
	openCmd.Flags().BoolVar(&publicProfile, "public", false, "Windows only: also allow inbound connections on Public networks")

	fwCmd.AddCommand(statusCmd, openCmd)
	return fwCmd
}

func resolveFirewallPort(flagPort int) int {
	if flagPort > 0 {
		return flagPort
	}
	if h := loadLocalHub(); h.URL != "" {
		if u, err := url.Parse(h.URL); err == nil {
			if p, err := strconv.Atoi(u.Port()); err == nil && p > 0 {
				return p
			}
		}
	}
	if path := defaultHubConfig(); path != "" {
		if cfg, err := config.LoadControllerConfig(path); err == nil && cfg.ListenAddr != "" {
			if _, ps, err := net.SplitHostPort(cfg.ListenAddr); err == nil {
				if p, err := strconv.Atoi(ps); err == nil && p > 0 {
					return p
				}
			}
		}
	}
	p, _ := strconv.Atoi(config.DefaultPort)
	return p
}
