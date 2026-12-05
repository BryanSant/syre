package running

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// A syred that ended with an error says why, with the end of its log; one that is
// running (or starting again) has no failure.
func TestLastFailureReadsTheErrorExit(t *testing.T) {
	home := t.TempDir()
	procs := newFakeProcs()
	log := filepath.Join(home, "logs", "syred-box.log")
	if err := os.MkdirAll(filepath.Dir(log), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(log, []byte("starting\n\nsyred exits: socket path too long\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	before := time.Now().Add(-time.Second)
	if _, ok := LastFailure(procs, home, KindSyred, "box", time.Time{}); ok {
		t.Fatal("nothing recorded: no failure")
	}
	if err := MarkExited(home, KindSyred, "box", Exited{PID: 41, Code: 1, Reason: "socket path too long", Log: log}); err != nil {
		t.Fatal(err)
	}
	f, ok := LastFailure(procs, home, KindSyred, "box", before)
	if !ok || f.Code != 1 || f.Reason != "socket path too long" || f.Refused {
		t.Fatalf("failure %+v %v", f, ok)
	}
	if len(f.LogTail) != 2 || f.LogTail[1] != "syred exits: socket path too long" {
		t.Fatalf("log tail %q", f.LogTail)
	}
	if msg := f.Message("syred"); !strings.Contains(msg, "exited with status 1: socket path too long") || !strings.Contains(msg, log) {
		t.Fatalf("message %q", msg)
	}
	if _, ok := LastFailure(procs, home, KindSyred, "", before); ok {
		t.Fatal("another instance's exit is not this one's")
	}
	if _, ok := LastFailure(procs, home, KindSyred, "box", time.Now().Add(time.Hour)); ok {
		t.Fatal("an exit before the start being waited for does not count")
	}
	// A process of the instance runs again: it is starting, not failed.
	procs.procs[42] = "s42"
	if _, err := Write(Record{Kind: KindSyred, PID: 42, Start: "s42", Home: home, Instance: "box", StartedAt: time.Now()}); err != nil {
		t.Fatal(err)
	}
	if _, ok := LastFailure(procs, home, KindSyred, "box", before); ok {
		t.Fatal("a running instance has no failure")
	}
	ClearExited(home, KindSyred, "box")
	if _, ok := ReadExited(home, KindSyred, "box"); ok {
		t.Fatal("cleared")
	}
}

// A refusal is the failure, with its remedy, when it is the latest record.
func TestLastFailureReadsTheRefusal(t *testing.T) {
	home := t.TempDir()
	if err := MarkExited(home, KindSyred, "", Exited{Code: 1, Reason: "older"}); err != nil {
		t.Fatal(err)
	}
	time.Sleep(10 * time.Millisecond)
	if err := MarkRefused(home, KindSyred, "", Refused{Cause: RefusedNoCredential, Reason: "no credential", Key: "wss://hub", Data: filepath.Join(home, "missing")}); err != nil {
		t.Fatal(err)
	}
	f, ok := LastFailure(newFakeProcs(), home, KindSyred, "", time.Time{})
	if !ok || !f.Refused || f.Code != ExitRefused || f.Reason != "no credential" || !strings.Contains(f.Remedy, "syred join") {
		t.Fatalf("failure %+v", f)
	}
	if !strings.Contains(f.Message("syred"), "refused to start: no credential") {
		t.Fatalf("message %q", f.Message("syred"))
	}
}

// A daemon that crashed leaves its process record behind: that it is gone is the
// failure, and the log its record names has the rest.
func TestLastFailureReadsACrash(t *testing.T) {
	home := t.TempDir()
	log := filepath.Join(home, "syred.log")
	if err := os.WriteFile(log, []byte("panic: boom\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := Write(Record{Kind: KindSyred, PID: 77, Start: "s77", Home: home, StartedAt: time.Now(),
		Args: []string{"run", "--log-file", log}}); err != nil {
		t.Fatal(err)
	}
	f, ok := LastFailure(newFakeProcs(), home, KindSyred, "", time.Time{})
	if !ok || f.Code != 0 || f.PID != 77 || f.Log != log || len(f.LogTail) != 1 || f.LogTail[0] != "panic: boom" {
		t.Fatalf("failure %+v %v", f, ok)
	}
	if !strings.Contains(f.Message("syred"), "ended without saying why") {
		t.Fatalf("message %q", f.Message("syred"))
	}
}
