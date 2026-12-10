package worker

import (
	"context"
	"encoding/json/v2"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/BryanSant/syre/internal/ids"
)

// The content of an identity file is not a worker id: the error says what one looks
// like, where it is, and names the id the pasted content holds.
func TestCheckWorkerID(t *testing.T) {
	t.Parallel()
	id := ids.UUID()
	if err := CheckWorkerID("/s", id); err != nil {
		t.Fatalf("%s: %v", id, err)
	}
	raw, _ := json.Marshal(identityRecord{ID: id, OSMachineHash: "abc"})
	for _, bad := range []string{string(raw), "mk7q2", strings.ToUpper(id)} {
		err := CheckWorkerID("/s", bad)
		if !errors.Is(err, ErrInvalidWorkerID) {
			t.Fatalf("%q: %v", bad, err)
		}
		for _, want := range []string{"a worker id is a UUID", filepath.Join("/s", "worker-id-<name>-<isolation>"), "--all"} {
			if !strings.Contains(err.Error(), want) {
				t.Errorf("%q: error %q lacks %q", bad, err, want)
			}
		}
	}
	if err := CheckWorkerID("/s", string(raw)); !strings.Contains(err.Error(), "its worker id is "+id) {
		t.Errorf("identity file content: %v", err)
	}
}

// --all removes every identity on a home shared by a host and two containers (a service
// and two nohup daemons), an identity file with nothing installed, and their state; then
// the shared files, once. machine-id stays.
func TestRemoveAll(t *testing.T) {
	a := newSharedAccount(t)
	host, box1 := a.identity("bocabox"), a.identity("bocabox-1")
	a.identity("bocabox-2")
	stale := a.identity("gone")
	hostCfg := a.service("", "bocabox")
	box1Cfg := a.nohup("bocabox-1", 4101)
	box2Cfg := a.nohup("bocabox-2", 4102)
	if err := os.MkdirAll(filepath.Join(a.state, "credentials"), 0o700); err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{host, box1, stale} {
		if err := os.WriteFile(CredentialPath(a.state, id), []byte("cred"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	machineID := filepath.Join(a.state, "machine-id")
	if err := os.WriteFile(machineID, []byte("m\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	a.deployed("prod")

	plan, err := a.uninstaller(false).PlanAll()
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"Would remove the nohup daemon bocabox-1", "Would remove the nohup daemon bocabox-2", "for bocabox", CredentialPath(a.state, stale), "Would remove the agent hooks", "Would remove the deployed services syre-deploy-shop.prod.api.service"} {
		if !strings.Contains(strings.Join(plan, "\n"), want) {
			t.Errorf("plan lacks %q:\n%s", want, strings.Join(plan, "\n"))
		}
	}
	if len(a.killed) != 0 || len(a.runner.calls) != 0 || a.hooksRm != 0 || !fileExists(hostCfg) || !fileExists(CredentialPath(a.state, stale)) {
		t.Fatal("the dry run changed something")
	}

	rep, err := a.uninstaller(false).RemoveAll(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	slices.Sort(a.killed)
	if !slices.Equal(a.killed, []int{4101, 4102}) {
		t.Errorf("killed %v, want both nohup daemons", a.killed)
	}
	for _, p := range []string{hostCfg, box1Cfg, box2Cfg, CredentialPath(a.state, host), CredentialPath(a.state, stale)} {
		if fileExists(p) {
			t.Errorf("%s left behind", p)
		}
	}
	if left, _ := filepath.Glob(filepath.Join(a.state, "worker-id-*")); len(left) != 0 {
		t.Errorf("identity files left: %v", left)
	}
	if rep.Services != 1 || len(a.runner.calls) == 0 || a.hooksRm != 1 || len(a.decommissioned) != 1 {
		t.Errorf("rep=%+v calls=%v hooks=%d decommissioned=%v", rep, a.runner.calls, a.hooksRm, a.decommissioned)
	}
	if !fileExists(machineID) {
		t.Error("machine-id removed")
	}
	if strings.Contains(strings.Join(rep.Lines(), "\n"), "still used by") {
		t.Errorf("shared files kept for an identity --all removed:\n%s", strings.Join(rep.Lines(), "\n"))
	}

	// Again: nothing is left to remove (no hooks, no deployed services), and the report
	// says so.
	again := a.uninstaller(false)
	again.RemoveHooks = func() ([]string, error) { return nil, nil }
	again.Decommission = func(context.Context, string) ([]string, error) { return nil, nil }
	rep, err = again.RemoveAll(context.Background())
	if err != nil || rep.Found || !strings.Contains(strings.Join(rep.Lines(), "\n"), "Nothing of syred is installed on this account") {
		t.Fatalf("second run: rep=%+v lines=%q err=%v", rep, rep.Lines(), err)
	}
}
