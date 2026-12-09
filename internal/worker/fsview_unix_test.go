//go:build !windows

package worker

import (
	"path/filepath"
	"syscall"
	"testing"
	"time"

	"github.com/BryanSant/syre/internal/protocol"
)

// The viewer and chat thumbnails refuse a FIFO (opening one blocks until a writer comes),
// with or without allowed_roots.
func TestFSViewRefusesNonRegularFiles(t *testing.T) {
	root := t.TempDir()
	fifo := filepath.Join(root, "pipe.png")
	if err := syscall.Mkfifo(fifo, 0o600); err != nil {
		t.Skip("no FIFOs:", err)
	}
	for _, allowed := range [][]string{nil, {root}} {
		done := make(chan [2]string, 1)
		go func() {
			r := fsRead(protocol.FSReadRequest{Path: fifo}, allowed)
			i := fsImage(protocol.FSImageRequest{Path: fifo}, allowed)
			done <- [2]string{r.Code, i.Code}
		}()
		select {
		case got := <-done:
			if got[0] != protocol.FSReadInvalid || got[1] != protocol.FSReadInvalid {
				t.Fatalf("allowed %v: fsRead %q, fsImage %q, want both %q", allowed, got[0], got[1], protocol.FSReadInvalid)
			}
		case <-time.After(5 * time.Second):
			t.Fatalf("allowed %v: opening a FIFO blocked", allowed)
		}
	}
}
