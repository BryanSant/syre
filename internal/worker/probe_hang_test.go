package worker

import (
	"fmt"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/BryanSant/syre/internal/config"
	"github.com/BryanSant/syre/internal/executil"
	"github.com/BryanSant/syre/internal/protocol"
)

// The test binary doubles as a hanging host tool: TestMain hands control to
// runProbeHelper when probeHelperEnv is set.
const probeHelperEnv = "SYRE_TEST_PROBE_HELPER"

// runProbeHelper is the helper tool: "version" prints a version and exits; "hang"
// ignores termination, starts a grandchild ("hold") that inherits stdout/stderr and also
// ignores termination, writes both pids to $SYRE_TEST_PROBE_PIDFILE and never exits.
func runProbeHelper(mode string) int {
	if mode == "version" {
		fmt.Println("fake-tool version 1.2.3")
		return 0
	}
	signal.Ignore(syscall.SIGTERM, syscall.SIGINT)
	if mode == "hang" {
		gc := executil.Command(os.Args[0])
		gc.Env = append(os.Environ(), probeHelperEnv+"=hold")
		gc.Stdout, gc.Stderr = os.Stdout, os.Stderr
		if err := gc.Start(); err != nil {
			return 2
		}
		pids := fmt.Sprintf("%d %d", os.Getpid(), gc.Process.Pid)
		if err := os.WriteFile(os.Getenv("SYRE_TEST_PROBE_PIDFILE"), []byte(pids), 0o644); err != nil {
			return 2
		}
		fmt.Println("hanging 1.0.0")
	}
	time.Sleep(time.Hour)
	return 0
}

// TestHangingProbeDoesNotKeepMachineOffline runs the real probe runner (a declared
// probe) against a tool that hangs, ignores termination and has a grandchild holding
// its pipes. The daemon sends worker.hello at once, the probe gives up at its deadline,
// worker.facts follows without the tool, and no helper process survives.
func TestHangingProbeDoesNotKeepMachineOffline(t *testing.T) {
	pidfile := filepath.Join(t.TempDir(), "pids")
	t.Setenv(probeHelperEnv, "hang") // inherited by the probe's child only
	t.Setenv("SYRE_TEST_PROBE_PIDFILE", pidfile)
	// Long enough that a loaded machine still gets the hello out first: the point is that
	// the hello does not wait for the probe, not how fast the daemon starts.
	const deadline = 4 * time.Second
	old := declaredProbeTimeout
	declaredProbeTimeout = deadline
	t.Cleanup(func() { declaredProbeTimeout = old })

	hub := newFakeHub(t)
	start := time.Now()
	_, cancel := startTestDaemon(t, hub, func(c *config.WorkerConfig) {
		c.Probes = []config.ProbeConfig{{Name: "hangtool", Command: []string{os.Args[0]}}}
	})
	defer cancel()
	hc := hub.accept(t)
	hc.waitFor(t, 5*time.Second, "worker.hello", isType(protocol.MsgWorkerHello))
	if took := time.Since(start); took >= deadline {
		t.Fatalf("worker.hello took %s: it waited on the hanging probe", took)
	}

	env := hc.waitFor(t, 10*time.Second, "worker.facts", isType(protocol.MsgWorkerFacts))
	took := time.Since(start)
	if limit := deadline + executil.ProbeWaitDelay + 2*time.Second; took > limit {
		t.Fatalf("worker.facts took %s, limit %s", took, limit)
	}
	p, err := protocol.DecodePayload[protocol.WorkerFactsPayload](env)
	if err != nil {
		t.Fatal(err)
	}
	if v, ok := p.Facts.Tools["hangtool"]; ok {
		t.Fatalf("a timed-out probe reported hangtool=%q", v)
	}
	if p.Facts.CPUCores <= 0 {
		t.Fatalf("facts lost the base facts: %+v", p.Facts)
	}

	raw, err := os.ReadFile(pidfile)
	if err != nil {
		t.Fatalf("the helper never ran: %v", err)
	}
	var pids []int
	for _, f := range strings.Fields(string(raw)) {
		if n, err := strconv.Atoi(f); err == nil {
			pids = append(pids, n)
		}
	}
	if len(pids) != 2 {
		t.Fatalf("pidfile %q", raw)
	}
	gone := time.Now().Add(2 * time.Second)
	for _, pid := range pids {
		for processAlive(pid) {
			if time.Now().After(gone) {
				if pr, err := os.FindProcess(pid); err == nil {
					_ = pr.Kill()
				}
				t.Fatalf("helper process %d outlived the probe", pid)
			}
			time.Sleep(25 * time.Millisecond)
		}
	}
}
