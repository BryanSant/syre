package sshutil

import (
	"context"
	"errors"
	"io"
	"os/exec"
	"runtime"
	"slices"
	"strings"
	"testing"
)

// The attach ssh uses only the hub key, never a personal key, agent or shared
// connection, forwards nothing, and pins host keys.
func TestAttachArgsUseOnlyTheHubKey(t *testing.T) {
	args := AttachArgs(Target{User: "me", Host: "box", Port: "2222"}, "/db/syre-hub-ssh-key", "01890a5d-ac96-774b-bcce-b302099a8057")
	for _, want := range []string{
		"BatchMode=yes", "StrictHostKeyChecking=yes", "IdentitiesOnly=yes", "IdentityAgent=none",
		"ControlMaster=no", "ControlPath=none", "ForwardAgent=no", "ClearAllForwardings=yes",
		"ServerAliveInterval=15", "ServerAliveCountMax=3", "RequestTTY=no", "-T",
	} {
		if !slices.Contains(args, want) {
			t.Errorf("attach argv lacks %s: %q", want, args)
		}
	}
	i := slices.Index(args, "--")
	if i < 0 || args[i+1] != "me@box" || args[i+2] != "syred attach 01890a5d-ac96-774b-bcce-b302099a8057" || len(args) != i+3 {
		t.Fatalf("argv must end with -- dest request: %q", args)
	}
	if k := slices.Index(args, "-i"); k < 0 || k > i || args[k+1] != "/db/syre-hub-ssh-key" {
		t.Fatalf("-i must name the hub key before --: %q", args)
	}
	if p := slices.Index(args, "-p"); p < 0 || args[p+1] != "2222" {
		t.Fatalf("port: %q", args)
	}
}

// CommandConn carries bytes both ways over a child's stdio and reports its stderr.
func TestCommandConn(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("uses sh")
	}
	c, err := StartCommandConn(exec.Command("sh", "-c", `read line; echo "got $line"; echo "Permission denied (publickey)." >&2`))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := c.Write([]byte("hello\n")); err != nil {
		t.Fatal(err)
	}
	out, _ := io.ReadAll(c)
	if string(out) != "got hello\n" {
		t.Fatalf("read %q", out)
	}
	<-c.Done()
	if !strings.Contains(c.Err(), "Permission denied") {
		t.Fatalf("Err() = %q", c.Err())
	}
	_ = c.Close()
	_ = c.Close()
}

func TestUninstallRemoteRunsSyredOverUserSSH(t *testing.T) {
	f := &fakeSSH{knownKey: true, hostBlob: testHostBlob, syred: map[string]fakeCmd{"uninstall": {out: "removed syred-box"}}}
	withFakeSSH(t, f)
	out, err := UninstallRemote(context.Background(), "me@box", "hub1", testWorkerID)
	if err != nil || out != "removed syred-box" {
		t.Fatalf("out=%q err=%v", out, err)
	}
	if calls := f.syredCalls(); !slices.Equal(calls, []string{"uninstall --worker " + testWorkerID + " --hub hub1"}) {
		t.Fatalf("calls = %q", calls)
	}
	if n := f.sshConnections(); n != 1 {
		t.Fatalf("ssh connections = %d, want 1", n)
	}
	for _, c := range f.calls {
		if slices.Contains(c, "IdentitiesOnly=yes") {
			t.Fatalf("removal uses the user's SSH access, not the hub key: %q", c)
		}
	}

	// A failing uninstall reports what it printed.
	f1 := &fakeSSH{knownKey: true, hostBlob: testHostBlob, syred: map[string]fakeCmd{"uninstall": {out: "permission denied", code: 1}}}
	withFakeSSH(t, f1)
	if _, err := UninstallRemote(context.Background(), "me@box", "hub1", testWorkerID); err == nil || !strings.Contains(err.Error(), "permission denied") {
		t.Fatalf("err = %v", err)
	}

	// No syred on the host: nothing to remove.
	f2 := &fakeSSH{knownKey: true, hostBlob: testHostBlob, syredAt: fakeSyredMissing}
	withFakeSSH(t, f2)
	if out, err := UninstallRemote(context.Background(), "me@box", "hub1", testWorkerID); err != nil || !strings.Contains(out, "not installed") {
		t.Fatalf("out=%q err=%v", out, err)
	}

	// An unreachable host is reported as such, so the hub retries later.
	f3 := &fakeSSH{knownKey: true, hostBlob: testHostBlob, unreachable: errors.New("ssh: connect to host box port 22: Operation timed out")}
	withFakeSSH(t, f3)
	if _, err := UninstallRemote(context.Background(), "me@box", "hub1", testWorkerID); !errors.Is(err, ErrUnreachable) {
		t.Fatalf("unreachable host: err = %v, want ErrUnreachable", err)
	}
}

// StatusRemote runs `syred status --json` in the probe: one connection.
func TestStatusRemote(t *testing.T) {
	f := &fakeSSH{knownKey: true, hostBlob: testHostBlob, syred: map[string]fakeCmd{"status": {out: `{"running":false}`}}}
	withFakeSSH(t, f)
	out, err := StatusRemote(context.Background(), "me@box", "box")
	if err != nil || out != `{"running":false}` || f.sshConnections() != 1 {
		t.Fatalf("out=%q err=%v connections=%d", out, err, f.sshConnections())
	}
	if calls := f.syredCalls(); !slices.Equal(calls, []string{"status --json --name box"}) {
		t.Fatalf("calls = %q", calls)
	}
	f2 := &fakeSSH{knownKey: true, hostBlob: testHostBlob, syredAt: fakeSyredMissing}
	withFakeSSH(t, f2)
	if _, err := StatusRemote(context.Background(), "me@box", "box"); !errors.Is(err, ErrNoSyred) {
		t.Fatalf("err = %v, want ErrNoSyred", err)
	}
}

// A Windows host runs the same uninstall through PowerShell.
func TestUninstallRemoteWindows(t *testing.T) {
	const exe = `C:\Users\me\AppData\Local\Programs\syred\syred.exe`
	f := &fakeSSH{knownKey: true, hostBlob: testHostBlob, windows: map[scriptStep]fakeCmd{
		stepWinArch: {out: "Win32NT\r\nAMD64\r\n"},
		stepFind:    {out: "found:" + exe + "\r\nmanaged:" + exe + "\r\n"},
		stepAction:  {out: "Deleted scheduled task \\syred\r\nRemoved the scheduled task for win\r\n"},
	}}
	withFakeSSH(t, f)
	out, err := UninstallRemote(context.Background(), "me@win", "hub1", testWorkerID)
	if err != nil || !strings.Contains(out, "Removed the scheduled task") {
		t.Fatalf("out=%q err=%v", out, err)
	}
	if indexOf(f.scripts(), "& $p 'uninstall' '--worker' '"+testWorkerID+"' '--hub' 'hub1'") < 0 {
		t.Fatalf("no syred uninstall on Windows: %q", f.scripts())
	}
}
