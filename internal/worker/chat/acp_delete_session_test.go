package chat

import (
	"context"
	"fmt"
	"os"
	"strings"
	"testing"
)

func init() {
	if os.Getenv("SYRE_FAKE_SESSION_DELETE") == "1" {
		if err := os.WriteFile(os.Getenv("FAKE_SESSION_DELETE_LOG"), []byte(strings.Join(os.Args[1:], " ")), 0o600); err != nil {
			os.Exit(3)
		}
		if os.Getenv("FAKE_SESSION_DELETE_FAIL") != "" {
			fmt.Fprintln(os.Stderr, "Session not found")
			os.Exit(1)
		}
		os.Exit(0)
	}
}

// TestACPDeleteSession: a probe's session in a CLI that keeps sessions in a database
// (opencode) is deleted with the CLI's own command, and only for a safe session id.
func TestACPDeleteSession(t *testing.T) {
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name, agent, id, fail string
		wantArgs              string
		wantErr               bool
	}{
		{name: "opencode deletes", agent: "opencode", id: "ses_dabb05c15ffewfQXfCO4DW2Rpf", wantArgs: "session delete ses_dabb05c15ffewfQXfCO4DW2Rpf"},
		{name: "a failed delete is an error", agent: "opencode", id: "ses_abcd1234", fail: "1", wantArgs: "session delete ses_abcd1234", wantErr: true},
		{name: "an unsafe id runs nothing", agent: "opencode", id: "../../etc"},
		{name: "an agent without a delete runs nothing", agent: "kiro", id: "ses_abcd1234"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			log := t.TempDir() + "/args"
			acct := Account{Binary: exe, Env: map[string]string{
				"SYRE_FAKE_SESSION_DELETE": "1", "FAKE_SESSION_DELETE_LOG": log, "FAKE_SESSION_DELETE_FAIL": tc.fail,
			}}
			err := acpAdapters[tc.agent].deleteSession(context.Background(), acct, tc.id, t.TempDir())
			if (err != nil) != tc.wantErr {
				t.Fatalf("err = %v, want error %v", err, tc.wantErr)
			}
			got, _ := os.ReadFile(log)
			if string(got) != tc.wantArgs {
				t.Fatalf("ran %q, want %q", got, tc.wantArgs)
			}
		})
	}
}
