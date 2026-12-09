package sshutil

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/BryanSant/syre/internal/install"
	"github.com/BryanSant/syre/internal/release"
)

// scripts returns the script every ssh connection ran (a Windows one decoded).
func (f *fakeSSH) scripts() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []string
	for i, c := range f.calls {
		if c[0] != "ssh" || slices.Contains(c, "-G") {
			continue
		}
		if _, ps := decodePS(c[len(c)-1]); ps {
			if s, ok := decodeWindowsScript(f.stdins[i]); ok {
				out = append(out, "PS> "+s)
				continue
			}
		}
		out = append(out, string(f.stdins[i]))
	}
	return out
}

func indexOf(cmds []string, sub string) int {
	return slices.IndexFunc(cmds, func(c string) bool { return strings.Contains(c, sub) })
}

func lastSCP(f *fakeSSH) []string {
	var scp []string
	for _, c := range f.calls {
		if c[0] == "scp" {
			scp = c
		}
	}
	return scp
}

func writeDist(t *testing.T, name string) {
	t.Helper()
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, "dist"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "dist", name), []byte("bin"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Chdir(dir)
}

func TestBootstrapUsesSyredInstall(t *testing.T) {
	f := &fakeSSH{knownKey: true, hostBlob: testHostBlob}
	withFakeSSH(t, f)
	res := BootstrapRemoteWorker(context.Background(), BootstrapOptions{
		Target:  "me@box",
		HubKey:  testGrant(),
		Sandbox: true,
	})
	if !res.OK || res.WorkerID != testWorkerID || res.Name != "box" || res.ServiceMode != "systemd" || res.StartDeferred {
		t.Fatalf("result = %+v", res)
	}
	calls := f.syredCalls()
	id := slices.Index(calls, "id --name box --host-group box")
	hooks := slices.Index(calls, "install-hooks")
	inst := slices.Index(calls, "install --name box --host-group box --sandbox")
	if id < 0 || hooks < 0 || inst < 0 || id > inst {
		t.Fatalf("want syred id, install-hooks, then install; got %q", calls)
	}
	for _, c := range f.scripts() {
		if strings.Contains(c, "systemctl") || strings.Contains(c, "nohup") || strings.Contains(c, "worker.toml") {
			t.Fatalf("bootstrap must leave the service to syred install, ran %q", c)
		}
	}
}

func TestBootstrapCopiesMissingBinary(t *testing.T) {
	writeDist(t, "syred-linux-amd64")
	f := &fakeSSH{knownKey: true, hostBlob: testHostBlob, syredAt: fakeSyredMissing}
	withFakeSSH(t, f)
	res := BootstrapRemoteWorker(context.Background(), BootstrapOptions{Target: "box"})
	if !res.OK || res.SyredPath != f.syredPath() || res.WorkerID != testWorkerID {
		t.Fatalf("bootstrap failed: %+v", res)
	}
	scp := lastSCP(f)
	if scp == nil || !strings.HasSuffix(scp[len(scp)-2], filepath.Join("dist", "syred-linux-amd64")) || scp[len(scp)-1] != "box:~/.local/bin/syred.new" {
		t.Fatalf("scp = %q", scp)
	}
	// The setup script moved the copy into place (and ran it).
	if _, err := os.Stat(f.syredPath() + ".new"); !os.IsNotExist(err) {
		t.Fatalf("copied binary not moved into place: %v", err)
	}
	if info, err := os.Stat(f.syredPath()); err != nil || info.Mode().Perm()&0o100 == 0 {
		t.Fatalf("copied binary not executable: %v %v", info, err)
	}
	if n := f.sshConnections(); n != 2 {
		t.Fatalf("ssh connections = %d, want 2 (and a scp)", n)
	}
}

// A syred that differs from the hub's build is replaced (renamed over, so a running
// daemon is unaffected); a matching one is left alone.
func TestBootstrapUpdatesDifferentBinary(t *testing.T) {
	writeDist(t, "syred-linux-amd64") // contents "bin"
	want, _ := release.FileSHA256(filepath.Join("dist", "syred-linux-amd64"))
	for _, tc := range []struct {
		remoteHash string
		wantCopy   bool
	}{
		{"9e8e1b5a6d4ffdc52ac7a0d1e2c4dd1b3d5a2b4f5e9d2a4e6b8c0d1e2f3a4b5c", true},
		{strings.ToUpper(want), false},
		{"", false},
	} {
		f := &fakeSSH{knownKey: true, hostBlob: testHostBlob, syredAt: fakeSyredOnPath, hash: tc.remoteHash}
		withFakeSSH(t, f)
		res := BootstrapRemoteWorker(context.Background(), BootstrapOptions{Target: "box"})
		if !res.OK {
			t.Fatalf("bootstrap failed: %+v", res)
		}
		onPath := filepath.Join(f.bin, "syred")
		copied := lastSCP(f) != nil
		if copied != tc.wantCopy || (copied && res.SyredPath != f.syredPath()) || (!copied && res.SyredPath != onPath) {
			t.Fatalf("remote hash %q: copied=%v path=%s", tc.remoteHash, copied, res.SyredPath)
		}
	}
}

