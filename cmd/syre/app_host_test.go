package main

import (
	"os"
	"path"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func TestInstallAppHost(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the host is a Linux binary")
	}
	dir := t.TempDir()
	want := filepath.Join(dir, "app", "syre-app")

	p, err := installAppHost(dir, []byte("v1"))
	if err != nil || p != want {
		t.Fatalf("install: %q %v", p, err)
	}
	if b, _ := os.ReadFile(p); string(b) != "v1" {
		t.Errorf("content %q", b)
	}
	st, _ := os.Stat(p)
	if st.Mode().Perm() != 0o755 {
		t.Errorf("mode %v", st.Mode())
	}

	// The same content is left alone (a running host's file is not rewritten).
	before, _ := os.Stat(p)
	if _, err := installAppHost(dir, []byte("v1")); err != nil {
		t.Fatal(err)
	}
	after, _ := os.Stat(p)
	if !os.SameFile(before, after) {
		t.Error("unchanged host was rewritten")
	}

	// New content replaces the file, by rename.
	if _, err := installAppHost(dir, []byte("v2")); err != nil {
		t.Fatal(err)
	}
	replaced, _ := os.Stat(p)
	if b, _ := os.ReadFile(p); string(b) != "v2" || os.SameFile(before, replaced) {
		t.Errorf("not replaced: %q", b)
	}

	// A wrong mode is fixed.
	_ = os.Chmod(p, 0o600)
	if _, err := installAppHost(dir, []byte("v2")); err != nil {
		t.Fatal(err)
	}
	if st, _ := os.Stat(p); st.Mode().Perm() != 0o755 {
		t.Errorf("mode not fixed: %v", st.Mode())
	}

	// No temp files are left behind.
	entries, _ := os.ReadDir(filepath.Join(dir, "app"))
	if len(entries) != 1 {
		t.Errorf("app dir: %v", entries)
	}
}

// The embed pattern of each architecture picks README.md and its own host only.
func TestLinuxAppEmbedPatterns(t *testing.T) {
	names := []string{"linuxapp/README.md", "linuxapp/syre-app-linux-amd64", "linuxapp/syre-app-linux-arm64"}
	for _, arch := range []string{"amd64", "arm64"} {
		src, err := os.ReadFile("app_linux_" + arch + ".go")
		if err != nil {
			t.Fatal(err)
		}
		var pattern string
		for line := range strings.SplitSeq(string(src), "\n") {
			if p, ok := strings.CutPrefix(line, "//go:embed "); ok {
				pattern = strings.TrimSpace(p)
			}
		}
		if pattern == "" || strings.Contains(pattern, " ") {
			t.Fatalf("%s: embed pattern %q", arch, pattern)
		}
		for _, name := range names {
			ok, err := path.Match(pattern, name)
			want := strings.HasSuffix(name, ".md") || strings.HasSuffix(name, arch)
			if err != nil || ok != want {
				t.Errorf("%s: %q matches %s = %v (%v), want %v", arch, pattern, name, ok, err, want)
			}
		}
	}
}
