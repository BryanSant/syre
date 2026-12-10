package controller

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"fmt"
	"log/slog"
	"os"
	"runtime"
	"testing"

	"github.com/BryanSant/syre/internal/config"
	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/secrets"
	"github.com/BryanSant/syre/internal/testenv"
	"github.com/BryanSant/syre/internal/worker"
	"github.com/BryanSant/syre/internal/worker/drivers"
)

// newTestDaemon constructs a worker.Daemon with its own per-test state directory so
// tests (and -count=N runs) never share a spool, scrollback or link status file.
func newTestDaemon(t *testing.T, cfg config.WorkerConfig, reg *drivers.Registry, logger *slog.Logger) *worker.Daemon {
	t.Helper()
	if cfg.StateDir == "" {
		cfg.StateDir = t.TempDir()
	}
	// Checkout discovery must not walk the developer's ~/src. When the test already
	// named allowed roots, scan those; otherwise scan a private empty directory.
	if len(cfg.CheckoutRoots) == 0 {
		if len(cfg.AllowedRoots) > 0 {
			cfg.CheckoutRoots = append([]string(nil), cfg.AllowedRoots...)
		} else {
			cfg.CheckoutRoots = []string{t.TempDir()}
		}
	}
	d := worker.NewDaemon(cfg, reg, logger)
	// Fixed facts: a test run never probes (or waits on) the host's tools.
	d.Prober = worker.StaticProber(protocol.MachineFacts{OSName: runtime.GOOS, CPUCores: testCPUCores, RAMTotalMB: 16384})
	d.Vitals = testVitals
	return d
}

// testCPUCores is every test daemon's core count, whatever the host has.
const testCPUCores = 8

// testVitals are the fixed vitals of every daemon the tests start: an idle 16 GiB
// machine with a mostly empty 512 GB disk, whatever the host is doing, so the hub's
// admission (RAM, load and disk hold bands) never depends on the machine running it.
func testVitals(m *protocol.WorkerMetrics) {
	m.CPUPercent, m.LoadAvg = 5, 0.1
	m.MemTotalMB, m.MemUsedMB, m.SwapTotalMB, m.SwapUsedMB = 16384, 2048, 0, 0
	m.DiskTotalGB, m.DiskFreeGB = 512, 400
}

// fakeSSHSocketEnv makes the test binary stand in for `ssh host syred attach`: on the
// real machine sshd runs the hub key's forced command, which bridges the session's
// stdin/stdout to syred's socket; here the test binary does the bridging itself.
const fakeSSHSocketEnv = "SYRE_TEST_FAKE_SSH_SOCKET"

// TestMain points syred state (worker ID, machine ID, status outbox) at a
// throwaway directory so tests never write into the developer's ~/.syre.
func TestMain(m *testing.M) {
	// The test binary also stands in for ssh+sshd and for `syred receive` (the
	// forced command of a peer line) in the transfer tests.
	if code, ok := transferTestMain(); ok {
		os.Exit(code)
	}
	if sock := os.Getenv(fakeSSHSocketEnv); sock != "" {
		if err := worker.Attach(context.Background(), sock, os.Stdin, os.Stdout); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		os.Exit(0)
	}
	dir, err := testenv.StateDir()
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	os.Setenv("SYRE_STATE_DIR", dir)
	// A hub these tests start never finds (and installs, restarting it) the developer's
	// real syred on PATH.
	os.Setenv("SYRE_SYRED_PATH", dir+"/no-syred")
	// The transfer grant key goes next to a test's hubKeyFile, never into the package
	// directory (the default database path is relative).
	transferKeyNeedsHubKeyFile = true
	os.Setenv("SYRE_ATTACHMENTS_DIR", dir+"/attachments")
	work := dir + "/work"
	if err := os.MkdirAll(work, 0o755); err != nil {
		fmt.Fprintln(os.Stderr, "create test work dir:", err)
		os.Exit(1)
	}
	// Backstop for a syred this process starts without config fields. newTestDaemon
	// still sets checkout roots explicitly. Allowed roots stay unset here: empty means
	// unrestricted, which task tests rely on, and resolveWorkdirRoot refuses ~/src.
	os.Setenv("SYRE_CHECKOUT_ROOTS", work)
	// Daemons started by integration tests must not run the host's real agent CLIs or
	// import its wrapper scripts (e.g. ~/.local/bin/claude2): only mock/configured accounts.
	os.Setenv("SYRE_DISABLE_AGENT_DISCOVERY", "1")
	// In-process daemons the tests remove uninstall themselves for real: give them a
	// throwaway home (config dir, LaunchAgents, authorized_keys, ~/.claude) so nothing
	// of the developer's is touched.
	home, err := testenv.FakeHome(dir)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	os.Setenv("HOME", home)
	os.Setenv("USERPROFILE", home)
	os.Unsetenv("XDG_CONFIG_HOME")
	// The throwaway home hides the developer's global git config; the machine's system
	// config goes too (Git for Windows ships core.autocrlf=true there), so the git the
	// hub and syreds run reads only what a test sets.
	os.Unsetenv("GIT_CONFIG_GLOBAL")
	os.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	// Servers built from the default config (relative "syre.db") would otherwise
	// create syre-secret.key in the package directory.
	key := make([]byte, 32)
	_, _ = rand.Read(key)
	os.Setenv(secrets.KeyEnv, base64.StdEncoding.EncodeToString(key))
	if runtime.GOOS != "windows" {
		if err := installFakeSSH(dir); err != nil {
			fmt.Fprintln(os.Stderr, "install fake ssh:", err)
			os.Exit(1)
		}
	}
	code := m.Run()
	code = reportLeaksAtExit(code)
	testenv.RemoveAll(dir)
	os.Exit(code)
}