func TestBootstrapFallsBackToNohupWithoutUserSystemd(t *testing.T) {
	f := &fakeSSH{knownKey: true, hostBlob: testHostBlob, syred: map[string]fakeCmd{
		"install": {out: "Error: " + install.NoUserManagerText + " (exit status 1).", code: 1},
	}}
	withFakeSSH(t, f)
	res := BootstrapRemoteWorker(context.Background(), BootstrapOptions{Target: "box", HubKey: testGrant()})
	if !res.OK || res.ServiceMode != "nohup" || res.WorkerID != testWorkerID {
		t.Fatalf("result = %+v", res)
	}
	// install failed before writing anything; an uninstall would remove the config and
	// unit of a host sharing this home directory.
	calls := f.syredCalls()
	if indexOf(calls, "uninstall") >= 0 {
		t.Fatalf("the nohup fallback must not run uninstall: %q", calls)
	}
	cfgPath := filepath.Join(f.home, ".syre", "syred-nohup-box.toml")
	cfg, err := os.ReadFile(cfgPath)
	if err != nil || !strings.Contains(string(cfg), "name = 'box'") || strings.Contains(string(cfg), "controller") {
		t.Fatalf("nohup config %q (err %v): the daemon serves the hub on its local socket, no controller URL", cfg, err)
	}
	if info, _ := os.Stat(cfgPath); info.Mode().Perm() != 0o600 {
		t.Fatalf("nohup config mode = %o", info.Mode().Perm())
	}
	if last := calls[len(calls)-1]; last != "start-detached --config "+cfgPath {
		t.Fatalf("nohup start = %q; calls %q", last, calls)
	}
}

func TestBootstrapInstallFailureIsReported(t *testing.T) {
	f := &fakeSSH{knownKey: true, hostBlob: testHostBlob, syred: map[string]fakeCmd{
		"install": {out: "Error: launchctl bootstrap gui/501: Bootstrap failed: 125", code: 1},
	}}
	withFakeSSH(t, f)
	res := BootstrapRemoteWorker(context.Background(), BootstrapOptions{Target: "box"})
	if res.OK || res.Stage != "configuring_service" || !strings.Contains(res.Error, "launchctl bootstrap") {
		t.Fatalf("result = %+v", res)
	}
}

// A failed step stops the script: no step after it runs.
func TestBootstrapIDFailureStopsTheScript(t *testing.T) {
	f := &fakeSSH{knownKey: true, hostBlob: testHostBlob, syred: map[string]fakeCmd{
		"id": {out: "unknown command \"id\"", code: 2},
	}}
	withFakeSSH(t, f)
	res := BootstrapRemoteWorker(context.Background(), BootstrapOptions{Target: "box", HubKey: testGrant()})
	if res.OK || res.Stage != "installing_daemon" || !strings.Contains(res.Error, `unknown command "id"`) {
		t.Fatalf("result = %+v", res)
	}
	if calls := f.syredCalls(); calls[len(calls)-1] != "id --name box --host-group box" {
		t.Fatalf("steps ran after the failed id: %q", calls)
	}
}

// windowsAnswers is a Windows host where syred is missing.
func windowsAnswers(exe string) map[scriptStep]fakeCmd {
	return map[scriptStep]fakeCmd{
		stepWinArch: {out: "Win32NT\r\nAMD64\r\n"},
		stepFind:    {out: "missing:" + exe + "\r\nmanaged:" + exe + "\r\n"},
		stepID:      {out: testWorkerID + "\r\n"},
		stepHubKey:  {out: `hub key allowed in C:\ProgramData\ssh\administrators_authorized_keys`},
		stepInstall: {out: "Registered scheduled task"},
	}
}

