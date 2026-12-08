package worker

import (
	"context"
	"encoding/json/v2"
	"errors"
	"path/filepath"
	"testing"

	"github.com/BryanSant/syre/internal/protocol"
)

// fakeAgentUpdate stubs every outside effect of runAgentUpdate (the binary lookup, the
// version probe, the process table and the upgrade command), so no test ever runs a
// real installer, and captures what the daemon sends.
type fakeAgentUpdate struct {
	t        *testing.T
	d        *Daemon
	procs    int
	versions []string // returned by successive version probes
	upgrades int
	upErr    error
}

func newFakeAgentUpdate(t *testing.T) *fakeAgentUpdate {
	t.Helper()
	f := &fakeAgentUpdate{t: t, d: &Daemon{logger: discardLogger()}}
	f.d.queues = newConnQueues()
	bin := filepath.Join(t.TempDir(), "bin", "claude")
	oldFind, oldProbe, oldProcs, oldRun := findAgentBinary, probeAgentVersion, agentProcessCount, runAgentUpgradeCmd
	t.Cleanup(func() {
		findAgentBinary, probeAgentVersion, agentProcessCount, runAgentUpgradeCmd = oldFind, oldProbe, oldProcs, oldRun
	})
	findAgentBinary = func(string) (string, bool) { return bin, true }
	probeAgentVersion = func(context.Context, string) string {
		if len(f.versions) == 0 {
			return ""
		}
		v := f.versions[0]
		f.versions = f.versions[1:]
		return v
	}
	agentProcessCount = func(string) int { return f.procs }
	runAgentUpgradeCmd = func(context.Context, string, ...string) ([]byte, error) {
		f.upgrades++
		return nil, f.upErr
	}
	return f
}

// statuses drains the agent update statuses the daemon sent.
func (f *fakeAgentUpdate) statuses() []protocol.WorkerAgentUpdateStatus {
	f.t.Helper()
	var out []protocol.WorkerAgentUpdateStatus
	for {
		msg, ok := f.d.queues.popControl()
		if !ok {
			return out
		}
		var env protocol.Envelope
		if err := json.Unmarshal(msg.data, &env); err != nil {
			f.t.Fatal(err)
		}
		if env.Type != protocol.MsgWorkerAgentUpdateStatus {
			continue
		}
		st, err := protocol.DecodePayload[protocol.WorkerAgentUpdateStatus](env)
		if err != nil {
			f.t.Fatal(err)
		}
		out = append(out, st)
	}
}

func lastState(sts []protocol.WorkerAgentUpdateStatus) protocol.AgentUpdateState {
	if len(sts) == 0 {
		return ""
	}
	return sts[len(sts)-1].State
}

// TestAgentUpdateWaitsWhileTheAgentRuns: with a process of the agent running (a user's
// terminal session or a Syre chat), the update changes nothing and reports busy.
func TestAgentUpdateWaitsWhileTheAgentRuns(t *testing.T) {
	f := newFakeAgentUpdate(t)
	f.procs = 1
	f.d.runAgentUpdate("claude")
	if f.upgrades != 0 {
		t.Fatalf("the upgrade ran %d time(s) while claude was running", f.upgrades)
	}
	if got := lastState(f.statuses()); got != protocol.AgentUpdateBusy {
		t.Fatalf("state = %q, want busy", got)
	}

	f.procs = 0
	f.versions = []string{"2.1.0", "2.2.0"}
	f.d.runAgentUpdate("claude")
	if f.upgrades != 1 {
		t.Fatalf("upgrades once idle = %d, want 1", f.upgrades)
	}
	if got := lastState(f.statuses()); got != protocol.AgentUpdateUpdated {
		t.Fatalf("state once idle = %q, want updated", got)
	}
}

// TestAgentUpdateRefusedWithoutAgentDiscovery: a daemon that runs none of the host's
// agent CLIs (tests, the e2e suite) answers unsupported and runs no installer.
func TestAgentUpdateRefusedWithoutAgentDiscovery(t *testing.T) {
	t.Setenv(DisableAgentDiscoveryEnv, "1")
	f := newFakeAgentUpdate(t)
	f.versions = []string{"2.1.0", "2.2.0"}
	f.d.runAgentUpdate(protocol.AgentCLIClaude)
	if f.upgrades != 0 {
		t.Fatalf("the upgrade ran %d time(s) with agent discovery disabled", f.upgrades)
	}
	if got := lastState(f.statuses()); got != protocol.AgentUpdateUnsupported {
		t.Fatalf("state = %q, want unsupported", got)
	}
}

// TestAgentUpdateAndLaunchExcludeEachOther: no launch of an agent starts while its CLI
// is being updated, and no update starts while a launch of it is starting.
func TestAgentUpdateAndLaunchExcludeEachOther(t *testing.T) {
	var u agentUpdater
	release, err := u.beginLaunch("claude")
	if err != nil {
		t.Fatal(err)
	}
	if u.beginUpdate("claude") {
		t.Fatal("an update began while a launch was starting")
	}
	if !u.beginUpdate("codex") {
		t.Fatal("a claude launch blocked a codex update")
	}
	release()
	release() // idempotent
	if !u.beginUpdate("claude") {
		t.Fatal("the update could not begin after the launch registered")
	}
	if _, err := u.beginLaunch("Claude"); !errors.Is(err, errAgentUpdating) {
		t.Fatalf("launch during the update = %v, want errAgentUpdating", err)
	}
	u.endUpdate("claude")
	if _, err := u.beginLaunch("claude"); err != nil {
		t.Fatalf("launch after the update = %v", err)
	}
}
