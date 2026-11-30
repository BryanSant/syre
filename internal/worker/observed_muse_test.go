package worker

import (
	"os"
	"path/filepath"
	"testing"
)

// museHomes lists the folders holding muse sessions: syred's XDG_DATA_HOME, then
// ~/.local/share/muse, each only when it has a sessions folder.
func TestMuseHomes(t *testing.T) {
	home := t.TempDir()
	xdg := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Setenv("XDG_DATA_HOME", xdg)
	if got := museHomes(nil); len(got) != 0 {
		t.Fatalf("no sessions folders yet: %+v", got)
	}
	for _, d := range []string{filepath.Join(home, ".local", "share", "muse", "sessions"), filepath.Join(xdg, "muse", "sessions")} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	got := museHomes(nil)
	if len(got) != 2 || got[0].Dir != filepath.Join(xdg, "muse") || got[1].Dir != filepath.Join(home, ".local", "share", "muse") || got[0].Account != "" {
		t.Fatalf("muse homes: %+v", got)
	}
}
