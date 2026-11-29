//go:build darwin

package install

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

// TestLaunchdReplaceRunningAgentLive replaces a running LaunchAgent ten times in a row
// against the real launchd, as `syre setup` does after a rebuild: bootout, write the new
// plist, bootstrap. Before SYR-APH9M this failed now and then with "Bootstrap failed: 5".
// It loads a throwaway agent (a sleep) into the user's gui domain, so it only runs when
// SYRE_TEST_LAUNCHD=1.
func TestLaunchdReplaceRunningAgentLive(t *testing.T) {
	if os.Getenv("SYRE_TEST_LAUNCHD") != "1" {
		t.Skip("set SYRE_TEST_LAUNCHD=1 to load a throwaway LaunchAgent")
	}
	dir := t.TempDir()
	var out bytes.Buffer
	in := &Installer{Runner: ExecRunner{}, Out: &out, GOOS: "darwin", Env: Env{
		Home: dir, ConfigDir: dir, UnitDir: filepath.Join(dir, "LaunchAgents"), UID: os.Getuid(),
	}}
	if err := os.MkdirAll(in.Env.UnitDir, 0o755); err != nil {
		t.Fatal(err)
	}
	def := LogonService{Name: "syre-race-test", Label: "dev.syre.race-test." + strconv.Itoa(os.Getpid()),
		Description: "syre launchd race test", WorkDir: dir, LogPath: filepath.Join(dir, "race.log")}
	ctx := context.Background()
	t.Cleanup(func() { _ = in.RemoveLogonService(ctx, def) })
	for i := 0; i < 10; i++ {
		// A different plist each time, like a new binary path or flag. Like the hub, the
		// job takes a moment to exit on SIGTERM.
		def.Argv = []string{"/bin/sh", "-c", "trap 'sleep 1; exit 0' TERM; while :; do sleep 0.2; done # " + strconv.Itoa(i)}
		if err := in.InstallLogonService(ctx, def); err != nil {
			t.Fatalf("replace %d: %v\n%s", i, err, out.String())
		}
		// Let the job get running (past xpcproxy, its TERM trap set) so the next replace
		// has a running job to take down, as with the hub.
		deadline := time.Now().Add(5 * time.Second)
		for {
			pr, err := in.Runner.Run(ctx, "", "launchctl", "print", in.domain()+"/"+def.Label)
			if err != nil {
				t.Fatalf("replace %d: not loaded: %v", i, err)
			}
			if strings.Contains(pr, "\tstate = running") {
				break
			}
			if time.Now().After(deadline) {
				t.Fatalf("replace %d: not running:\n%s", i, pr)
			}
			time.Sleep(50 * time.Millisecond)
		}
		time.Sleep(300 * time.Millisecond)
	}
	t.Logf("%s", out.String())
}
