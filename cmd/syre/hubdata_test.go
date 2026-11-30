package main

import (
	"bytes"
	"context"
	"log/slog"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/BryanSant/syre/internal/controller"
	"github.com/BryanSant/syre/internal/secrets"
)

// emptyDir fails when dir holds anything.
func emptyDir(t *testing.T, dir string) {
	t.Helper()
	ents, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(ents) != 0 {
		var names []string
		for _, e := range ents {
			names = append(names, e.Name())
		}
		t.Fatalf("%s should stay empty, has %v", dir, names)
	}
}

// A bare `syre serve` keeps its database, tokens file and secret key in the Syre home,
// whatever its cwd (SYR-M11SV, SYR-EBTWV).
func TestServeDefaultsToDataDirNotCwd(t *testing.T) {
	cfgDir := isolateConfig(t)
	t.Setenv("SYRE_DB_PATH", "")
	t.Setenv(secrets.KeyEnv, "")
	cwd := t.TempDir()
	t.Chdir(cwd)

	cfg, err := loadServeConfig("")
	if err != nil {
		t.Fatal(err)
	}
	data := cfgDir
	if want := filepath.Join(data, "syre.db"); cfg.DBPath != want {
		t.Fatalf("DBPath %q, want %q", cfg.DBPath, want)
	}
	cfg.ListenAddr = "127.0.0.1:0"
	if err := prepareServeConfig(&cfg, discardLogger()); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	up := make(chan struct{})
	done := make(chan error, 1)
	go func() { done <- runServe(ctx, cfg, discardLogger(), func(net.Addr) { close(up) }) }()
	select {
	case <-up:
	case err := <-done:
		cancel()
		t.Fatalf("runServe: %v", err)
	case <-time.After(10 * time.Second):
		cancel()
		t.Fatal("hub did not start")
	}
	cancel()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	for _, f := range []string{"syre.db", tokensFileName, controller.SecretKeyFileName} {
		if _, err := os.Stat(filepath.Join(data, f)); err != nil {
			t.Errorf("%s not in the data dir: %v", f, err)
		}
	}
	emptyDir(t, cwd)
}

// An explicit $SYRE_DB_PATH or db_path still wins, relative ones included: an explicit
// relative path is made absolute once at startup (and logged), one in hub.yaml is
// relative to hub.yaml.
func TestServeExplicitDBStillWins(t *testing.T) {
	cfgDir := isolateConfig(t)
	cwd := t.TempDir()
	t.Chdir(cwd)
	t.Setenv("SYRE_DB_PATH", "rel/env.db")
	cfg, err := loadServeConfig("")
	if err != nil {
		t.Fatal(err)
	}
	var notes []string
	absServePaths(&cfg, func(s string) { notes = append(notes, s) })
	if want := filepath.Join(cwd, "rel", "env.db"); cfg.DBPath != want || len(notes) != 1 || !strings.Contains(notes[0], want) {
		t.Fatalf("env: DBPath %q, notes %q, want %q", cfg.DBPath, notes, want)
	}
	t.Setenv("SYRE_DB_PATH", "")
	other := t.TempDir()
	yml := filepath.Join(other, "hub.yaml")
	if err := os.WriteFile(yml, []byte("db_path: other.db\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if cfg, err = loadServeConfig(yml); err != nil || cfg.DBPath != filepath.Join(other, "other.db") {
		t.Fatalf("config: DBPath %q, %v", cfg.DBPath, err)
	}
	// Without --config the home's hub.yaml is read.
	if err := os.WriteFile(filepath.Join(cfgDir, "hub.yaml"), []byte("db_path: mine.db\nlisten_addr: 127.0.0.1:9999\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if cfg, err = loadServeConfig(""); err != nil || cfg.DBPath != filepath.Join(cfgDir, "mine.db") || cfg.ListenAddr != "127.0.0.1:9999" {
		t.Fatalf("home hub.yaml: %q %q, %v", cfg.DBPath, cfg.ListenAddr, err)
	}
}

// An old cwd-relative syre.db is never adopted or moved, but the hub says where it is
// and where the new database goes.
func TestServeWarnsAboutOldRelativeDB(t *testing.T) {
	cfgDir := isolateConfig(t)
	t.Setenv("SYRE_DB_PATH", "")
	cwd := t.TempDir()
	t.Chdir(cwd)
	if err := os.WriteFile(filepath.Join(cwd, "syre.db"), []byte("old"), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := loadServeConfig("")
	if err != nil {
		t.Fatal(err)
	}
	var buf bytes.Buffer
	warnLegacyDB(cfg, slog.New(slog.NewTextHandler(&buf, nil)))
	oldAbs, _ := filepath.Abs("syre.db")
	newDB := filepath.Join(cfgDir, "syre.db")
	if !strings.Contains(buf.String(), "level=WARN") || !strings.Contains(buf.String(), oldAbs) || !strings.Contains(buf.String(), newDB) {
		t.Fatalf("warning should name %s and %s, got %q", oldAbs, newDB, buf.String())
	}
	if b, _ := os.ReadFile(filepath.Join(cwd, "syre.db")); string(b) != "old" {
		t.Fatal("the old database was touched")
	}

	// Once the data dir has a database, or with an explicit --db, nothing to say.
	if err := os.MkdirAll(filepath.Dir(newDB), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(newDB, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	buf.Reset()
	warnLegacyDB(cfg, slog.New(slog.NewTextHandler(&buf, nil)))
	cfg.DBPath = "syre.db"
	warnLegacyDB(cfg, slog.New(slog.NewTextHandler(&buf, nil)))
	if buf.Len() != 0 {
		t.Fatalf("unexpected warning: %q", buf.String())
	}
}

func TestServeSessionsDirDefaultAndEnv(t *testing.T) {
	cfgDir := isolateConfig(t)
	t.Setenv("SYRE_SESSIONS_DIR", "")
	cfg, err := loadServeConfig("")
	if err != nil {
		t.Fatal(err)
	}
	if want := filepath.Join(cfgDir, "sessions"); cfg.SessionsDir != want {
		t.Fatalf("default SessionsDir = %q, want %q", cfg.SessionsDir, want)
	}

	custom := filepath.Join(t.TempDir(), "custom-sessions")
	t.Setenv("SYRE_SESSIONS_DIR", custom)
	cfg2, err := loadServeConfig("")
	if err != nil {
		t.Fatal(err)
	}
	if cfg2.SessionsDir != custom {
		t.Fatalf("env SessionsDir = %q, want %q", cfg2.SessionsDir, custom)
	}
}
