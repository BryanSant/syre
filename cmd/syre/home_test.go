package main

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/BryanSant/syre/internal/config"
	"github.com/BryanSant/syre/internal/controller"
	"github.com/BryanSant/syre/internal/secrets"
	"github.com/BryanSant/syre/internal/syrehome"
)

// useHome points the Syre home at a temp dir through $SYRE_HOME alone (TestMain's
// $SYRE_CONFIG_DIR would otherwise win).
func useHome(t *testing.T) string {
	t.Helper()
	isolateConfig(t)
	home := t.TempDir()
	t.Setenv(syrehome.ConfigDirEnv, "")
	t.Setenv(syrehome.Env, home)
	t.Setenv("SYRE_DB_PATH", "")
	t.Setenv(secrets.KeyEnv, "")
	return home
}

// `SYRE_HOME=<dir> syre serve` opens <dir>/syre.db, reads <dir>/hub.yaml, and leaves
// the working directory alone (SYR-EBTWV).
func TestServeUsesSyreHome(t *testing.T) {
	home := useHome(t)
	cwd := t.TempDir()
	t.Chdir(cwd)
	// The port comes from the home's hub.yaml (never 8420 in a test).
	if err := os.WriteFile(filepath.Join(home, "hub.yaml"), []byte("listen_addr: \"127.0.0.1:0\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	root := newRootCmd()
	root.SetArgs([]string{"serve"})
	var out bytes.Buffer
	root.SetOut(&out)
	root.SetErr(&out)
	done := make(chan error, 1)
	go func() { done <- root.ExecuteContext(ctx) }()

	var url string
	deadline := time.Now().Add(10 * time.Second)
	for url == "" {
		if h := loadLocalHub(); h.URL != "" {
			url = h.URL
			break
		}
		select {
		case err := <-done:
			t.Fatalf("serve exited: %v", err)
		default:
		}
		if time.Now().After(deadline) {
			t.Fatal("hub did not come up")
		}
		time.Sleep(50 * time.Millisecond)
	}
	if !strings.HasPrefix(url, "http://127.0.0.1:") {
		t.Fatalf("hub at %s, want loopback", url)
	}
	res, err := http.Get(url + "/api/health")
	if err != nil {
		t.Fatal(err)
	}
	res.Body.Close()
	cancel()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	for _, f := range []string{"syre.db", tokensFileName, controller.SecretKeyFileName, localHubFileName} {
		if _, err := os.Stat(filepath.Join(home, f)); err != nil {
			t.Errorf("%s not in the home: %v", f, err)
		}
	}
	emptyDir(t, cwd)
}

// With no flags and no hub.yaml, serve uses <home>/syre.db and listens on
// 127.0.0.1:8420 (checked without binding it).
func TestServeNoFlagsDefaults(t *testing.T) {
	home := useHome(t)
	cfg, err := loadServeConfig("")
	if err != nil {
		t.Fatal(err)
	}
	if cfg.DBPath != filepath.Join(home, "syre.db") {
		t.Fatalf("DBPath %q", cfg.DBPath)
	}
	if err := prepareServeConfig(&cfg, discardLogger()); err != nil {
		t.Fatal(err)
	}
	if cfg.ListenAddr != "127.0.0.1:8420" || config.DefaultListenAddr != "127.0.0.1:8420" {
		t.Fatalf("listen %q", cfg.ListenAddr)
	}
	if got := resolveTokensFile(cfg); got != filepath.Join(home, tokensFileName) {
		t.Fatalf("tokens file %q", got)
	}
}

// The hub's syred home comes only from hub.yaml's syred_home (relative to the file) or
// $SYRED_HOME, never from the hub's own home (SYR-9CXHJ).
func TestServeSyredHome(t *testing.T) {
	home := useHome(t)
	t.Setenv(syrehome.SyredHomeEnv, "")
	cfg, err := loadServeConfig("")
	if err != nil {
		t.Fatal(err)
	}
	if cfg.SyredHome != "" {
		t.Fatalf("SyredHome %q without syred_home: the hub's home must not be passed on", cfg.SyredHome)
	}
	if err := os.WriteFile(filepath.Join(home, "hub.yaml"), []byte("syred_home: syred\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if cfg, err = loadServeConfig(""); err != nil || cfg.SyredHome != filepath.Join(home, "syred") {
		t.Fatalf("SyredHome %q, %v; want it relative to hub.yaml", cfg.SyredHome, err)
	}
	other := t.TempDir()
	t.Setenv(syrehome.SyredHomeEnv, other)
	if cfg, err = loadServeConfig(""); err != nil || cfg.SyredHome != other {
		t.Fatalf("SyredHome %q, %v; want $%s", cfg.SyredHome, err, syrehome.SyredHomeEnv)
	}
}

// --home sets the home for the process (and its children), absolute.
func TestHomeFlag(t *testing.T) {
	useHome(t)
	t.Setenv(syrehome.Env, "")
	cwd := t.TempDir()
	t.Chdir(cwd)
	stubTerminal(t, false)
	root := newRootCmd()
	var out bytes.Buffer
	root.SetOut(&out)
	root.SetErr(&out)
	root.SetArgs([]string{"--home", "devhome"})
	if err := root.Execute(); err != nil {
		t.Fatal(err)
	}
	if got := os.Getenv(syrehome.Env); got != filepath.Join(cwd, "devhome") {
		t.Fatalf("$SYRE_HOME = %q", got)
	}
	if !strings.Contains(out.String(), "relative") {
		t.Fatalf("relative --home not logged:\n%s", out.String())
	}
	if d, _ := configDir(); d != filepath.Join(cwd, "devhome") {
		t.Fatalf("configDir %q", d)
	}
}

func stubTerminal(t *testing.T, tty bool) *int {
	t.Helper()
	oldTTY, oldOpen := stdinIsTerminal, bareOpen
	calls := 0
	stdinIsTerminal = func() bool { return tty }
	bareOpen = func(context.Context, io.Writer) error { calls++; return nil }
	t.Cleanup(func() { stdinIsTerminal, bareOpen = oldTTY, oldOpen })
	return &calls
}

// Bare `syre` in a terminal runs `syre open`; piped, or `syre help`, it shows help.
func TestBareSyreRunsOpen(t *testing.T) {
	useHome(t)
	run := func(args ...string) string {
		root := newRootCmd()
		var out bytes.Buffer
		root.SetOut(&out)
		root.SetErr(&out)
		root.SetArgs(args)
		if err := root.Execute(); err != nil {
			t.Fatalf("syre %v: %v", args, err)
		}
		return out.String()
	}
	calls := stubTerminal(t, true)
	run()
	if *calls != 1 {
		t.Fatalf("bare syre in a terminal: open ran %d times", *calls)
	}
	if out := run("help"); *calls != 1 || !strings.Contains(out, "Available Commands") {
		t.Fatalf("syre help ran open or showed no help:\n%s", out)
	}
	calls = stubTerminal(t, false)
	if out := run(); *calls != 0 || !strings.Contains(out, "Available Commands") {
		t.Fatalf("bare syre without a terminal should show help:\n%s", out)
	}
	root := newRootCmd()
	root.SetOut(io.Discard)
	root.SetErr(io.Discard)
	root.SetArgs([]string{"no-such-command"})
	if err := root.Execute(); err == nil {
		t.Fatal("unknown command accepted")
	}
}

// A hub service registered by an older syre (`serve --config <old>/hub/hub.yaml`) finds
// the config after it moved into the home.
func TestServeConfigPathMoved(t *testing.T) {
	useHome(t)
	user := t.TempDir()
	t.Setenv("HOME", user)
	t.Setenv("USERPROFILE", user)
	t.Setenv("XDG_CONFIG_HOME", "")
	t.Setenv("APPDATA", "")
	t.Setenv(syrehome.Env, "")
	// Where older versions kept it: os.UserConfigDir()/syre under the fake HOME.
	ucd, err := os.UserConfigDir()
	if err != nil {
		t.Fatal(err)
	}
	old := filepath.Join(ucd, "syre")
	home := filepath.Join(user, ".syre")
	if err := os.MkdirAll(filepath.Join(old, "hub"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(old, "hub", "hub.yaml"), []byte("listen_addr: \"127.0.0.1:9\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	syrehome.Migrate(home, []string{old}, nil)
	var notes []string
	got := absPath(filepath.Join(old, "hub", "hub.yaml"), "--config", func(s string) { notes = append(notes, s) })
	if got != filepath.Join(home, "hub.yaml") || len(notes) != 1 {
		t.Fatalf("--config resolved to %q (notes %q)", got, notes)
	}
}
