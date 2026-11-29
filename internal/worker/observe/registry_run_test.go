package observe

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/BryanSant/syre/internal/protocol"
)

// dirSource is a store on disk: each <id>.log in dir is a session, one event per line.
type dirSource struct {
	dir       string
	discovers atomic.Int32
	expired   atomic.Int32
	mu        sync.Mutex
	pid       map[string]int // session id → its live process
}

func (d *dirSource) Agent() string             { return "dir" }
func (d *dirSource) WatchDirs() []WatchDir     { return []WatchDir{{Path: d.dir}} }
func (d *dirSource) ExpireProcs()              { d.expired.Add(1) }
func (d *dirSource) setPID(id string, pid int) { d.mu.Lock(); d.pid[id] = pid; d.mu.Unlock() }

func (d *dirSource) Discover(context.Context, time.Time) ([]Session, error) {
	d.discovers.Add(1)
	ents, err := os.ReadDir(d.dir)
	if err != nil {
		return nil, err
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	var out []Session
	for _, e := range ents {
		id, ok := strings.CutSuffix(e.Name(), ".log")
		if !ok {
			continue
		}
		info, err := e.Info()
		if err != nil {
			continue
		}
		pid := d.pid[id] // every session, whatever since: one whose process exits is reported not alive
		s := Session{Agent: "dir", ID: id, Path: filepath.Join(d.dir, e.Name()), Size: info.Size(), ModTime: info.ModTime()}
		if pid > 0 {
			s.PID, s.Ancestors, s.Alive = pid, []int{1}, true
		}
		out = append(out, s)
	}
	return out, nil
}

func (d *dirSource) Read(_ context.Context, s Session, offset int64) ([]protocol.AgentChatEvent, int64, error) {
	raw, err := os.ReadFile(s.Path)
	if err != nil {
		return nil, offset, err
	}
	body := string(raw[offset:])
	end := strings.LastIndexByte(body, '\n') + 1
	var evs []protocol.AgentChatEvent
	for line := range strings.SplitSeq(body[:end], "\n") {
		if line != "" {
			evs = append(evs, protocol.AgentChatEvent{Kind: protocol.EventMessageDelta, Text: line})
		}
	}
	return evs, offset + int64(end), nil
}

// runRegistry runs r until the test ends.
func runRegistry(t *testing.T, r *Registry) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { r.Run(ctx, nil); close(done) }()
	t.Cleanup(func() { cancel(); <-done })
}

// waitFor polls cond until it holds or d passes, and returns how long it took.
func waitFor(t *testing.T, d time.Duration, what string, cond func() bool) time.Duration {
	t.Helper()
	start := time.Now()
	for !cond() {
		if time.Since(start) > d {
			t.Fatalf("%s: not within %v", what, d)
		}
		time.Sleep(10 * time.Millisecond)
	}
	return time.Since(start)
}

func (s *sink) count() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.us)
}

