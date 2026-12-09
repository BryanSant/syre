package guest

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os/exec"
	"strings"
	"testing"

	"github.com/BryanSant/syre/internal/protocol"
)

type fakeDriver struct {
	kind       Kind
	goos       string
	goarch     string
	idOut      string
	systemdErr error
	installed  []byte
	commands   [][]string
}

func (f *fakeDriver) Kind() Kind                                      { return f.kind }
func (f *fakeDriver) Available(context.Context) bool                  { return true }
func (f *fakeDriver) List(context.Context) ([]DiscoveredGuest, error) { return nil, nil }
func (f *fakeDriver) ProbeArch(context.Context, string, string) (string, string, error) {
	return f.goos, f.goarch, nil
}
func (f *fakeDriver) InstallBinary(_ context.Context, _, _ string, bin io.Reader) (string, error) {
	b, err := io.ReadAll(bin)
	if err != nil {
		return "", err
	}
	f.installed = b
	return "/home/test/.local/bin/syred", nil
}
func (f *fakeDriver) RunCommand(_ context.Context, _, _ string, argv []string, _ []byte) (string, error) {
	f.commands = append(f.commands, append([]string{}, argv...))
	if len(argv) >= 2 && argv[1] == "id" {
		return f.idOut + "\n", nil
	}
	if len(argv) >= 2 && argv[1] == "install" && f.systemdErr != nil {
		return "", f.systemdErr
	}
	return "ok\n", nil
}
func (f *fakeDriver) AttachCmd(context.Context, Entry) (*exec.Cmd, error) {
	return nil, errors.New("not implemented")
}

func bootstrapFake(t *testing.T, dir string, drv *fakeDriver, sandbox, mock bool) BootstrapResult {
	t.Helper()
	res, err := Bootstrap(context.Background(), BootstrapOptions{
		Driver:     drv,
		Target:     "Ubuntu-24.04",
		Name:       "winbox-ubuntu",
		HostGroup:  "winbox",
		StateDir:   dir,
		Sandbox:    sandbox,
		EnableMock: mock,
		AcquireBinary: func(context.Context, string, string) (io.ReadCloser, error) {
			return io.NopCloser(bytes.NewReader([]byte("ELF-FAKE-SYRED"))), nil
		},
	})
	if err != nil {
		t.Fatalf("Bootstrap: %v", err)
	}
	return res
}

// A guest restarted after a hub restart runs with what it was bootstrapped with, not
// unsandboxed under the hub's hostname.
func TestStartGuestKeepsBootstrapSettings(t *testing.T) {
	for _, tc := range []struct {
		name       string
		systemdErr error
	}{
		{"systemd", nil},
		{"nohup", errors.New("Error: no systemd user instance is reachable (exit status 1).")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			drv := &fakeDriver{kind: KindWSL, goos: "linux", goarch: "amd64", idOut: "0195c8a2-0000-7000-8000-000000000042", systemdErr: tc.systemdErr}
			res := bootstrapFake(t, dir, drv, true, true)
			boot := append([][]string{}, drv.commands...)
			drv.commands = nil
			if err := startGuest(context.Background(), dir, res.Entry.WorkerID, func(Kind) Driver { return drv }); err != nil {
				t.Fatalf("startGuest: %v", err)
			}
			// The restart runs the same install (and, detached, writes the same config).
			if got, want := commandsFrom(drv.commands), commandsFrom(boot[len(boot)-len(drv.commands):]); got != want {
				t.Fatalf("restart ran\n%s\nwant (as at bootstrap)\n%s", got, want)
			}
			install := strings.Join(drv.commands[0], " ")
			for _, want := range []string{"--name winbox-ubuntu", "--host-group winbox", "--sandbox", "--enable-mock-driver"} {
				if !strings.Contains(install, want) {
					t.Fatalf("restart install %q lacks %q", install, want)
				}
			}
		})
	}
}

func commandsFrom(cmds [][]string) string {
	var b strings.Builder
	for _, c := range cmds {
		b.WriteString(strings.Join(c, " "))
		b.WriteByte('\n')
	}
	return b.String()
}

// Only install's own "no user manager" error falls back to a detached daemon; any other
// failure (one that merely mentions systemctl) is reported.
func TestBootstrapReportsOtherInstallFailures(t *testing.T) {
	drv := &fakeDriver{kind: KindWSL, goos: "linux", goarch: "amd64", idOut: "0195c8a2-0000-7000-8000-000000000042",
		systemdErr: errors.New("systemctl --user start syred.service: exit status 1")}
	_, err := Bootstrap(context.Background(), BootstrapOptions{
		Driver: drv, Target: "Ubuntu-24.04", Name: "n", StateDir: t.TempDir(),
		AcquireBinary: func(context.Context, string, string) (io.ReadCloser, error) {
			return io.NopCloser(bytes.NewReader(nil)), nil
		},
	})
	if err == nil || !strings.Contains(err.Error(), "start guest syred") {
		t.Fatalf("Bootstrap error = %v, want the install failure", err)
	}
	for _, c := range drv.commands {
		if c[0] == "sh" {
			t.Fatalf("fell back to a detached daemon: %v", c)
		}
	}
}

func TestBootstrapSystemdAndNohupFallback(t *testing.T) {
	for _, tc := range []struct {
		name        string
		systemdErr  error
		wantService string
	}{
		{"systemd", nil, "systemd"},
		{"nohup", errors.New("no systemd user instance is reachable"), "nohup"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			drv := &fakeDriver{
				kind:       KindWSL,
				goos:       "linux",
				goarch:     "amd64",
				idOut:      "0195c8a2-0000-7000-8000-000000000042",
				systemdErr: tc.systemdErr,
			}
			var stages []string
			res, err := Bootstrap(context.Background(), BootstrapOptions{
				Driver:    drv,
				Target:    "Ubuntu-24.04",
				Name:      "winbox-ubuntu",
				HostGroup: "winbox",
				StateDir:  dir,
				AcquireBinary: func(ctx context.Context, goos, goarch string) (io.ReadCloser, error) {
					if goos != "linux" || goarch != "amd64" {
						t.Fatalf("unexpected arch %s/%s", goos, goarch)
					}
					return io.NopCloser(bytes.NewReader([]byte("ELF-FAKE-SYRED"))), nil
				},
				OnStage: func(stage, _ string, status protocol.StageStatus, _ string) {
					stages = append(stages, stage+":"+string(status))
				},
			})
			if err != nil {
				t.Fatalf("Bootstrap: %v", err)
			}
			if res.ServiceMode != tc.wantService {
				t.Fatalf("ServiceMode = %q, want %q", res.ServiceMode, tc.wantService)
			}
			if res.Entry.WorkerID != "0195c8a2-0000-7000-8000-000000000042" {
				t.Fatalf("WorkerID = %q", res.Entry.WorkerID)
			}
			if string(drv.installed) != "ELF-FAKE-SYRED" {
				t.Fatalf("installed bytes = %q", string(drv.installed))
			}
			reg, err := LoadRegistry(dir)
			if err != nil {
				t.Fatalf("LoadRegistry: %v", err)
			}
			if _, ok := reg.Get(res.Entry.WorkerID); !ok {
				t.Fatalf("expected guest in guests.json")
			}
			if !strings.Contains(strings.Join(stages, ","), "ready:ok") {
				t.Fatalf("expected ready:ok stage, got %v", stages)
			}
		})
	}
}
