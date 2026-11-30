package chat

import (
	"os"
	"path/filepath"
	"testing"
)

func TestPruneNewProbeDirs(t *testing.T) {
	home := t.TempDir()
	acct := Account{Env: map[string]string{"HOME": home}}
	mkdir := func(parts ...string) string {
		p := filepath.Join(append([]string{home}, parts...)...)
		if err := os.MkdirAll(p, 0o755); err != nil {
			t.Fatal(err)
		}
		return p
	}
	exists := func(p string) bool { _, err := os.Lstat(p); return err == nil }

	mkdir(".grok") // existed before the probe: stays even though empty
	prune := pruneNewProbeDirs(acct)
	// What a probe's CLIs create: empty folders, and one with a file in it.
	mkdir(".gemini", "antigravity-cli", "brain")
	mkdir(".cursor", "projects", "private-var-tmp-syre-acp-probe-cursor-1")
	mkdir(".config")
	gh := mkdir(".local", "state", "gh")
	copilot := mkdir(".copilot", "session-state")
	if err := os.WriteFile(filepath.Join(copilot, "keep.json"), []byte("{}"), 0o600); err != nil {
		t.Fatal(err)
	}
	prune()

	for _, p := range []string{".gemini", ".cursor", ".config", ".local"} {
		if exists(filepath.Join(home, p)) {
			t.Errorf("%s left behind", p)
		}
	}
	if exists(gh) {
		t.Error("state/gh left behind")
	}
	if !exists(filepath.Join(home, ".grok")) {
		t.Error("pre-existing folder removed")
	}
	if !exists(filepath.Join(copilot, "keep.json")) {
		t.Error("folder holding a file removed")
	}
}

func TestPruneNewProbeDirsKeepsExistingContents(t *testing.T) {
	home := t.TempDir()
	acct := Account{Env: map[string]string{"HOME": home}}
	cfg := filepath.Join(home, ".config")
	if err := os.MkdirAll(cfg, 0o755); err != nil {
		t.Fatal(err)
	}
	prune := pruneNewProbeDirs(acct)
	if err := os.MkdirAll(filepath.Join(cfg, "gh"), 0o755); err != nil {
		t.Fatal(err)
	}
	prune()
	if _, err := os.Stat(filepath.Join(cfg, "gh")); err != nil {
		t.Error("a folder inside a pre-existing ~/.config is not the probe's to remove")
	}
}

func TestRemoveProbeDirsCursorAndGrok(t *testing.T) {
	home := t.TempDir()
	cwd := filepath.Join(t.TempDir(), acpProbePrefix+"x")
	if err := os.MkdirAll(cwd, 0o700); err != nil {
		t.Fatal(err)
	}
	acct := Account{Env: map[string]string{"HOME": home}}
	cp := cursorProbePaths(filepath.Join(home, ".cursor"), cwd)
	gp := grokProbePaths(filepath.Join(home, ".grok"), cwd)
	if len(cp) == 0 || len(gp) == 0 {
		t.Fatal("no probe paths for a probe cwd")
	}
	for _, p := range append(append([]string{}, cp...), gp...) {
		if err := os.MkdirAll(p, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	other := filepath.Join(home, ".cursor", "projects", "my-real-project")
	if err := os.MkdirAll(other, 0o700); err != nil {
		t.Fatal(err)
	}
	cursorAdapter.removeProbeDirs(acct, cwd)
	grokAdapter.removeProbeDirs(acct, cwd)
	for _, p := range append(append([]string{}, cp...), gp...) {
		if _, err := os.Stat(p); err == nil {
			t.Errorf("%s not removed", p)
		}
	}
	if _, err := os.Stat(other); err != nil {
		t.Error("a real project folder was removed")
	}
	// A non-probe cwd yields nothing to remove.
	if got := cursorProbePaths(filepath.Join(home, ".cursor"), "/Users/b/src/x"); len(got) != 0 {
		t.Errorf("non-probe cwd paths: %v", got)
	}
	// Windows paths with drive colons and backslashes become a single valid folder name.
	winCwd := `C:\Users\runner\AppData\Local\Temp\` + acpProbePrefix + "win"
	if got := cursorProjectDir(winCwd); got != "C-Users-runner-AppData-Local-Temp-"+acpProbePrefix+"win" {
		t.Errorf("cursorProjectDir(%q) = %q", winCwd, got)
	}
	if got := cursorProjectDir("/private/var/tmp/" + acpProbePrefix + "1"); got != "private-var-tmp-"+acpProbePrefix+"1" {
		t.Errorf("cursorProjectDir(unix) = %q", got)
	}
}
