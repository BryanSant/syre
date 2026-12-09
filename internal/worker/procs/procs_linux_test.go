package procs

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestReadProcSkipsVanished(t *testing.T) {
	root := t.TempDir()
	write := func(rel, s string) {
		_ = os.MkdirAll(filepath.Dir(filepath.Join(root, rel)), 0o755)
		if err := os.WriteFile(filepath.Join(root, rel), []byte(s), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write("7/stat", "7 (a) S 1 7 7 0 -1 0 0 0 0 0 1 1 0 0 20 0 1 0 5 1 2 3")
	_ = os.MkdirAll(filepath.Join(root, "8"), 0o755) // exited: no stat
	write("self/stat", "not a pid dir")
	list, err := readProc(root, time.Unix(0, 0), 4096)
	if err != nil || len(list) != 1 || list[0].PID != 7 || list[0].RSS != 2*4096 {
		t.Fatalf("list = %+v, %v", list, err)
	}
}
