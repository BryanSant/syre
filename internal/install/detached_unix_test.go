//go:build !windows

package install

import (
	"context"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/BryanSant/syre/internal/running"
)

// StartDetached starts the daemon in its own session with its pid file, and a second
// start ends the first one and waits for it before starting the next.
func TestStartDetachedReplacesTheRunningOne(t *testing.T) {
	home := t.TempDir()
	exe := filepath.Join(home, "fake-syred")
	if err := os.WriteFile(exe, []byte("#!/bin/sh\nexec sleep 30\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	cfg := filepath.Join(home, NohupBase("box")+".toml")
	if err := os.WriteFile(cfg, []byte("name = \"box\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	in := &Installer{Env: Env{ConfigDir: home, LockDir: home}, Out: &syncBuffer{}}
	start := func() int {
		t.Helper()
		if err := in.StartDetached(context.Background(), exe, cfg); err != nil {
			t.Fatal(err)
		}
		raw, err := os.ReadFile(strings.TrimSuffix(cfg, ".toml") + ".pid")
		if err != nil {
			t.Fatal(err)
		}
		pid, err := strconv.Atoi(strings.TrimSpace(string(raw)))
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = terminate(pid) })
		// The real daemon records itself; the fake one is recorded here.
		var st string
		for deadline := time.Now().Add(5 * time.Second); st == "" && time.Now().Before(deadline); time.Sleep(10 * time.Millisecond) {
			st, _ = running.ProcessStart(pid)
		}
		if _, err := running.Write(running.Record{Kind: running.KindSyred, PID: pid, Start: st, Home: home, Args: []string{"run", "-c", cfg}}); err != nil {
			t.Fatal(err)
		}
		return pid
	}
	first := start()
	second := start()
	if first == second {
		t.Fatal("the second start did not start a new daemon")
	}
	if st, err := running.ProcessStart(first); err == nil && st != "" {
		t.Fatalf("the first daemon (pid %d) still runs", first)
	}
	if err := in.StartDetached(context.Background(), exe, filepath.Join(home, "syred.toml")); err == nil {
		t.Fatal("started a non-detached config")
	}
}
