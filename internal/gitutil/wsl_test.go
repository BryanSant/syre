package gitutil

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
)

func TestIsWSLWindowsMount(t *testing.T) {
	cases := []struct {
		path string
		want bool
	}{
		{"/mnt/c", true},
		{"/mnt/c/", true},
		{"/mnt/c/Users/bryan/src/oss/syre", true},
		{"/mnt/D/work", true},
		{"/mnt/z/a/b", true},
		{"/mnt/wsl/docker-desktop", false},
		{"/mnt/data/repo", false},
		{"/mnt", false},
		{"/mnt/", false},
		{"/home/bsant/src/oss/syre", false},
		{"/home/bsant/src/.syre/checkouts/i1/syre", false},
		{"mnt/c/foo", false},
		{"", false},
	}
	for _, tc := range cases {
		if got := IsWSLWindowsMount(tc.path); got != tc.want {
			t.Errorf("IsWSLWindowsMount(%q) = %v, want %v", tc.path, got, tc.want)
		}
	}
}

func TestValidateWorkdirRejectsWSLWindowsMount(t *testing.T) {
	prev := isWSL
	prevCheck := isWSLWindowsMount
	t.Cleanup(func() {
		isWSL = prev
		isWSLWindowsMount = prevCheck
	})
	dir := t.TempDir()
	resolved, err := filepath.EvalSymlinks(dir)
	if err != nil {
		t.Fatal(err)
	}
	isWSL = func() bool { return true }
	isWSLWindowsMount = func(p string) bool { return p == resolved }

	_, err = ValidateWorkdir(dir, nil)
	if !errors.Is(err, ErrWSLWindowsMount) || !errors.Is(err, ErrWorkdirInvalid) {
		t.Fatalf("expected ErrWSLWindowsMount + ErrWorkdirInvalid, got %v", err)
	}

	// Non-WSL must allow the same directory.
	isWSL = func() bool { return false }
	got, err := ValidateWorkdir(dir, nil)
	if err != nil || got != resolved {
		t.Fatalf("non-WSL ValidateWorkdir = %q, %v", got, err)
	}
}

func TestDiscoverCheckoutsSkipsWSLWindowsMount(t *testing.T) {
	prev := isWSL
	prevCheck := isWSLWindowsMount
	t.Cleanup(func() {
		isWSL = prev
		isWSLWindowsMount = prevCheck
	})
	root := t.TempDir()
	repo := filepath.Join(root, "demo")
	if err := os.MkdirAll(filepath.Join(repo, ".git"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repo, ".git", "config"), []byte("[remote \"origin\"]\n\turl = https://github.com/example/demo.git\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repo, ".git", "HEAD"), []byte("ref: refs/heads/main\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	isWSL = func() bool { return true }
	isWSLWindowsMount = func(p string) bool { return p == root || p == repo }
	if got := DiscoverCheckouts(t.Context(), []string{root}, 3); len(got) != 0 {
		t.Fatalf("expected WSL /mnt checkouts to be skipped, got %+v", got)
	}

	isWSL = func() bool { return false }
	if got := DiscoverCheckouts(t.Context(), []string{root}, 3); len(got) != 1 {
		t.Fatalf("expected non-WSL checkout to be discovered, got %+v", got)
	}
}
