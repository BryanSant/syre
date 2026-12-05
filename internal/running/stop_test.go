package running

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// fakeProcs is a process table: pid -> start time. Terminate and Kill remove a
// process unless it ignores them.
type fakeProcs struct {
	procs      map[int]string
	ignoreTerm map[int]bool
	terminated []int
	killed     []int
}

func newFakeProcs() *fakeProcs {
	return &fakeProcs{procs: map[int]string{}, ignoreTerm: map[int]bool{}}
}

func (f *fakeProcs) Start(pid int) (string, error) {
	s, ok := f.procs[pid]
	if !ok {
		return "", os.ErrNotExist
	}
	return s, nil
}

func (f *fakeProcs) Terminate(e Entry) error {
	f.terminated = append(f.terminated, e.PID)
	if !f.ignoreTerm[e.PID] {
		delete(f.procs, e.PID)
	}
	return nil
}

func (f *fakeProcs) Kill(pid int) error {
	f.killed = append(f.killed, pid)
	delete(f.procs, pid)
	return nil
}

// fakeServices runs services: name -> pid. Stop ends the service's process.
type fakeServices struct {
	procs   *fakeProcs
	running map[string]int
	stopped []string
	started []string
}

func (f *fakeServices) Stop(_ context.Context, svc Service) error {
	f.stopped = append(f.stopped, svc.Name)
	delete(f.procs.procs, f.running[svc.Name])
	delete(f.running, svc.Name)
	return nil
}

func (f *fakeServices) Start(_ context.Context, svc Service) error {
	f.started = append(f.started, svc.Name)
	return nil
}

func (f *fakeServices) Runs(_ context.Context, svc Service, e Entry) bool {
	pid, ok := f.running[svc.Name]
	return ok && pid == e.PID
}

func testStopper(p *fakeProcs, s *fakeServices) *Stopper {
	return &Stopper{Procs: p, Services: s, Wait: time.Second, Poll: 100 * time.Millisecond, Sleep: func(time.Duration) {}}
}

func record(t *testing.T, p *fakeProcs, home, kind string, pid int, svc *Service) Record {
	t.Helper()
	r := Record{Kind: kind, PID: pid, Start: "start-" + kind, Home: home, Service: svc, StartedAt: time.Now()}
	p.procs[pid] = r.Start
	if _, err := Write(r); err != nil {
		t.Fatal(err)
	}
	return r
}

func noRecords(t *testing.T, home, kind string) {
	t.Helper()
	if l := List(home, kind); len(l) != 0 {
		t.Fatalf("records left in %s: %+v", home, l)
	}
}

func TestStopHandStartedHub(t *testing.T) {
	home := t.TempDir()
	p := newFakeProcs()
	s := &fakeServices{procs: p, running: map[string]int{}}
	record(t, p, home, KindHub, 100, nil)
	out := testStopper(p, s).Stop(context.Background(), home, KindHub)
	if len(out) != 1 || !out[0].Stopped || out[0].Service != nil || out[0].Forced {
		t.Fatalf("outcome: %+v", out)
	}
	if len(p.terminated) != 1 || p.terminated[0] != 100 || len(p.killed) != 0 || len(s.stopped) != 0 {
		t.Fatalf("terminated %v killed %v services %v", p.terminated, p.killed, s.stopped)
	}
	if line := out[0].Line(); !strings.Contains(line, "started by hand") || !strings.Contains(line, "pid 100") {
		t.Fatalf("line: %s", line)
	}
	noRecords(t, home, KindHub)
	// A hand-started hub leaves no marker: the next syre open starts a hub directly.
	if _, ok := ReadStopped(home, KindHub); ok {
		t.Fatal("a hand-started hub left a stop marker")
	}
}

func TestStopServiceManagedHub(t *testing.T) {
	home := t.TempDir()
	p := newFakeProcs()
	svc := &Service{Mechanism: Launchd, Name: "dev.syre.hub"}
	s := &fakeServices{procs: p, running: map[string]int{"dev.syre.hub": 200}}
	record(t, p, home, KindHub, 200, svc)
	out := testStopper(p, s).Stop(context.Background(), home, KindHub)
	if len(out) != 1 || !out[0].Stopped || out[0].Service == nil {
		t.Fatalf("outcome: %+v", out)
	}
	// Stopped through the service (so KeepAlive does not bring it back), not signalled.
	if len(s.stopped) != 1 || s.stopped[0] != "dev.syre.hub" || len(p.terminated) != 0 {
		t.Fatalf("services %v terminated %v", s.stopped, p.terminated)
	}
	if line := out[0].Line(); !strings.Contains(line, "LaunchAgent dev.syre.hub") || !strings.Contains(line, "launchctl bootout") ||
		!strings.Contains(line, "stays installed") {
		t.Fatalf("line: %s", line)
	}
	m, ok := ReadStopped(home, KindHub)
	if !ok || len(m.Services) != 1 || m.Services[0] != *svc {
		t.Fatalf("marker: %+v %v", m, ok)
	}
	noRecords(t, home, KindHub)

	// syre open / syre serve: the service starts again and the marker goes.
	started, err := Restart(context.Background(), s, home, KindHub)
	if err != nil || len(started) != 1 || len(s.started) != 1 || s.started[0] != "dev.syre.hub" {
		t.Fatalf("restart: %v %v %v", started, err, s.started)
	}
	if _, ok := ReadStopped(home, KindHub); ok {
		t.Fatal("marker left after restart")
	}
}

