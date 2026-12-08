package worker

import (
	"os"
	"path/filepath"
	"testing"
)

// piHomes, opencodeHomes and kiroHomes list syred's own override first, then the
// default folder, each only once it holds sessions.
func TestPiOpencodeKiroHomes(t *testing.T) {
	home, agent, xdg, kiro := t.TempDir(), t.TempDir(), t.TempDir(), t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Setenv("PI_CODING_AGENT_SESSION_DIR", "")
	t.Setenv("PI_CODING_AGENT_DIR", agent)
	t.Setenv("XDG_DATA_HOME", xdg)
	t.Setenv("KIRO_HOME", kiro)
	if len(piHomes())+len(opencodeHomes())+len(kiroHomes()) != 0 {
		t.Fatalf("no sessions yet: %+v %+v %+v", piHomes(), opencodeHomes(), kiroHomes())
	}
	for _, d := range []string{
		filepath.Join(agent, "sessions"), filepath.Join(home, ".pi", "agent", "sessions"),
		filepath.Join(xdg, "opencode"), filepath.Join(home, ".local", "share", "opencode"),
		filepath.Join(kiro, "sessions", "cli"), filepath.Join(home, ".kiro", "sessions", "cli"),
	} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	for _, db := range []string{filepath.Join(xdg, "opencode", "opencode.db"), filepath.Join(home, ".local", "share", "opencode", "opencode.db")} {
		if err := os.WriteFile(db, nil, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if got := piHomes(); len(got) != 2 || got[0].Dir != filepath.Join(agent, "sessions") || got[1].Dir != filepath.Join(home, ".pi", "agent", "sessions") {
		t.Fatalf("pi homes: %+v", got)
	}
	if got := opencodeHomes(); len(got) != 2 || got[0].Dir != filepath.Join(xdg, "opencode") || got[1].Dir != filepath.Join(home, ".local", "share", "opencode") {
		t.Fatalf("opencode homes: %+v", got)
	}
	if got := kiroHomes(); len(got) != 2 || got[0].Dir != filepath.Join(kiro, "sessions", "cli") || got[1].Dir != filepath.Join(home, ".kiro", "sessions", "cli") {
		t.Fatalf("kiro homes: %+v", got)
	}
}
