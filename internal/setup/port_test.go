package setup

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// fakePorts says who holds each port; unlisted ports are free.
type fakePorts map[int]PortHolder

func (f fakePorts) Holder(_ context.Context, port int) PortHolder { return f[port] }

func readFile(t *testing.T, path string) string {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func listenAddrOf(t *testing.T, f *fixture) string {
	t.Helper()
	addr, ok := configListenAddr(f.s.Layout.HubConfigPath())
	if !ok {
		t.Fatalf("no listen_addr in hub.toml:\n%s", readFile(t, f.s.Layout.HubConfigPath()))
	}
	return addr
}

func TestHubPortDefaultWhenFree(t *testing.T) {
	f := newFixture(t, "linux")
	f.s.Ports = fakePorts{}
	out := f.run(t)
	contains(t, out, "use      hub       port     8420 (http://127.0.0.1:8420)")
	if got := listenAddrOf(t, f); got != "127.0.0.1:8420" {
		t.Fatalf("listen_addr %q", got)
	}
}

func TestHubPortTakenByAnotherUsersHub(t *testing.T) {
	for _, goos := range []string{"linux", "darwin", "windows"} {
		t.Run(goos, func(t *testing.T) {
			f := newFixture(t, goos)
			ports := fakePorts{8420: PortOtherHub, 8421: PortOther}
			f.s.Ports = ports

			f.s.Opts.DryRun = true
			out := f.run(t)
			contains(t, out,
				"use      hub       port     8422 (http://127.0.0.1:8422; 8420 is used by another Syre hub)",
				`listen_addr = "127.0.0.1:8422"`)
			if _, err := os.Stat(f.s.Layout.HubConfigPath()); err == nil {
				t.Fatal("dry run wrote hub.toml")
			}

			f.s.Opts.DryRun = false
			f.run(t)
			if got := listenAddrOf(t, f); got != "127.0.0.1:8422" {
				t.Fatalf("listen_addr %q", got)
			}
			// The logon service runs a plain serve, which reads the home's hub.toml.
			hub := f.s.HubService()
			if hub.Argv[1] != "serve" || strings.Contains(strings.Join(hub.Argv, " "), "--config") || hub.WorkDir != f.s.Layout.ConfigDir {
				t.Fatalf("hub service %q in %q, want a plain serve in the home", hub.Argv, hub.WorkDir)
			}

			// Re-run: our hub now holds 8422 and 8420 has come free; the port stays.
			ports[8422], ports[8420] = PortOwnHub, PortFree
			f.runner.calls = nil
			if goos == "windows" {
				lnk := filepath.Join(f.s.Layout.StartMenuDir, "Syre.lnk")
				_ = os.MkdirAll(f.s.Layout.StartMenuDir, 0o755)
				_ = os.WriteFile(lnk, []byte("lnk"), 0o644)
				f.runner.shortcuts = map[string]Shortcut{lnk: f.s.syreShortcut(lnk)}
			}
			out = f.run(t)
			contains(t, out, "Everything is already set up.", "use      hub       port     8422 (http://127.0.0.1:8422)")
			if got := listenAddrOf(t, f); got != "127.0.0.1:8422" {
				t.Fatalf("re-run moved the port to %q", got)
			}
		})
	}
}

// --lan opens the hub to the network; the default is this machine only.
func TestHubPortLAN(t *testing.T) {
	f := newFixture(t, "linux")
	f.s.Ports = fakePorts{8420: PortOther}
	f.s.Opts.LAN = true
	f.run(t)
	if got := listenAddrOf(t, f); got != ":8421" {
		t.Fatalf("listen_addr %q, want all interfaces", got)
	}
}

func TestHubPortTakenByAnotherProgram(t *testing.T) {
	f := newFixture(t, "darwin")
	f.s.Ports = fakePorts{8420: PortOther}
	out := f.run(t)
	contains(t, out, "8421 (http://127.0.0.1:8421; 8420 is used by another program)")
	if got := listenAddrOf(t, f); got != "127.0.0.1:8421" {
		t.Fatalf("listen_addr %q", got)
	}
}

func TestHubPortKeepsDefaultForOwnHub(t *testing.T) {
	f := newFixture(t, "linux")
	// A hub this user started earlier (`syre open`) holds 8420.
	f.s.Ports = fakePorts{8420: PortOwnHub}
	f.run(t)
	if got := listenAddrOf(t, f); got != "127.0.0.1:8420" {
		t.Fatalf("listen_addr %q", got)
	}
}

// oldHubConfig is what setup wrote before it pinned the port.
func oldHubConfig(t *testing.T, f *fixture) {
	t.Helper()
	l := f.s.Layout
	if err := os.MkdirAll(l.HubDir, 0o700); err != nil {
		t.Fatal(err)
	}
	old := "# Syre hub config written by `syre setup`; edit freely, setup keeps it.\ndb_path = \"" + filepath.Join(l.HubDir, "syre.db") + "\"\nmax_tokens_note = \"kept\""
	if err := os.WriteFile(l.HubConfigPath(), []byte(old), 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestHubPortPinnedInAnEarlierSetupsConfig(t *testing.T) {
	t.Run("own hub keeps 8420", func(t *testing.T) {
		f := newFixture(t, "linux")
		f.run(t) // an earlier setup: services installed
		oldHubConfig(t, f)
		f.s.Ports = fakePorts{8420: PortOwnHub}
		installs := f.svc.installs
		out := f.run(t)
		contains(t, out, "update   hub       file     "+f.s.Layout.HubConfigPath()+" (pin the hub's port: http://127.0.0.1:8420)")
		if got := listenAddrOf(t, f); got != "127.0.0.1:8420" {
			t.Fatalf("listen_addr %q", got)
		}
		if f.svc.installs != installs {
			t.Errorf("hub restarted although its port did not change:\n%s", out)
		}
		if cfg := readFile(t, f.s.Layout.HubConfigPath()); !strings.Contains(cfg, "max_tokens_note = \"kept\"") || !strings.Contains(cfg, "db_path =") {
			t.Errorf("user's config not kept:\n%s", cfg)
		}
	})
	t.Run("another user's hub moves it", func(t *testing.T) {
		f := newFixture(t, "darwin")
		f.run(t)
		oldHubConfig(t, f)
		f.s.Ports = fakePorts{8420: PortOtherHub}
		installs := f.svc.installs
		out := f.run(t)
		contains(t, out, "restart on the new port")
		if got := listenAddrOf(t, f); got != "127.0.0.1:8421" {
			t.Fatalf("listen_addr %q", got)
		}
		if f.svc.installs != installs+1 {
			t.Errorf("hub not restarted on its new port:\n%s", out)
		}
	})
}

func TestHubPortPinnedButTaken(t *testing.T) {
	f := newFixture(t, "linux")
	f.s.Ports = fakePorts{}
	f.run(t)
	// Our hub is stopped and someone else took its port: warn, don't move it.
	f.s.Ports = fakePorts{8420: PortOtherHub}
	out := f.run(t)
	contains(t, out, "warning  hub       port     8420", "port 8420 is held by another Syre hub: change listen_addr in hub.toml")
	if got := listenAddrOf(t, f); got != "127.0.0.1:8420" {
		t.Fatalf("listen_addr %q", got)
	}
	f.out.Reset()
	if err := f.s.Status(context.Background()); err != nil {
		t.Fatal(err)
	}
	contains(t, f.out.String(), "hub       warning  port     8420")
}

func TestHubPortStatusShowsChosenPort(t *testing.T) {
	f := newFixture(t, "windows")
	f.s.Ports = fakePorts{8420: PortOtherHub}
	f.out.Reset()
	if err := f.s.Status(context.Background()); err != nil {
		t.Fatal(err)
	}
	contains(t, f.out.String(), "hub       ok       port     8421 (http://127.0.0.1:8421; 8420 is used by another Syre hub)")
}

func TestHubPortNoneFree(t *testing.T) {
	f := newFixture(t, "linux")
	ports := fakePorts{}
	for p := DefaultHubPort; p < DefaultHubPort+hubPortTries; p++ {
		ports[p] = PortOther
	}
	f.s.Ports = ports
	f.s.Opts.NoOpen = true
	err := f.s.Run(context.Background())
	if err == nil || !strings.Contains(err.Error(), "no free port for the hub in 8420-8519") {
		t.Fatalf("err = %v", err)
	}
	if files := f.files(t); len(files) != 0 || f.svc.installs != 0 {
		t.Errorf("setup went ahead without a port: %v, %d services", files, f.svc.installs)
	}
	// --dry-run reports it instead.
	f.s.Opts.DryRun = true
	contains(t, f.run(t), "warning  hub       port     no free port")
}

func TestPinPortKeepsTheFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "hub.toml")
	const original = "db_path = \"x.db\"\n\n[orchestrator]\nprovider = \"openai\""
	if err := os.WriteFile(path, []byte(original), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := PinHubPort(path, path, ":8423"); err != nil {
		t.Fatal(err)
	}
	if got := readFile(t, path); !strings.HasSuffix(got, original) {
		t.Fatalf("got:\n%s", got)
	}
	if addr, ok := configListenAddr(path); !ok || addr != ":8423" {
		t.Fatalf("listen_addr %q %v", addr, ok)
	}
}

func TestSetHubListenAddr(t *testing.T) {
	path := filepath.Join(t.TempDir(), "hub.toml")

	// Creates new file when missing.
	if err := SetHubListenAddr(path, ":8420"); err != nil {
		t.Fatal(err)
	}
	if addr, ok := configListenAddr(path); !ok || addr != ":8420" {
		t.Fatalf("after create: %q %v", addr, ok)
	}

	// Replaces existing listen_addr in place without duplicating key.
	if err := SetHubListenAddr(path, "127.0.0.1:8420"); err != nil {
		t.Fatal(err)
	}
	if addr, ok := configListenAddr(path); !ok || addr != "127.0.0.1:8420" {
		t.Fatalf("after replace: %q %v", addr, ok)
	}

	// Preserves sections and prepends when key absent.
	path2 := filepath.Join(t.TempDir(), "hub2.toml")
	if err := os.WriteFile(path2, []byte("[orchestrator]\nprovider = \"openai\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := SetHubListenAddr(path2, ":8420"); err != nil {
		t.Fatal(err)
	}
	if addr, ok := configListenAddr(path2); !ok || addr != ":8420" {
		t.Fatalf("after prepend: %q %v", addr, ok)
	}
}

// Setup run with a non-default home installs syred in that home too, and records it in
// hub.toml (syred_home), since the hub never passes its own home to the syred it manages
// (SYR-9CXHJ).
func TestSetupRecordsSyredHome(t *testing.T) {
	t.Run("new config", func(t *testing.T) {
		f := newFixture(t, "linux")
		dev := filepath.Join(t.TempDir(), "syre-dev")
		f.s.Layout.SyredHome = dev
		f.run(t)
		if got := configSyredHome(f.s.Layout.HubConfigPath()); got != dev {
			t.Fatalf("syred_home %q, want %q:\n%s", got, dev, readFile(t, f.s.Layout.HubConfigPath()))
		}
		// A second run is a no-op.
		installs := f.svc.installs
		f.run(t)
		if f.svc.installs != installs {
			t.Errorf("hub restarted although nothing changed")
		}
	})
	t.Run("default home writes none", func(t *testing.T) {
		f := newFixture(t, "linux")
		f.run(t)
		if cfg := readFile(t, f.s.Layout.HubConfigPath()); strings.Contains(cfg, "syred_home") {
			t.Fatalf("syred_home written for the default home:\n%s", cfg)
		}
	})
	t.Run("existing config gets it and the hub restarts", func(t *testing.T) {
		f := newFixture(t, "darwin")
		f.run(t) // an earlier setup with the default home: listen_addr pinned
		dev := filepath.Join(t.TempDir(), "syre-dev")
		f.s.Layout.SyredHome = dev
		installs := f.svc.installs
		out := f.run(t)
		contains(t, out, "record this machine's syred home: "+dev, "restart to manage the syred in "+dev)
		if got := configSyredHome(f.s.Layout.HubConfigPath()); got != dev {
			t.Fatalf("syred_home %q", got)
		}
		if cfg := readFile(t, f.s.Layout.HubConfigPath()); strings.Count(cfg, "listen_addr =") != 1 {
			t.Fatalf("listen_addr duplicated:\n%s", cfg)
		}
		if f.svc.installs != installs+1 {
			t.Errorf("hub not restarted:\n%s", out)
		}
	})
	t.Run("one the user set is kept", func(t *testing.T) {
		f := newFixture(t, "linux")
		f.run(t)
		if err := updateHubConfig(f.s.Layout.HubConfigPath(), f.s.Layout.HubConfigPath(), "syred_home = \"/elsewhere\"\n"); err != nil {
			t.Fatal(err)
		}
		f.s.Layout.SyredHome = filepath.Join(t.TempDir(), "syre-dev")
		f.run(t)
		if got := configSyredHome(f.s.Layout.HubConfigPath()); got != "/elsewhere" {
			t.Fatalf("syred_home %q", got)
		}
	})
}

func TestSetupMigratesLegacyHubConfig(t *testing.T) {
	f := newFixture(t, "linux")
	l := f.s.Layout
	if err := os.MkdirAll(l.HubDir, 0o700); err != nil {
		t.Fatal(err)
	}
	legacy := filepath.Join(l.HubDir, "hub.yaml")
	const original = "listen_addr: '127.0.0.1:8423'\ndb_path: custom.db\norchestrator:\n  provider: anthropic\n"
	if err := os.WriteFile(legacy, []byte(original), 0o600); err != nil {
		t.Fatal(err)
	}
	f.run(t)
	if got := listenAddrOf(t, f); got != "127.0.0.1:8423" {
		t.Fatalf("listen_addr = %q", got)
	}
	got := readFile(t, l.HubConfigPath())
	contains(t, got, "db_path = ", "custom.db", "[orchestrator]", "anthropic")
	if got := readFile(t, legacy); got != original {
		t.Fatalf("legacy config changed: %q", got)
	}
}
