package controller

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/BryanSant/syre/internal/config"
	"github.com/BryanSant/syre/internal/secrets"
	"github.com/BryanSant/syre/internal/store/sqlite/sqlitetest"
)

func secretTestServer(t *testing.T, dbPath string) (*Server, func()) {
	t.Helper()
	st, err := sqlitetest.Open(context.Background(), dbPath)
	if err != nil {
		t.Fatal(err)
	}
	cfg := config.DefaultControllerConfig()
	cfg.NoAuth = true
	cfg.DBPath = dbPath
	srv := mustNewServer(t, cfg, st, nil, "test")
	return srv, func() {
		srv.Close()
		_ = st.Close()
	}
}

func TestLLMAPIKeyEncryptedAtRest(t *testing.T) {
	t.Setenv(secrets.KeyEnv, "") // use the key file next to the database
	dbPath := filepath.Join(t.TempDir(), "syre.db")
	ctx := context.Background()

	srv, closeStore := secretTestServer(t, dbPath)
	key := "sk-ant-very-secret"
	if err := srv.applySettings(ctx, SettingsUpdate{LLMProvider: ptr("anthropic"), LLMAPIKey: &key}); err != nil {
		t.Fatal(err)
	}
	saved, _ := srv.store.GetAllSettings(ctx)
	if raw := saved["llm_api_key"]; !secrets.IsSealed(raw) || strings.Contains(raw, key) {
		t.Fatalf("API key stored in the clear: %q", raw)
	}
	keyFile := filepath.Join(filepath.Dir(dbPath), SecretKeyFileName)
	info, err := os.Stat(keyFile)
	if err != nil {
		t.Fatalf("secret key file not created next to the database: %v", err)
	}
	if runtime.GOOS != "windows" && info.Mode().Perm() != 0o600 {
		t.Fatalf("secret key file mode = %v", info.Mode().Perm())
	}
	closeStore()

	// A restarted controller decrypts the key with the same key file.
	srv2, closeStore2 := secretTestServer(t, dbPath)
	defer closeStore2()
	srv2.cfgMu.RLock()
	got := srv2.cfg.Orchestrator.APIKey
	srv2.cfgMu.RUnlock()
	if got != key {
		t.Fatalf("restarted controller API key = %q, want the saved key", got)
	}
}

func ptr(s string) *string { return &s }

// TestNewServerRefusesRelativeDBPath: the hub derives signals.db, its keys and saved
// sessions from the database's directory, so a relative path (which would put them in
// the working directory) is refused before anything is written.
func TestNewServerRefusesRelativeDBPath(t *testing.T) {
	// A fresh working directory: a signals.db left in the package directory by an older
	// build must not fail the test, nor this test's mistake land there.
	t.Chdir(t.TempDir())
	st, err := sqlitetest.Open(context.Background(), filepath.Join(t.TempDir(), "syre.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	cfg := config.DefaultControllerConfig()
	cfg.DBPath = "syre.db"
	srv, err := NewServer(cfg, st, nil, "test")
	if err == nil {
		srv.Close()
		t.Fatal("NewServer accepted a relative database path")
	}
	if !strings.Contains(err.Error(), "not absolute") {
		t.Fatalf("error %q does not say the path is not absolute", err)
	}
	if _, err := os.Stat("signals.db"); err == nil {
		t.Fatal("signals.db was created in the working directory")
	}
}

// TestNewServerRefusesUnloadableSecretKey: a configured key that cannot be loaded stops
// the hub instead of carrying on with a random in-memory key (AUTH-08).
func TestNewServerRefusesUnloadableSecretKey(t *testing.T) {
	t.Setenv(secrets.KeyEnv, "")
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "syre.db")
	st, err := sqlitetest.Open(context.Background(), dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	// A key file truncated by a crash or a bad restore.
	if err := os.WriteFile(filepath.Join(dir, SecretKeyFileName), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	cfg := config.DefaultControllerConfig()
	cfg.NoAuth = true
	cfg.DBPath = dbPath
	if srv, err := NewServer(cfg, st, nil, "test"); err == nil {
		srv.Close()
		t.Fatal("NewServer started with an empty secret key file")
	} else if !strings.Contains(err.Error(), "secret key") {
		t.Fatalf("error %q does not name the secret key", err)
	}
	t.Setenv(secrets.KeyEnv, "not base64!")
	if srv, err := NewServer(cfg, st, nil, "test"); err == nil {
		srv.Close()
		t.Fatal("NewServer started with an invalid SYRE_SECRET_KEY")
	}
}
