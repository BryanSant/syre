package executil

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

// The test binary doubles as the probed tool: SYRE_PROBE_HELPER selects a behaviour.
const probeHelperEnv = "SYRE_PROBE_HELPER"

func TestMain(m *testing.M) {
	if mode := os.Getenv(probeHelperEnv); mode != "" {
		os.Exit(runProbeHelper(mode))
	}
	os.Exit(m.Run())
}

// runProbeHelper is the helper tool's body:
//
//	version: prints a version and exits
//	hang:    ignores termination, starts a grandchild holding stdout/stderr, never exits
//	orphan:  starts that grandchild and exits at once (the grandchild keeps the pipes)
//	hold:    the grandchild: ignores termination and sleeps
//
// hang and orphan write "<pid> <grandchild pid>" to $SYRE_PROBE_PIDFILE.
func runProbeHelper(mode string) int {
	switch mode {
	case "version":
		fmt.Println("fake-tool version 1.2.3")
		return 0
	case "hold":
		signal.Ignore(syscall.SIGTERM, syscall.SIGINT)
		time.Sleep(time.Hour)
		return 0
	case "hang", "orphan":
		signal.Ignore(syscall.SIGTERM, syscall.SIGINT)
		gc := Command(os.Args[0])
		gc.Env = append(os.Environ(), probeHelperEnv+"=hold")
		gc.Stdout, gc.Stderr = os.Stdout, os.Stderr
		if err := gc.Start(); err != nil {
			fmt.Fprintln(os.Stderr, err)
			return 2
		}
		pids := fmt.Sprintf("%d %d", os.Getpid(), gc.Process.Pid)
		if err := os.WriteFile(os.Getenv("SYRE_PROBE_PIDFILE"), []byte(pids), 0o644); err != nil {
			return 2
		}
		fmt.Println("started")
		if mode == "orphan" {
			return 0
		}
		time.Sleep(time.Hour)
		return 0
	}
	return 3
}

func helperEnv(mode, pidfile string) []string {
	return append(os.Environ(), probeHelperEnv+"="+mode, "SYRE_PROBE_PIDFILE="+pidfile)
}

func readPids(t *testing.T, path string) []int {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("helper wrote no pids: %v", err)
	}
	var pids []int
	for _, f := range strings.Fields(string(raw)) {
		n, err := strconv.Atoi(f)
		if err != nil {
			t.Fatalf("pidfile %q", raw)
		}
		pids = append(pids, n)
	}
	if len(pids) != 2 {
		t.Fatalf("pidfile %q", raw)
	}
	return pids
}

// waitGone fails unless every pid is gone shortly after the probe returned.
func waitGone(t *testing.T, pids []int) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for {
		var alive []int
		for _, p := range pids {
			if processAlive(p) {
				alive = append(alive, p)
			}
		}
		if len(alive) == 0 {
			return
		}
		if time.Now().After(deadline) {
			for _, p := range alive {
				if pr, err := os.FindProcess(p); err == nil {
					_ = pr.Kill()
				}
			}
			t.Fatalf("processes %v outlived the probe", alive)
		}
		time.Sleep(25 * time.Millisecond)
	}
}

func TestProbeReturnsOutput(t *testing.T) {
	out, err := ProbeWith(context.Background(), 10*time.Second,
		ProbeOptions{Env: helperEnv("version", "")}, os.Args[0])
	if err != nil || !strings.Contains(string(out), "1.2.3") {
		t.Fatalf("out=%q err=%v", out, err)
	}
}

// TestProbeKillsHangingTree: a child that ignores termination and a grandchild holding
// the pipes cannot keep a probe past its deadline, and neither survives it.
func TestProbeKillsHangingTree(t *testing.T) {
	pidfile := filepath.Join(t.TempDir(), "pids")
	const timeout = 1500 * time.Millisecond
	start := time.Now()
	out, err := ProbeWith(context.Background(), timeout,
		ProbeOptions{Combined: true, Env: helperEnv("hang", pidfile)}, os.Args[0])
	elapsed := time.Since(start)
	var terr *ProbeTimeoutError
	if !errors.As(err, &terr) || !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("err = %v (out %q), want a ProbeTimeoutError", err, out)
	}
	if limit := timeout + ProbeWaitDelay + probeGrace + 250*time.Millisecond; elapsed > limit {
		t.Fatalf("probe returned after %s, limit %s", elapsed, limit)
	}
	if !strings.Contains(string(out), "started") {
		t.Fatalf("partial output lost: %q", out)
	}
	waitGone(t, readPids(t, pidfile))
}

// TestProbeKillsPipeHolderAfterExit: the child exits but a grandchild keeps the pipes;
// the probe returns after WaitDelay and the grandchild is killed.
func TestProbeKillsPipeHolderAfterExit(t *testing.T) {
	pidfile := filepath.Join(t.TempDir(), "pids")
	start := time.Now()
	out, _ := ProbeWith(context.Background(), 10*time.Second,
		ProbeOptions{Env: helperEnv("orphan", pidfile)}, os.Args[0])
	if elapsed := time.Since(start); elapsed > 5*time.Second {
		t.Fatalf("probe waited %s on a grandchild's pipes", elapsed)
	}
	if !strings.Contains(string(out), "started") {
		t.Fatalf("out = %q", out)
	}
	waitGone(t, readPids(t, pidfile))
}

func TestProbeHonoursCancel(t *testing.T) {
	pidfile := filepath.Join(t.TempDir(), "pids")
	ctx, cancel := context.WithCancel(context.Background())
	time.AfterFunc(700*time.Millisecond, cancel)
	start := time.Now()
	_, err := ProbeWith(ctx, time.Minute, ProbeOptions{Env: helperEnv("hang", pidfile)}, os.Args[0])
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v, want context.Canceled", err)
	}
	if elapsed := time.Since(start); elapsed > 3*time.Second {
		t.Fatalf("cancelled probe returned after %s", elapsed)
	}
	waitGone(t, readPids(t, pidfile))
}