func TestBootstrapWindows(t *testing.T) {
	writeDist(t, "syred-windows-amd64.exe")
	const exe = `C:\Users\me\AppData\Local\Programs\syred\syred.exe`
	answers := windowsAnswers(exe)
	answers[stepStartWait] = fakeCmd{out: "syred \\syred\r\n  Installed  : yes\r\n  Running    : no\r\n"}
	f := &fakeSSH{knownKey: true, hostBlob: testHostBlob, windows: answers}
	withFakeSSH(t, f)
	res := BootstrapRemoteWorker(context.Background(), BootstrapOptions{Target: "bryan@winbox", HubKey: testGrant()})
	if !res.OK || res.RemoteOS != "windows" || res.RemoteArch != "amd64" || res.ServiceMode != "schtasks" ||
		res.WorkerID != testWorkerID || !res.StartDeferred || !strings.Contains(res.Message, "next Windows login") {
		t.Fatalf("result = %+v", res)
	}
	scp := lastSCP(f)
	if scp == nil || scp[len(scp)-1] != "bryan@winbox:/C:/Users/me/AppData/Local/Programs/syred/syred.exe.new" {
		t.Fatalf("scp = %q", scp)
	}
	// The POSIX probe, the Windows probe and the setup script.
	scripts := f.scripts()
	if len(scripts) != 3 {
		t.Fatalf("scripts = %q", scripts)
	}
	probe, setup := scripts[1], scripts[2]
	if !strings.Contains(probe, "New-Item -ItemType Directory") {
		t.Fatalf("the probe creates syred's directory: %q", probe)
	}
	key := strings.Index(setup, "'"+testHubPub+"' | & $x 'hub-key' 'add' '--hub' 'hub1' '--worker' $w")
	inst := strings.Index(setup, "& $x 'install' '--name' 'winbox' '--host-group' 'winbox'")
	if key < 0 || inst < 0 || key > inst || strings.Contains(setup, "--controller") {
		t.Fatalf("setup script = %q", setup)
	}
	if !strings.Contains(setup, "$x = '"+exe+"'") || !strings.Contains(setup, `Move-Item -LiteralPath "$x.new"`) || !strings.Contains(setup, "'install-hooks'") {
		t.Fatalf("missing the move into place or install-hooks: %q", setup)
	}
	// The status check starts the task now and waits for the daemon.
	if st := strings.Index(setup, "'status' '--name' 'winbox' '--start' '--wait' '20s'"); st < inst {
		t.Fatalf("no status --start after install: %q", setup)
	}
	for _, c := range f.calls {
		if c[0] == "ssh" && strings.Contains(strings.Join(c, " "), "AAAAC3NzaC1lZDI1NTE5") {
			t.Fatalf("hub key in argv: %q", c)
		}
	}
}

// After an upgrade the task comes up within the wait: the bootstrap says it runs, not
// that it starts at the next login.
func TestBootstrapWindowsReportsRunning(t *testing.T) {
	writeDist(t, "syred-windows-amd64.exe")
	const exe = `C:\Users\me\AppData\Local\Programs\syred\syred.exe`
	answers := windowsAnswers(exe)
	answers[stepStartWait] = fakeCmd{out: "syred \\syred-winbox\r\n  Installed  : yes\r\n  Running    : yes\r\n  State      : Ready (daemon answering)\r\n"}
	f := &fakeSSH{knownKey: true, hostBlob: testHostBlob, windows: answers}
	withFakeSSH(t, f)
	res := BootstrapRemoteWorker(context.Background(), BootstrapOptions{Target: "bryan@winbox"})
	if !res.OK || res.StartDeferred || strings.Contains(res.Message, "next Windows login") {
		t.Fatalf("result = %+v", res)
	}
	var detail string
	for _, s := range res.Stages {
		if s.Stage == "configuring_service" {
			detail = s.Detail
		}
	}
	if detail != "running (started via schtasks)" {
		t.Fatalf("stage detail %q", detail)
	}
}

func TestParseWindowsArch(t *testing.T) {
	cases := map[string]string{
		"Win32NT\r\nAMD64\r\n":   "amd64",
		"  Win32NT\nARM64\n":     "arm64",
		"Win32NT\r\n\r\nx86\r\n": "386",
	}
	for in, want := range cases {
		if got, ok := parseWindowsArch(in); !ok || got != want {
			t.Errorf("parseWindowsArch(%q) = %q, %v; want %q", in, got, ok, want)
		}
	}
	for _, bad := range []string{"", "Unix\nx86_64", "Win32NT"} {
		if _, ok := parseWindowsArch(bad); ok {
			t.Errorf("parseWindowsArch(%q) accepted", bad)
		}
	}
	if s, ok := decodePS(encodePS("é $env:X 'q'")); !ok || s != "é $env:X 'q'" {
		t.Fatalf("encodePS round trip = %q %v", s, ok)
	}
	if !notRunning("  Running    : no\n") || notRunning("  Running    : yes (pid 4)\n") {
		t.Fatal("notRunning misparses syred status")
	}
	if !isWindowsUname("mingw64_nt-10.0-26100") || isWindowsUname("linux") {
		t.Fatal("isWindowsUname")
	}
}
