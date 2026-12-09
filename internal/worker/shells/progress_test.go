package shells

import (
	"testing"
	"time"
)

func (f *fakeSource) setIO(pid int, n uint64) {
	f.mu.Lock()
	defer f.mu.Unlock()
	p := f.procs[pid]
	p.IO, p.IOKnown = n, true
	f.procs[pid] = p
}

func progressOf(t *testing.T, tr *Tracker, key string) Progress {
	t.Helper()
	p, ok := tr.Progress(key)
	if !ok {
		t.Fatalf("no progress for %s", key)
	}
	return p
}

func TestProgressCPUAndIO(t *testing.T) {
	src := newFake()
	src.add(100, 1, 100, "claude", 0)
	src.add(110, 100, 100, "bash", 10, "bash", "-c", "npm test")
	src.add(111, 110, 100, "node", 11, "node", "test.js")
	src.setCPU(110, 0)
	src.setCPU(111, time.Second)
	src.setIO(110, 0)
	src.setIO(111, 1000)
	tr, c, _, _ := newTracker(src)
	roots := map[string]int{"chat:a": 100}

	tr.Tick(roots)
	p := progressOf(t, tr, "chat:a")
	if len(p.Shells) != 1 || p.Shells[0].PID != 110 || !p.Shells[0].CPUKnown || !p.Shells[0].IOKnown {
		t.Fatalf("first tick: %+v", p)
	}
	if !p.Shells[0].CPUAt.IsZero() || !p.Shells[0].IOAt.IsZero() {
		t.Fatalf("first sighting set activity: %+v", p.Shells[0])
	}

	// One tick on the CPU is not progress yet (a probe's burst looks the same).
	cpu := time.Second
	busyTick := func() ProcProgress {
		c.add(time.Second)
		cpu += 500 * time.Millisecond
		src.setCPU(111, cpu)
		tr.Tick(roots)
		return progressOf(t, tr, "chat:a").Shells[0]
	}
	sh := busyTick()
	if !sh.CPUAt.IsZero() || !sh.IOAt.IsZero() {
		t.Fatalf("one busy tick: %+v", sh)
	}
	// The test keeps using the CPU: once its busy ticks add up to cpuSustained, cpuAt
	// moves with every busy tick; ioAt does not.
	for range int(cpuSustained/time.Second) - 2 {
		if sh = busyTick(); !sh.CPUAt.IsZero() {
			t.Fatalf("CPU counted sustained early: %+v", sh)
		}
	}
	if sh = busyTick(); !sh.CPUAt.Equal(c.now.UTC()) || !sh.IOAt.IsZero() {
		t.Fatalf("sustained cpu tick: %+v", sh)
	}
	cpuAt := sh.CPUAt

	// It only reads (a remote service answering): ioAt moves, cpuAt stays.
	c.add(time.Second)
	src.setIO(111, 5000)
	tr.Tick(roots)
	sh = progressOf(t, tr, "chat:a").Shells[0]
	if !sh.CPUAt.Equal(cpuAt) || !sh.IOAt.Equal(c.now.UTC()) {
		t.Fatalf("io tick: %+v", sh)
	}
	ioAt := sh.IOAt

	// Inert: nothing moves.
	c.add(time.Minute)
	tr.Tick(roots)
	sh = progressOf(t, tr, "chat:a").Shells[0]
	if !sh.CPUAt.Equal(cpuAt) || !sh.IOAt.Equal(ioAt) {
		t.Fatalf("inert tick moved: %+v", sh)
	}

	// A child exits: the tree's sums drop, which is not activity.
	src.rm(111)
	c.add(time.Second)
	tr.Tick(roots)
	sh = progressOf(t, tr, "chat:a").Shells[0]
	if !sh.IOAt.Equal(ioAt) || !sh.CPUAt.Equal(cpuAt) {
		t.Fatalf("a dropping sum counted: %+v", sh)
	}
}

