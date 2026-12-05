package setup

import (
	jsonv2 "encoding/json/v2"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/BryanSant/syre/internal/running"
	"github.com/BryanSant/syre/internal/worker"
)

// Setup reads the link state syred writes (worker.LinkStatus, marshalled the way the
// daemon does) from where the daemon keeps it.
func TestReadLinkReadsTheDaemonsLinkState(t *testing.T) {
	home := t.TempDir()
	s := &Setup{Layout: Layout{ConfigDir: home}}
	id := "01a24200-0000-7000-8000-000000000002"
	if got, want := s.linkPath(id), worker.LinkStatusPath(home, id); got != want {
		t.Fatalf("link path %s, the daemon's %s", got, want)
	}
	since := time.Now().Add(-time.Minute).Round(0)
	raw, err := jsonv2.Marshal(worker.LinkStatus{WorkerID: id, PID: 4242, State: worker.LinkConnected, Since: since, Transport: "local"})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(running.RunDir(home), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(running.RunDir(home), id+".link.json"), raw, 0o600); err != nil {
		t.Fatal(err)
	}
	l, ok := s.readLink(id)
	if !ok || l.PID != 4242 || l.State != "connected" || !l.Since.Equal(since) {
		t.Fatalf("read %+v %v from %s", l, ok, raw)
	}
	if _, ok := s.readLink(`..\x`); ok {
		t.Fatal("read a path outside the run directory")
	}
}
