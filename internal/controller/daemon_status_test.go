package controller

import (
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/BryanSant/syre/internal/fleetapi"
	"github.com/BryanSant/syre/internal/sshutil"
	"github.com/BryanSant/syre/internal/store"
)

func (lt *launchTest) daemonStatus(t *testing.T, id string) fleetapi.MachineDaemonStatus {
	t.Helper()
	resp := doReq(t, http.MethodGet, lt.ts.URL+"/api/workers/"+id+"/daemon?fresh=1", nil, nil)
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("daemon status %s: %d %s", id, resp.StatusCode, b)
	}
	var v fleetapi.MachineDaemonStatus
	if err := json.Unmarshal(b, &v); err != nil {
		t.Fatal(err)
	}
	return v
}

// The hub asks a machine it starts why its syred is not running: its own with `syred
// status --json`, an SSH machine over the user's SSH; one it cannot reach or does not
// manage gets a statement that it cannot ask.
func TestWorkerDaemonStatusSaysWhyItIsOffline(t *testing.T) {
	t.Parallel()
	lt := newLaunchTest(t)
	ctx := context.Background()
	for _, w := range []store.Worker{
		{ID: localID, Name: "hubhost", Launch: store.LaunchLocal},
		{ID: remoteID, Name: "box", Launch: store.LaunchSSH, SSHTarget: "me@box"},
		{ID: otherID, Name: "joined", Launch: store.LaunchManual},
	} {
		if _, err := lt.st.EnsureWorker(ctx, w); err != nil {
			t.Fatal(err)
		}
	}
	lt.runner.status = `{"installed":true,"running":false,"failure":{"at":"2026-12-05T10:00:00Z","code":78,"refused":true,` +
		`"reason":"invalid isolation \"teleport\"","remedy":"fix /h/syred.toml"}}`
	v := lt.daemonStatus(t, localID)
	if v.Via != "local" || v.Report == nil || !strings.Contains(v.Summary, `syred refused to start: invalid isolation "teleport"; fix /h/syred.toml`) {
		t.Fatalf("local: %+v", v)
	}
	if got := lt.runner.subcommands(); !strings.Contains(fmt.Sprint(got), "status") {
		t.Fatalf("ran %v", got)
	}

	var asked []string
	lt.srv.launch.statusRemote = func(_ context.Context, target, name string) (string, error) {
		asked = append(asked, target+" "+name)
		return "Welcome!\n" + `{"installed":true,"running":false,"failure":{"at":"2026-12-05T10:00:00Z","code":1,"reason":"socket path too long","log":"/h/logs/syred.log"}}`, nil
	}
	v = lt.daemonStatus(t, remoteID)
	if v.Via != "ssh" || !strings.Contains(v.Summary, "syred exited with status 1: socket path too long (log: /h/logs/syred.log)") ||
		len(asked) != 1 || asked[0] != "me@box box" {
		t.Fatalf("ssh: %+v asked %v", v, asked)
	}
	lt.srv.launch.statusRemote = func(context.Context, string, string) (string, error) {
		return "", fmt.Errorf("ssh me@box: %w: timeout", sshutil.ErrUnreachable)
	}
	v = lt.daemonStatus(t, remoteID)
	if v.CannotAsk == "" || !strings.Contains(v.Summary, "cannot ask") || !strings.Contains(v.Summary, "SSH cannot reach me@box") {
		t.Fatalf("unreachable: %+v", v)
	}
	lt.srv.launch.statusRemote = func(context.Context, string, string) (string, error) {
		return "bash: syred: command not found", errors.New("exit status 127")
	}
	if v = lt.daemonStatus(t, remoteID); !strings.Contains(v.Summary, "could not read the answer: exit status 127") {
		t.Fatalf("garbled: %+v", v)
	}
	v = lt.daemonStatus(t, otherID)
	if v.CannotAsk == "" || !strings.Contains(v.Summary, "joined with a code") {
		t.Fatalf("manual: %+v", v)
	}
}

// A guest whose host syred is offline cannot be asked: the answer says so.
func TestWorkerDaemonStatusGuestOfAnOfflineHost(t *testing.T) {
	t.Parallel()
	lt := newLaunchTest(t)
	const guestID = "01890a5d-ac96-774b-bcce-b302099a8060"
	if _, err := lt.st.EnsureWorker(context.Background(), store.Worker{ID: guestID, Name: "ubuntu", Launch: store.LaunchGuest,
		SSHTarget: "me@box", ParentWorkerID: remoteID, GuestKind: "wsl", GuestTarget: "Ubuntu"}); err != nil {
		t.Fatal(err)
	}
	v := lt.daemonStatus(t, guestID)
	if v.Via != "" || !strings.Contains(v.CannotAsk, "host is offline") || !strings.Contains(v.Summary, "cannot ask") {
		t.Fatalf("guest: %+v", v)
	}
}