func TestStopLeavesAnotherHomesHubAlone(t *testing.T) {
	mine, theirs := t.TempDir(), t.TempDir()
	p := newFakeProcs()
	// The other home's hub runs under the service name this home would use too.
	svc := &Service{Mechanism: Systemd, Name: "syre-hub.service"}
	s := &fakeServices{procs: p, running: map[string]int{"syre-hub.service": 300}}
	record(t, p, theirs, KindHub, 300, svc)
	if out := testStopper(p, s).Stop(context.Background(), mine, KindHub); len(out) != 0 {
		t.Fatalf("stopped something in another home: %+v", out)
	}
	if _, ok := p.procs[300]; !ok || len(s.stopped) != 0 || len(p.terminated) != 0 {
		t.Fatal("another home's hub was touched")
	}

	// This home's own hand-started hub, whose record names that service (it runs
	// another process): the hub is signalled, the service is left alone.
	r := record(t, p, mine, KindHub, 301, svc)
	out := testStopper(p, s).Stop(context.Background(), mine, KindHub)
	if len(out) != 1 || !out[0].Stopped || out[0].Service != nil {
		t.Fatalf("outcome: %+v", out)
	}
	if len(s.stopped) != 0 || p.procs[300] == "" || len(p.terminated) != 1 || p.terminated[0] != r.PID {
		t.Fatalf("services %v terminated %v", s.stopped, p.terminated)
	}
}

func TestStopSkipsReusedPID(t *testing.T) {
	home := t.TempDir()
	p := newFakeProcs()
	s := &fakeServices{procs: p, running: map[string]int{}}
	record(t, p, home, KindSyred, 400, nil)
	p.procs[400] = "another program's start time" // the pid was reused
	out := testStopper(p, s).Stop(context.Background(), home, KindSyred)
	if len(out) != 1 || out[0].Stopped || !strings.Contains(out[0].Line(), "now belongs to another process") {
		t.Fatalf("outcome: %+v", out)
	}
	if len(p.terminated) != 0 || len(p.killed) != 0 || p.procs[400] == "" {
		t.Fatal("the process now holding the pid was signalled")
	}
	noRecords(t, home, KindSyred)
	if _, ok := ReadStopped(home, KindSyred); ok {
		t.Fatal("marker written although nothing was stopped")
	}
}

func TestStopNotRunning(t *testing.T) {
	home := t.TempDir()
	p := newFakeProcs()
	s := &fakeServices{procs: p, running: map[string]int{}}
	if out := testStopper(p, s).Stop(context.Background(), home, KindHub); len(out) != 0 {
		t.Fatalf("outcome with no records: %+v", out)
	}
	// A record of a process that has exited is cleaned up, and nothing is signalled.
	r := record(t, p, home, KindHub, 500, nil)
	delete(p.procs, r.PID)
	out := testStopper(p, s).Stop(context.Background(), home, KindHub)
	if len(out) != 1 || out[0].Stopped || !strings.Contains(out[0].Line(), "no longer running") || len(p.terminated) != 0 {
		t.Fatalf("outcome: %+v", out)
	}
	noRecords(t, home, KindHub)
}

func TestStopForcesAfterTimeout(t *testing.T) {
	home := t.TempDir()
	p := newFakeProcs()
	s := &fakeServices{procs: p, running: map[string]int{}}
	record(t, p, home, KindSyred, 600, nil)
	p.ignoreTerm[600] = true
	out := testStopper(p, s).Stop(context.Background(), home, KindSyred)
	if len(out) != 1 || !out[0].Stopped || !out[0].Forced || len(p.killed) != 1 {
		t.Fatalf("outcome: %+v killed %v", out, p.killed)
	}
	if !strings.Contains(out[0].Line(), "forced") {
		t.Fatalf("line: %s", out[0].Line())
	}
	// A stopped syred leaves a marker, so the hub does not restart it.
	if _, ok := ReadStopped(home, KindSyred); !ok {
		t.Fatal("no syred stop marker")
	}
}

func TestStopRequested(t *testing.T) {
	home := t.TempDir()
	ctx, cancel := StopRequested(context.Background(), home, KindHub, 10*time.Millisecond)
	defer cancel()
	e := Entry{Path: recordPath(home, KindHub, os.Getpid())}
	if err := os.MkdirAll(filepath.Dir(e.Path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(StopRequestPath(e), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	select {
	case <-ctx.Done():
	case <-time.After(5 * time.Second):
		t.Fatal("the stop request was not noticed")
	}
	// The daemon logs why it stops.
	if cause := context.Cause(ctx); !errors.Is(cause, ErrStopRequested) {
		t.Fatalf("cause = %v", cause)
	}
}

func TestStopRequestedCancelHasNoStopCause(t *testing.T) {
	ctx, cancel := StopRequested(context.Background(), t.TempDir(), KindSyred, time.Hour)
	cancel()
	if cause := context.Cause(ctx); !errors.Is(cause, context.Canceled) || errors.Is(cause, ErrStopRequested) {
		t.Fatalf("cause = %v", cause)
	}
}

func TestSelfRecordMatchesProcessStart(t *testing.T) {
	home := t.TempDir()
	r := Self(KindHub, home, nil)
	if r.Start == "" {
		t.Fatal("no start time for this process")
	}
	remove, err := Write(r)
	if err != nil {
		t.Fatal(err)
	}
	if got := Running(OSProcs{}, home, KindHub); len(got) != 1 || got[0].PID != os.Getpid() {
		t.Fatalf("running: %+v", got)
	}
	remove()
	noRecords(t, home, KindHub)
}