// A new session file is reported as soon as the watcher sees it, long before the
// safety tick; while nothing changes, nothing is discovered.
func TestRunReportsANewSessionFromTheWatcher(t *testing.T) {
	src := &dirSource{dir: t.TempDir(), pid: map[string]int{}}
	out := &sink{}
	r := New(Config{Sources: []Source{src}, Emit: out.emit, Grace: -1, SlowInterval: time.Hour, PollInterval: time.Hour})
	runRegistry(t, r)
	waitFor(t, 2*time.Second, "first discovery", func() bool { return src.discovers.Load() >= 1 })
	time.Sleep(200 * time.Millisecond) // the watch is set up before the first discovery

	if err := os.WriteFile(filepath.Join(src.dir, "s1.log"), []byte("hello\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	took := waitFor(t, 3*time.Second, "new session reported", func() bool { return eq(out.texts("s1"), "hello") })
	if took > 2*time.Second {
		t.Fatalf("reported after %v, want within 2 s", took)
	}
	t.Logf("reported %v after the file appeared", took)

	// Appends are reported too: by the directory watch (inotify, ReadDirectoryChangesW)
	// or, on macOS, the hot session's file watch.
	f, err := os.OpenFile(filepath.Join(src.dir, "s1.log"), os.O_APPEND|os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = f.WriteString("world\n")
	_ = f.Close()
	waitFor(t, 3*time.Second, "append reported", func() bool { return eq(out.texts("s1"), "hello", "world") })

	// Idle: no change, no discovery.
	time.Sleep(watchMinGap + 200*time.Millisecond)
	n := src.discovers.Load()
	time.Sleep(1500 * time.Millisecond)
	if got := src.discovers.Load(); got != n {
		t.Fatalf("%d discoveries on idle ticks, want none", got-n)
	}
}

// Without a watcher every source is polled, as before watchers.
func TestRunPollsWhenTheWatcherFails(t *testing.T) {
	src := &dirSource{dir: t.TempDir(), pid: map[string]int{}}
	out := &sink{}
	r := New(Config{Sources: []Source{src}, Emit: out.emit, Grace: -1, SlowInterval: time.Hour, PollInterval: 200 * time.Millisecond})
	r.cfg.newWatcher = func() (dirWatcher, error) { return nil, errors.New("no inotify") }
	runRegistry(t, r)
	waitFor(t, 2*time.Second, "first discovery", func() bool { return src.discovers.Load() >= 1 })
	if err := os.WriteFile(filepath.Join(src.dir, "s1.log"), []byte("hello\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	waitFor(t, 2*time.Second, "polled session reported", func() bool { return eq(out.texts("s1"), "hello") })
	n := src.discovers.Load()
	time.Sleep(time.Second)
	if got := src.discovers.Load() - n; got < 3 {
		t.Fatalf("%d polls in 1 s without a watcher, want about 5", got)
	}
}

// A watcher that stops (its events channel closes) falls back to polling.
func TestRunPollsAfterTheWatcherStops(t *testing.T) {
	src := &dirSource{dir: t.TempDir(), pid: map[string]int{}}
	out := &sink{}
	fw := &stubWatcher{events: make(chan string), errs: make(chan error)}
	r := New(Config{Sources: []Source{src}, Emit: out.emit, Grace: -1, SlowInterval: time.Hour, PollInterval: 200 * time.Millisecond})
	r.cfg.newWatcher = func() (dirWatcher, error) { return fw, nil }
	runRegistry(t, r)
	waitFor(t, 2*time.Second, "first discovery", func() bool { return src.discovers.Load() >= 1 })
	close(fw.events)
	if err := os.WriteFile(filepath.Join(src.dir, "s1.log"), []byte("hello\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	waitFor(t, 2*time.Second, "session reported by the fallback poll", func() bool { return eq(out.texts("s1"), "hello") })
}

type stubWatcher struct {
	events chan string
	errs   chan error
}

func (w *stubWatcher) AddDir(string, bool) error { return nil }
func (w *stubWatcher) Remove(string)             {}
func (w *stubWatcher) WatchFile(string) error    { return nil }
func (w *stubWatcher) Events() <-chan string     { return w.events }
func (w *stubWatcher) Errors() <-chan error      { return w.errs }
func (w *stubWatcher) Close() error              { return nil }

// A live session's process exiting is seen within the check interval, with no
// listing in between: the source's process cache is dropped and it is discovered.
func TestRunSeesAProcessExitBetweenDiscoveries(t *testing.T) {
	src := &dirSource{dir: t.TempDir(), pid: map[string]int{}}
	if err := os.WriteFile(filepath.Join(src.dir, "s1.log"), []byte("hello\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	src.setPID("s1", 4242)
	var dead atomic.Bool
	var checks atomic.Int32
	out := &sink{}
	r := New(Config{Sources: []Source{src}, Emit: out.emit, Grace: -1, SlowInterval: time.Hour, PollInterval: time.Hour,
		CheckInterval: 100 * time.Millisecond})
	r.cfg.gone = func(pid int) bool { checks.Add(1); return pid == 4242 && dead.Load() }
	r.cfg.newWatcher = func() (dirWatcher, error) {
		return &stubWatcher{events: make(chan string), errs: make(chan error)}, nil
	}
	runRegistry(t, r)
	waitFor(t, 2*time.Second, "live session reported", func() bool { return out.count() >= 1 })
	waitFor(t, 2*time.Second, "process checked", func() bool { return checks.Load() >= 2 })
	n := src.discovers.Load()
	time.Sleep(300 * time.Millisecond)
	if src.discovers.Load() != n {
		t.Fatal("a live session with a running process was discovered again on a check tick")
	}

	src.setPID("s1", 0) // what the source sees once its process cache is fresh
	dead.Store(true)
	took := waitFor(t, 2*time.Second, "exit seen", func() bool {
		r.mu.Lock()
		defer r.mu.Unlock()
		tr := r.sessions["dir//s1"]
		return tr != nil && !tr.s.Live()
	})
	if src.expired.Load() == 0 {
		t.Fatal("the source's process cache was not dropped")
	}
	t.Logf("exit seen after %v", took)
}

// The grace holds back only a session that might be Syre's own: one whose process and
// parents are known, or any while Syre runs no agent, is reported at once.
func TestRegistryGraceOnlyWhenItMightBeManaged(t *testing.T) {
	ctx := context.Background()
	src, out, clk := newFake(), &sink{}, newClock()
	busy := true
	r := New(Config{Sources: []Source{src}, Emit: out.emit, Now: clk.now, Grace: 3 * time.Second,
		MayManage: func() bool { return busy }})
	src.write("s1", "hello\n", clk.t)
	r.Poll(ctx)
	if got := out.texts("s1"); len(got) != 0 {
		t.Fatalf("reported during the grace while Syre runs agents: %v", got)
	}
	r.mu.Lock()
	graceAt := r.graceAt
	r.mu.Unlock()
	if !graceAt.Equal(clk.t.Add(3 * time.Second)) {
		t.Fatalf("grace ends at %v, want a wake-up at %v", graceAt, clk.t.Add(3*time.Second))
	}
	busy = false
	src.write("s2", "hi\n", clk.t)
	r.Poll(ctx)
	if got := out.texts("s2"); !eq(got, "hi") {
		t.Fatalf("held back while Syre runs no agent: %v", got)
	}

	// Its process and parents known: Managed has decided, no grace.
	busy = true
	p := &pidFake{fakeSource: newFake()}
	r2 := New(Config{Sources: []Source{p}, Emit: out.emit, Now: clk.now, Grace: 3 * time.Second, MayManage: func() bool { return busy }})
	p.write("s3", "yo\n", clk.t)
	r2.Poll(ctx)
	if got := out.texts("s3"); !eq(got, "yo") {
		t.Fatalf("a session with a known process was held back: %v", got)
	}
}

// pidFake reports every session with a process and its parents.
type pidFake struct{ *fakeSource }

func (p *pidFake) Discover(ctx context.Context, since time.Time) ([]Session, error) {
	ss, err := p.fakeSource.Discover(ctx, since)
	for i := range ss {
		ss[i].PID, ss[i].Ancestors = 99, []int{1}
	}
	return ss, err
}