func TestProgressChurnCountsAsIO(t *testing.T) {
	// `until curl …; do sleep 30; done`: each probe is a new process in the tree.
	src := newFake()
	src.add(100, 1, 100, "claude", 0)
	src.add(110, 100, 100, "bash", 10, "bash", "-c", "until curl -sf x; do sleep 30; done")
	src.add(111, 110, 100, "sleep", 11, "sleep", "30")
	for _, pid := range []int{110, 111} {
		src.setCPU(pid, 0)
		src.setIO(pid, 0)
	}
	tr, c, _, _ := newTracker(src)
	roots := map[string]int{"chat:a": 100}
	tr.Tick(roots)
	c.add(time.Second)
	tr.Tick(roots)
	if sh := progressOf(t, tr, "chat:a").Shells[0]; !sh.IOAt.IsZero() {
		t.Fatalf("no churn yet: %+v", sh)
	}
	src.rm(111)
	src.add(112, 110, 100, "curl", 41, "curl", "-sf", "x")
	src.setCPU(112, 0)
	src.setIO(112, 0)
	c.add(time.Second)
	tr.Tick(roots)
	if sh := progressOf(t, tr, "chat:a").Shells[0]; !sh.IOAt.Equal(c.now.UTC()) {
		t.Fatalf("a new probe process is not activity: %+v", sh)
	}
}

func TestProgressUnknownIO(t *testing.T) {
	src := newFake()
	src.add(100, 1, 100, "claude", 0)
	src.add(110, 100, 100, "bash", 10, "bash", "-c", "sleep 100")
	src.add(111, 110, 100, "sleep", 11, "sleep", "100")
	src.setIO(110, 10) // 111's I/O is not readable
	tr, _, _, _ := newTracker(src)
	tr.Tick(map[string]int{"chat:a": 100})
	if sh := progressOf(t, tr, "chat:a").Shells[0]; sh.IOKnown || sh.CPUKnown {
		t.Fatalf("partial tree reported known: %+v", sh)
	}
}

func TestProgressRemembersExitedShells(t *testing.T) {
	src := newFake()
	src.add(100, 1, 100, "claude", 0)
	src.add(110, 100, 100, "bash", 10, "bash", "-c", "make build")
	tr, c, _, _ := newTracker(src)
	roots := map[string]int{"chat:a": 100}
	tr.Tick(roots)
	src.rm(110)
	c.add(time.Second)
	gone := c.now.UTC()
	tr.Tick(roots)
	p := progressOf(t, tr, "chat:a")
	if len(p.Shells) != 0 || len(p.Exited) != 1 || p.Exited[0].PID != 110 || p.Exited[0].Command != "make build" || !p.Exited[0].At.Equal(gone) {
		t.Fatalf("exited: %+v", p)
	}
	// The session ends: its record goes, the exit is still remembered.
	c.add(5 * time.Minute)
	tr.Tick(map[string]int{})
	if len(tr.sessions) != 0 {
		t.Fatalf("session kept: %v", tr.sessions)
	}
	if p := progressOf(t, tr, "chat:a"); len(p.Exited) != 1 {
		t.Fatalf("exit forgotten early: %+v", p)
	}
	c.add(6 * time.Minute)
	if _, ok := tr.Progress("chat:a"); ok {
		t.Fatal("session kept after its exits aged out")
	}
	if _, ok := tr.Progress("chat:none"); ok {
		t.Fatal("unknown session reported")
	}
}

// A loop that polls burns CPU on each probe (one busy tick in five, for as long as it
// runs): that never adds up to sustained use, so cpuAt stays unset however long it polls.
// A build that then starts working does move it.
func TestProgressProbeBurstsAreNotCPUProgress(t *testing.T) {
	src := newFake()
	src.add(100, 1, 100, "claude", 0)
	src.add(110, 100, 100, "bash", 10, "bash", "-c", "while ! gh pr checks; do sleep 4; done")
	src.add(111, 110, 100, "sleep", 11, "sleep", "4")
	src.setCPU(110, 0)
	src.setCPU(111, 0)
	tr, c, _, _ := newTracker(src)
	roots := map[string]int{"chat:a": 100}
	tr.Tick(roots)

	var cpu time.Duration
	for i := range 600 { // ten minutes of probing
		c.add(time.Second)
		if i%5 == 0 {
			cpu += 400 * time.Millisecond // the probe: 40% of its tick
			src.setCPU(110, cpu)
		}
		tr.Tick(roots)
		if sh := progressOf(t, tr, "chat:a").Shells[0]; !sh.CPUAt.IsZero() {
			t.Fatalf("tick %d: a probe's bursts counted as CPU progress: %+v", i, sh)
		}
	}
	for range int(cpuSustained / time.Second) {
		c.add(time.Second)
		cpu += 900 * time.Millisecond
		src.setCPU(110, cpu)
		tr.Tick(roots)
	}
	if sh := progressOf(t, tr, "chat:a").Shells[0]; !sh.CPUAt.Equal(c.now.UTC()) {
		t.Fatalf("sustained work after the probing: %+v", sh)
	}
}
