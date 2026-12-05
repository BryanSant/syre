package tray

import (
	"encoding/json"
	"os"
	"testing"

	"github.com/BryanSant/syre/internal/running"
)

// A running tray is found by the record it keeps in the home's lock; a lock with no
// usable record (an earlier build, or a pid that is another process now) still counts
// as a tray, of an unknown build; no lock holder is no tray.
func TestCurrentReadsTheTrayInTheLock(t *testing.T) {
	home := t.TempDir()
	if _, ok := Current(home); ok {
		t.Fatal("a tray without a lock holder")
	}
	l, err := lock(home)
	if err != nil {
		t.Fatal(err)
	}
	defer l.Release()
	if o, ok := Current(home); !ok || o.PID != 0 {
		t.Fatalf("a holder that records nothing: %+v %v", o, ok)
	}
	start, err := running.ProcessStart(os.Getpid())
	if err != nil {
		t.Fatal(err)
	}
	b, _ := json.Marshal(Owner{PID: os.Getpid(), Start: start, Version: "1.2.4"})
	if err := l.SetOwner(string(b)); err != nil {
		t.Fatal(err)
	}
	if o, ok := Current(home); !ok || o.PID != os.Getpid() || o.Version != "1.2.4" {
		t.Fatalf("recorded holder: %+v %v", o, ok)
	}
	b, _ = json.Marshal(Owner{PID: os.Getpid(), Start: "another process", Version: "1.2.4"})
	_ = l.SetOwner(string(b))
	if o, ok := Current(home); !ok || o.PID != 0 {
		t.Fatalf("a record of another process: %+v %v", o, ok)
	}
	if err := RequestStop(home); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(StopPath(home)); err != nil {
		t.Fatal(err)
	}
}
