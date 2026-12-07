package main

import (
	"bufio"
	"fmt"
	"io"
	"strings"

	"github.com/spf13/cobra"
)

// syre git-credential (docs/design/githost.md): a git credential helper that hands git
// the device credential `syre login` saved for the hub a request goes to, so a person
// clones and pushes the hub's hosted repos with the sign-in they already have. For a
// hub on this machine (a loopback URL) without a login it falls back to the hub's
// recovery key, as every other syre command does. It never stores or erases anything.

func newGitCredentialCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "git-credential get|store|erase",
		Short: "Git credential helper: your Syre sign-in for the hub's hosted repos",
		Long: `A git credential helper that answers "get" with the device credential
` + "`syre login`" + ` saved for the hub a git request goes to (the recovery key for a hub on
this machine you have not logged in to). Configure it for your hub once:

  git config --global credential.http://hub.example:8420.helper '!syre git-credential'

then clone a hosted repo with the URL Projects and repos shows
(http://hub.example:8420/git/<project>/<repo>.git). "store" and "erase" do nothing:
the credential is the one ` + "`syre login`" + ` manages.`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			return runGitCredential(cmd.InOrStdin(), cmd.OutOrStdout(), args[0])
		},
	}
}

// runGitCredential answers one git credential helper request.
func runGitCredential(in io.Reader, out io.Writer, action string) error {
	req := map[string]string{}
	sc := bufio.NewScanner(in)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" {
			break
		}
		if k, v, ok := strings.Cut(line, "="); ok {
			req[k] = v
		}
	}
	switch action {
	case "get":
	case "store", "erase":
		return nil
	default:
		return fmt.Errorf("unknown credential helper action %q", action)
	}
	if req["protocol"] != "http" && req["protocol"] != "https" || req["host"] == "" {
		return nil
	}
	hub, err := normalizeHubURL(req["protocol"] + "://" + req["host"])
	if err != nil {
		return nil //nolint:nilerr // not a hub URL: nothing to offer, git tries its next helper
	}
	token := ""
	if creds, _, err := loadCredentials(); err == nil {
		token = creds.Hubs[hub].Token
	}
	if token == "" && isLoopbackURL(hub) {
		// Only ever sent to this machine: the recovery key never leaves it.
		if saved, err := readTokensFile(localTokensFile("")); err == nil {
			token = saved.RecoveryKey
		}
	}
	if token == "" {
		return nil
	}
	_, err = fmt.Fprintf(out, "username=syre\npassword=%s\n", token)
	return err
}
