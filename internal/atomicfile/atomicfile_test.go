package atomicfile

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

// TestWriteWaitsOutABriefHold: a reader holding the target open (on Windows, without
// delete sharing, which refuses the rename) only delays the write.
func TestWriteWaitsOutABriefHold(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state.json")
	if err := Write(path, []byte("old"), 0o600); err != nil {
		t.Fatal(err)
	}
	f, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	released := make(chan struct{})
	go func() {
		time.Sleep(200 * time.Millisecond)
		f.Close()
		close(released)
	}()
	if err := Write(path, []byte("new"), 0o600); err != nil {
		t.Fatalf("Write while held: %v", err)
	}
	<-released
	if got, _ := os.ReadFile(path); string(got) != "new" {
		t.Fatalf("content = %q, want new", got)
	}
	leftovers, _ := filepath.Glob(filepath.Join(filepath.Dir(path), ".*tmp-*"))
	if len(leftovers) != 0 {
		t.Fatalf("temporary files left behind: %v", leftovers)
	}
}
