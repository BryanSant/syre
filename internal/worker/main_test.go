package worker

import (
	"context"
	"fmt"
	"os"
	"runtime"
	"testing"
	"time"

	"github.com/BryanSant/syre/internal/hubkey"
	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/testenv"
	"github.com/BryanSant/syre/internal/worker/chat"
	"github.com/BryanSant/syre/internal/worker/observe"
)

// TestMain points syred state (worker ID, machine ID, outbound spool) at a
// throwaway directory so tests never write into the developer's ~/.syre, and
// stubs machine-fact probes.
func TestMain(m *testing.M) {
	if mode := os.Getenv(probeHelperEnv); mode != "" {
		os.Exit(runProbeHelper(mode))
	}
	if runDir := os.Getenv(execHostHelperEnv); runDir != "" {
		// This test binary stands in for `syred exec-host` (control_exec_test.go).
		if err := RunExecHost(runDir); err != nil {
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
	// Tests that fake HOME must not find the developer's XDG directories instead.
	for _, k := range []string{"XDG_CONFIG_HOME", "XDG_DATA_HOME", "XDG_STATE_HOME"} {
		os.Unsetenv(k)
	}
	os.Setenv("SYRE_STATE_DIR", dir)
	os.Setenv("SYRE_ATTACHMENTS_DIR", dir+"/attachments")
	// Checkout scans from a daemon with no config stay inside this directory.
	// Allowed roots stay unset: empty means unrestricted, and resolveWorkdirRoot
	// refuses the ~/src default while tests are running.
	work := dir + "/work"
	if err := os.MkdirAll(work, 0o755); err != nil {
		fmt.Fprintln(os.Stderr, "create test work dir:", err)
		os.Exit(1)
	}
	os.Setenv("SYRE_CHECKOUT_ROOTS", work)
	// Daemons under test never edit the developer's authorized_keys.
	installPeerLine = func(hubkey.PeerEntry) (string, bool, error) { return "", false, nil }
	syncPeerLines = func(string, string, string, string, map[string]string) (string, bool, error) { return "", false, nil }
	// Daemons under test report stub facts instead of probing the host.
	defaultProber = StaticProber(protocol.MachineFacts{OSName: runtime.GOOS, CPUCores: runtime.NumCPU(), RAMTotalMB: 16384})
	discoverCheckouts = func(context.Context, []string, int) []protocol.ReportedCheckout { return nil }
	probeWorkspaceRoots = func(context.Context, string, []string) []protocol.HomeFolder { return nil }
	// No ioreg / nvidia-smi / lsof / ss from daemons under test.
	readGPU = func(context.Context) *float64 { return nil }
	readUserIdle = func(context.Context) (time.Duration, protocol.IdleSource, bool) { return 0, "", false }
	collectPorts = func(context.Context) []protocol.ListeningPort {
		return []protocol.ListeningPort{{Port: 5173, Process: "vite"}}
	}
	// Agent accounts: never discover the developer's real CLIs, and never run their status
	// commands.
	newAccountRegistry = func(o chat.AccountOptions) *chat.AccountRegistry {
		o.LookPath = func(string) (string, bool) { return "", false }
		return chat.NewAccountRegistry(o)
	}
	chatStatusChecker = func(_ context.Context, a chat.Account) protocol.AgentAccount {
		return protocol.AgentAccount{ID: a.ID, Agent: a.Agent, Auth: protocol.AgentAuthStatus{State: protocol.AuthUnknown}}
	}
	// Observed sessions: never read the developer's claude transcripts.
	observedClaudeDirs = func() []observe.ClaudeDir { return nil }
	observedCodexDirs = func() []observe.CodexDir { return nil }
	observedGrokDirs = func() []observe.GrokDir { return nil }
	observedCopilotDirs = func() []observe.CopilotDir { return nil }
	observedAgyDirs = func() []observe.AgyDir { return nil }
	observedMuseDirs = func() []observe.MuseDir { return nil }
	observedPiDirs = func() []observe.PiDir { return nil }
	observedOpencodeDirs = func() []observe.OpencodeDir { return nil }
	observedKiroDirs = func() []observe.KiroDir { return nil }
	// A removed test daemon records the removal instead of uninstalling anything.
	defaultSelfRemove = func(*Daemon) func(context.Context, string) (bool, error) {
		return func(context.Context, string) (bool, error) { return false, nil }
	}
	code := m.Run()
	testenv.RemoveAll(dir)
	os.Exit(code)
}
