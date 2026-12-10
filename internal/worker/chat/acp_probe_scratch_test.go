package chat

import (
	"context"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/BryanSant/syre/internal/executil"
	"github.com/BryanSant/syre/internal/scratch"
)

// A capability probe runs its agent in a directory of syred's own scratch directory (so a
// syred stopped mid-probe leaves nothing the next one does not remove), and before it
// removes that directory it kills and waits for the agent's whole process tree: a helper
// still writing there (or, on Windows, holding a file open) would otherwise keep it.
func TestACPProbeRemovesItsDirAfterTheAgentsTree(t *testing.T) {
	if _, err := scratch.Own(filepath.Join(t.TempDir(), "tmp", "m-test")); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = scratch.Release() })
	acct, _ := fakeAccount(t, fakeOpts{agent: "grok", fixture: "grok", scenario: "straggler"})
	record := filepath.Join(t.TempDir(), "straggler")
	acct.Env["FAKE_ACP_STRAGGLER"] = record
	eng, _ := NewACPEngine("grok")
	if got := eng.Probe(context.Background(), acct); !got.ChatSupported {
		t.Fatalf("probe = %+v", got)
	}
	b, err := os.ReadFile(record)
	if err != nil {
		t.Fatalf("the agent started no helper: %v", err)
	}
	pidLine, cwd, _ := strings.Cut(string(b), "\n")
	pid, _ := strconv.Atoi(pidLine)
	if executil.ProcessAlive(pid) {
		t.Errorf("the agent's helper %d still runs after the probe", pid)
	}
	if !strings.HasPrefix(cwd, scratch.Dir()+string(filepath.Separator)) {
		t.Errorf("the probe ran in %s, outside syred's scratch directory %s", cwd, scratch.Dir())
	}
	if _, err := os.Stat(cwd); !os.IsNotExist(err) {
		t.Errorf("the probe's directory %s survived it (%v)", cwd, err)
	}
}
