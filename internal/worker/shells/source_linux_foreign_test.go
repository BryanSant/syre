//go:build linux

package shells

import (
	"os"
	"path/filepath"
	"strconv"
	"testing"
)

// A process in another network namespace is another machine's (a container's host, a
// host's container) and is left out of the table.
func TestForeignProcessesAreLeftOut(t *testing.T) {
	root := t.TempDir()
	proc := func(name, ns string) {
		t.Helper()
		dir := filepath.Join(root, name, "ns")
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		if ns != "" {
			if err := os.Symlink(ns, filepath.Join(dir, "net")); err != nil {
				t.Fatal(err)
			}
		}
	}
	proc("self", "net:[1]")
	proc("100", "net:[1]")
	proc("200", "net:[2]")
	proc("300", "") // exited meanwhile: nothing to read
	s := &procSource{root: root}
	for pid, want := range map[int]bool{100: false, 200: true, 300: false} {
		if got := s.foreign(pid); got != want {
			t.Errorf("foreign(%d) = %v, want %v", pid, got, want)
		}
	}
	// With no namespace of its own to compare (a /proc that does not say), every process is this machine's.
	bare := t.TempDir()
	if err := os.MkdirAll(filepath.Join(bare, strconv.Itoa(200), "ns"), 0o755); err != nil {
		t.Fatal(err)
	}
	if (&procSource{root: bare}).foreign(200) {
		t.Error("foreign without a namespace of our own")
	}
	if MachineNS() == "" {
		t.Error("MachineNS is empty on Linux")
	}
}
