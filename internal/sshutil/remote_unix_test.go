//go:build unix

package sshutil

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/BryanSant/syre/internal/executil"
)

// The hub-managed syred is found before an older one on PATH, so a bootstrap does not
// re-copy it every time and status and uninstall run the managed copy.
func TestPosixFindSyredPrefersManagedCopy(t *testing.T) {
	home := t.TempDir()
	onPath := t.TempDir()
	for _, p := range []string{filepath.Join(home, ".local", "bin", "syred"), filepath.Join(onPath, "syred")} {
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte("#!/bin/sh\n"), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	find := func() (string, bool) {
		cmd := executil.Command("/bin/sh", "-s")
		cmd.Stdin = strings.NewReader(posixShell{}.probe(probeSpec{}))
		cmd.Env = []string{"HOME=" + home, "PATH=" + onPath + ":/usr/bin:/bin"}
		out, err := cmd.Output()
		if err != nil {
			t.Fatal(err)
		}
		var r scriptRun
		r.parse(string(out))
		res, _ := r.step(stepFind)
		exe, found, _ := parseFind(res.out)
		return exe, found
	}
	managed := filepath.Join(home, ".local", "bin", "syred")
	if exe, found := find(); !found || exe != managed {
		t.Fatalf("found %q (%v), want the managed %q", exe, found, managed)
	}
	if err := os.Remove(managed); err != nil {
		t.Fatal(err)
	}
	if exe, found := find(); !found || exe != filepath.Join(onPath, "syred") {
		t.Fatalf("without a managed copy found %q (%v), want the one on PATH", exe, found)
	}
}
