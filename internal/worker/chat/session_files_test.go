package chat

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// A session file found under one config folder goes where the same agent looks for it
// under another: claude's project folder of the new working folder, codex's dated rollout
// folder, the mock's sessions folder. Paths that could leave the folder are refused.
func TestSessionFilesMove(t *testing.T) {
	write := func(p, body string) {
		t.Helper()
		if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	from, to := t.TempDir(), t.TempDir()
	cwd := t.TempDir()
	cases := []struct {
		agent, src, want string
	}{
		{"claude", filepath.Join(from, "projects", "-old-folder", "s-1.jsonl"), filepath.Join(to, "projects", claudeProjectDirName(cwd), "s-1.jsonl")},
		{"codex", filepath.Join(from, "sessions", "2026", "12", "06", "rollout-2026-12-06T10-00-00-s-1.jsonl"),
			filepath.Join(to, "sessions", "2026", "12", "06", "rollout-2026-12-06T10-00-00-s-1.jsonl")},
		{MockAgent, filepath.Join(from, "sessions", "s-1.jsonl"), filepath.Join(to, "sessions", "s-1.jsonl")},
	}
	for _, c := range cases {
		write(c.src, c.agent+" conversation\n")
		path, rel, err := FindSessionFile(c.agent, from, "s-1")
		if err != nil || path != c.src {
			t.Fatalf("%s: found %q (%q) %v", c.agent, path, rel, err)
		}
		dst, err := PlaceSessionFile(c.agent, to, cwd, "s-1", rel, strings.NewReader(c.agent+" conversation\n"))
		if err != nil || dst != c.want {
			t.Fatalf("%s: placed at %q, want %q: %v", c.agent, dst, c.want, err)
		}
		if b, _ := os.ReadFile(dst); string(b) != c.agent+" conversation\n" {
			t.Fatalf("%s: %q", c.agent, b)
		}
	}
	if _, _, err := FindSessionFile("claude", from, "nope"); !errors.Is(err, ErrNoSessionFile) {
		t.Fatalf("a missing session: %v", err)
	}
	if _, _, err := FindSessionFile("grok", from, "s-1"); !errors.Is(err, ErrSessionFileUnsupported) {
		t.Fatalf("grok: %v", err)
	}
	for _, bad := range []struct{ agent, id, rel string }{
		{"claude", "../x", ""}, {"codex", "s-1", "sessions/../../evil/x/rollout-a-s-1.jsonl"}, {"codex", "s-1", "sessions/2026/12/06/other.jsonl"},
	} {
		if _, err := PlaceSessionFile(bad.agent, to, cwd, bad.id, bad.rel, strings.NewReader("x")); err == nil {
			t.Fatalf("placed %+v", bad)
		}
	}
	if !MovesSessionFiles("claude") || MovesSessionFiles("grok") {
		t.Fatal("MovesSessionFiles")
	}
}
