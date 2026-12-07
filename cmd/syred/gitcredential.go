package main

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"path/filepath"
	"strings"

	"github.com/spf13/cobra"

	"github.com/BryanSant/syre/internal/worker"
)

// The git host (docs/design/githost.md): syred's clones of the hub's hosted repos use
// `syred git-credential` as their credential helper, which hands git this machine's
// credential (the one `syred join` saved, or the one the hub sent a machine it attaches
// to itself). It never stores or erases anything: the credential is the hub's to rotate.

// gitCredentialHelper is the credential.helper value for identity workerID of the syred
// at exe with Syre home home: a shell command git runs with "get", "store" or "erase".
func gitCredentialHelper(exe, home, workerID string) string {
	if exe == "" || workerID == "" {
		return ""
	}
	h := "!" + shQuote(filepath.ToSlash(exe))
	if home != "" {
		h += " --home " + shQuote(filepath.ToSlash(home))
	}
	return h + " git-credential --id " + shQuote(workerID)
}

// shQuote quotes s for the POSIX shell git runs helpers with.
func shQuote(s string) string { return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'" }

func newGitCredentialCmd() *cobra.Command {
	var id string
	cmd := &cobra.Command{
		Use:   "git-credential get|store|erase",
		Short: "Git credential helper: this machine's credential for the hub's hosted repos",
		Long: `A git credential helper (git config credential.helper) that answers "get" with
this machine's hub credential, for the clones syred makes of the repos the hub hosts.
syred configures it in those clones itself; "store" and "erase" do nothing.`,
		Args:   cobra.ExactArgs(1),
		Hidden: true,
		RunE: func(cmd *cobra.Command, args []string) error {
			return runGitCredential(cmd.InOrStdin(), cmd.OutOrStdout(), args[0], id)
		},
	}
	cmd.Flags().StringVar(&id, "id", "", "The syred identity (worker id) whose credential to hand out")
	return cmd
}

// runGitCredential answers one git credential helper request.
func runGitCredential(in io.Reader, out io.Writer, action, workerID string) error {
	// git writes the request (protocol=, host=, path=, …) and a blank line.
	sc := bufio.NewScanner(in)
	for sc.Scan() && strings.TrimSpace(sc.Text()) != "" {
	}
	switch action {
	case "get":
		cred, err := worker.LoadCredential("", workerID)
		if errors.Is(err, worker.ErrNoCredential) {
			// Nothing to offer: git tries its next helper.
			return nil
		}
		if err != nil {
			return err
		}
		_, err = fmt.Fprintf(out, "username=syre-machine\npassword=%s\n", cred)
		return err
	case "store", "erase":
		return nil
	}
	return fmt.Errorf("unknown credential helper action %q", action)
}
