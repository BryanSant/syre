package worker

import (
	"os"
	"path/filepath"
	"testing"
)

func TestPeekWorkdirRootDoesNotCreateHomeSrc(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	got, err := resolveWorkdirRootOpts("", nil, true, false)
	if err != nil {
		t.Fatal(err)
	}
	if got != filepath.Join(home, "src") {
		t.Fatalf("got %q, want ~/src", got)
	}
	if _, err := os.Stat(got); err == nil {
		t.Fatal("reporting the workdir root created ~/src")
	}
	// First real use creates it.
	if _, err := resolveWorkdirRootAllowHome("", nil, true); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(home, "src")); err != nil {
		t.Fatalf("~/src not created on first use: %v", err)
	}
}

func TestPeekWorkdirRootAllowedRootNotCreated(t *testing.T) {
	root := filepath.Join(t.TempDir(), "work")
	got, err := peekWorkdirRoot("", []string{root})
	if err != nil || got != root {
		t.Fatalf("got %q, %v; want %q", got, err, root)
	}
	if _, err := os.Stat(root); err == nil {
		t.Fatal("peek created the allowed root")
	}
}
