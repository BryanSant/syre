package chat

import (
	"os"
	"path/filepath"
	"testing"
)

// A grok 2.0 session's agent-host files go with it: its store, locks and transcript, and
// its sub-agents'; another session's stay.
func TestGrokRemoveHostSessionFiles(t *testing.T) {
	home := t.TempDir()
	host := filepath.Join(home, ".grok", "agent-host")
	const id, child, other = "11111111-1111-4111-8111-111111111111", "22222222-2222-4222-8222-222222222222", "33333333-3333-4333-8333-333333333333"
	mk := func(p string, dir bool) {
		t.Helper()
		if dir {
			if err := os.MkdirAll(p, 0o700); err != nil {
				t.Fatal(err)
			}
			return
		}
		if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	tr := filepath.Join(host, "projects", "private-var-tmp-x", "agent-transcripts", id)
	for _, i := range []string{id, child, other} {
		mk(filepath.Join(host, "sessions", i, "meta.json"), false)
		mk(filepath.Join(host, "session-leases", i+".lock"), false)
		mk(filepath.Join(host, "session-writers", i+".lock"), false)
	}
	mk(filepath.Join(tr, id+".jsonl"), false)
	mk(filepath.Join(tr, "subagents", child, child+".jsonl"), false)
	mk(filepath.Join(tr, "subagents", child+".jsonl"), false)

	removed := grokAdapter.removeSessionFiles(Account{ID: "grok", Agent: "grok", Env: map[string]string{"HOME": home}}, id, "/private/var/tmp/x")
	if len(removed) == 0 {
		t.Fatal("nothing removed")
	}
	for _, p := range []string{tr, filepath.Join(host, "sessions", id), filepath.Join(host, "sessions", child),
		filepath.Join(host, "session-leases", id+".lock"), filepath.Join(host, "session-writers", child+".lock")} {
		if _, err := os.Lstat(p); err == nil {
			t.Errorf("left behind: %s", p)
		}
	}
	for _, p := range []string{filepath.Join(host, "sessions", other), filepath.Join(host, "session-leases", other+".lock")} {
		if _, err := os.Lstat(p); err != nil {
			t.Errorf("removed another session's %s", p)
		}
	}
}

func TestGrokHostSlug(t *testing.T) {
	if got := grokHostSlug("/private/var/tmp/syre-acp-probe-grok-1"); got != "private-var-tmp-syre-acp-probe-grok-1" {
		t.Fatalf("slug = %q", got)
	}
}
