package worker

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/BryanSant/syre/internal/gitutil/gittest"
	"github.com/BryanSant/syre/internal/protocol"
)

type emitLog struct {
	mu  sync.Mutex
	got []protocol.ExternalSessionPayload
}

func (e *emitLog) emit(p protocol.ExternalSessionPayload) {
	e.mu.Lock()
	e.got = append(e.got, p)
	e.mu.Unlock()
}

func (e *emitLog) all() []protocol.ExternalSessionPayload {
	e.mu.Lock()
	defer e.mu.Unlock()
	return append([]protocol.ExternalSessionPayload(nil), e.got...)
}

func stubCwd(disc *SessionDiscovery, fn func(ctx context.Context, pid int) string) {
	disc.resolveCwd = fn
}

func TestHookPollKeepsPartialLines(t *testing.T) {
	home := t.TempDir()
	var log emitLog
	disc := NewSessionDiscovery(home, nil, log.emit)
	path := HookEventsPath(home)
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	line := `{"session_id":"s1","agent":"codex","event":"working","cwd":"/nonexistent-syre-test","ts":"2026-01-01T00:00:00Z"}` + "\n"
	if err := os.WriteFile(path, []byte(line[:20]), 0o600); err != nil {
		t.Fatal(err)
	}
	disc.PollHookEvents(context.Background())
	if len(log.all()) != 0 {
		t.Fatalf("partial hook line must not be emitted: %+v", log.all())
	}
	f, _ := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0)
	_, _ = f.WriteString(line[20:])
	_ = f.Close()
	disc.PollHookEvents(context.Background())
	if got := log.all(); len(got) != 1 || got[0].ExternalID != "s1" || got[0].Agent != "codex" {
		t.Fatalf("completed hook line not emitted on the next poll: %+v", got)
	}
}

// The same SessionDiscovery is reused across connections: events recorded while no Run is
// active (disconnected) are delivered by the next Run, and known sessions are re-announced.
func TestDiscoveryDeliversHookEventsWrittenWhileDisconnected(t *testing.T) {
	home := t.TempDir()
	var log emitLog
	disc := NewSessionDiscovery(home, func(int) bool { return false }, log.emit)
	stubCwd(disc, func(context.Context, int) string { return "" })

	if err := RecordHookEvent(home, HookEvent{SessionID: "during-disconnect", Agent: "grok", Event: "working", Cwd: "/x"}); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { disc.Run(ctx); close(done) }()
	deadline := time.Now().Add(5 * time.Second)
	for len(log.all()) == 0 && time.Now().Before(deadline) {
		time.Sleep(20 * time.Millisecond)
	}
	cancel()
	<-done
	got := log.all()
	if len(got) == 0 || got[0].ExternalID != "during-disconnect" {
		t.Fatalf("hook event written while disconnected was not delivered: %+v", got)
	}
	// Next connection: Resync re-announces the live session.
	before := len(got)
	disc.Resync()
	if after := log.all(); len(after) != before+1 || after[before].ExternalID != "during-disconnect" {
		t.Fatalf("Resync did not re-announce live sessions: %+v", after[before:])
	}
}

func TestRecordHookEventSkipsManagedTasks(t *testing.T) {
	home := t.TempDir()
	t.Setenv(ManagedTaskEnv, "t-ncffa")
	if err := RecordHookEvent(home, HookEvent{Agent: "claude", Event: "PreToolUse"}); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(HookEventsPath(home)); !os.IsNotExist(err) {
		t.Fatal("hook event from a managed task must not be recorded")
	}
	if _, ok := ParseHookEventLine(`{"agent":"claude","event":"Stop","task_id":"x"}`); ok {
		t.Fatal("hook line carrying task_id must not become an external session")
	}
}

func TestClaudeNotificationHookClassification(t *testing.T) {
	cases := []struct {
		name string
		line string
		want protocol.ChatStatus
	}{
		{
			name: "idle_prompt notification is idle",
			line: `{"session_id":"s1","agent":"claude","event":"Notification","notification_type":"idle_prompt","message":"Claude is waiting for your input"}`,
			want: protocol.ChatStatusIdle,
		},
		{
			name: "auth_success notification is idle",
			line: `{"session_id":"s1","agent":"claude","event":"Notification","notification_type":"auth_success","message":"Authenticated"}`,
			want: protocol.ChatStatusIdle,
		},
		{
			name: "legacy idle nag without notification_type is idle",
			line: `{"session_id":"s1","agent":"claude","event":"Notification","message":"Claude is waiting for your input"}`,
			want: protocol.ChatStatusIdle,
		},
		{
			name: "permission_prompt notification awaits decision",
			line: `{"session_id":"s1","agent":"claude","event":"Notification","notification_type":"permission_prompt","message":"Claude needs your permission to use Bash"}`,
			want: protocol.ChatStatusAwaitingDecision,
		},
		{
			name: "elicitation_dialog notification awaits decision",
			line: `{"session_id":"s1","agent":"claude","event":"Notification","notification_type":"elicitation_dialog","message":"Choose deployment target"}`,
			want: protocol.ChatStatusAwaitingDecision,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			p, ok := ParseHookEventLine(tc.line)
			if !ok {
				t.Fatalf("ParseHookEventLine(%s) returned ok=false", tc.line)
			}
			if p.Status != tc.want {
				t.Fatalf("status = %q, want %q", p.Status, tc.want)
			}
		})
	}
}

func TestApplyHookInputReadsNotificationType(t *testing.T) {
	ev := HookEvent{Agent: "claude", Event: "Notification"}
	ApplyHookInput(&ev, []byte(`{"session_id":"c1","hook_event_name":"Notification","notification_type":"idle_prompt","message":"Claude is waiting for your input","cwd":"/repo"}`))
	if ev.NotificationType != "idle_prompt" || ev.Message != "Claude is waiting for your input" || ev.SessionID != "c1" {
		t.Fatalf("ApplyHookInput = %+v", ev)
	}
}

func TestPassiveScanSkipsManagedProcessTree(t *testing.T) {
	var log emitLog
	const managed = 4242
	disc := NewSessionDiscovery(t.TempDir(), func(pid int) bool { return pid == managed }, log.emit)
	stubCwd(disc, func(context.Context, int) string { return "/work" })
	disc.scanProcessList(context.Background(), []psEntry{
		{pid: managed, ppid: 1, comm: "/usr/local/bin/claude"},
		{pid: 5000, ppid: managed, comm: "claude"}, // helper spawned by the managed agent
		{pid: 6000, ppid: 1, comm: "claude"},       // user's own session
	})
	got := log.all()
	if len(got) != 1 || got[0].ExternalID != "pid-6000" {
		t.Fatalf("expected only the unmanaged process as external, got %+v", got)
	}
}

func TestPassiveScanUnresolvedCwdKeepsSession(t *testing.T) {
	var log emitLog
	disc := NewSessionDiscovery(t.TempDir(), nil, log.emit)
	procs := []psEntry{{pid: 7000, ppid: 1, comm: "codex"}}

	stubCwd(disc, func(context.Context, int) string { return "/repo" })
	disc.scanProcessList(context.Background(), procs)

	// lsof now times out: the live process must not flicker to done, and the cached cwd
	// is used for it.
	disc.cwdTimeout = 20 * time.Millisecond
	disc.resolveCwd = func(ctx context.Context, _ int) string { <-ctx.Done(); return "" }
	disc.scanProcessList(context.Background(), procs)

	// With the cache dropped, an unresolved but known PID still counts as present.
	disc.mu.Lock()
	delete(disc.cwdCache, 7000)
	disc.mu.Unlock()
	disc.scanProcessList(context.Background(), procs)
	for _, p := range log.all() {
		if p.Status == "done" {
			t.Fatalf("live session marked done after an unresolved cwd: %+v", log.all())
		}
	}

	// Once the process is gone it is marked done.
	disc.scanProcessList(context.Background(), nil)
	got := log.all()
	if last := got[len(got)-1]; last.ExternalID != "pid-7000" || last.Status != "done" {
		t.Fatalf("exited process not marked done: %+v", got)
	}
}

func TestPassiveScanPerProcessTimeout(t *testing.T) {
	var log emitLog
	disc := NewSessionDiscovery(t.TempDir(), nil, log.emit)
	disc.cwdTimeout = 50 * time.Millisecond
	stubCwd(disc, func(ctx context.Context, pid int) string {
		if pid == 1111 {
			<-ctx.Done() // hung lsof for this process only
			return ""
		}
		return "/fast"
	})
	disc.scanProcessList(context.Background(), []psEntry{
		{pid: 1111, ppid: 1, comm: "claude"},
		{pid: 2222, ppid: 1, comm: "grok"},
	})
	got := log.all()
	if len(got) != 1 || got[0].ExternalID != "pid-2222" {
		t.Fatalf("a slow lookup for one process must not starve the others: %+v", got)
	}
}

func TestAgentDiscoveryDisabledHelper(t *testing.T) {
	cases := []struct {
		val  string
		want bool
	}{
		{"", false},
		{"0", false},
		{"false", false},
		{"no", false},
		{"1", true},
		{" 1 ", true},
		{"true", true},
		{"TRUE", true},
		{" True ", true},
	}
	for _, tc := range cases {
		t.Setenv(DisableAgentDiscoveryEnv, tc.val)
		if got := agentDiscoveryDisabled(); got != tc.want {
			t.Errorf("%s=%q: agentDiscoveryDisabled() = %v, want %v", DisableAgentDiscoveryEnv, tc.val, got, tc.want)
		}
	}
}

func TestDisableAgentDiscoverySkipsPassiveAndHooks(t *testing.T) {
	for _, envVal := range []string{"1", "true"} {
		t.Run(envVal, func(t *testing.T) {
			home := t.TempDir()
			t.Setenv(DisableAgentDiscoveryEnv, envVal)

			// Pre-populate hook-events.jsonl directly (as if written by a host hook)
			// and verify PollHookEvents, scanProcessList, ScanPassiveProcesses, Resync, and Run emit nothing.
			path := HookEventsPath(home)
			if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
				t.Fatal(err)
			}
			line := `{"session_id":"host-1","agent":"claude","event":"working","cwd":"/host/repo","ts":"2026-01-01T00:00:00Z"}` + "\n"
			if err := os.WriteFile(path, []byte(line), 0o600); err != nil {
				t.Fatal(err)
			}

			var log emitLog
			disc := NewSessionDiscovery(home, nil, log.emit)
			stubCwd(disc, func(context.Context, int) string { return "/host/repo" })

			// Seed activeExternal to verify Resync is also suppressed.
			disc.activeExternal["seeded"] = protocol.ExternalSessionPayload{
				ExternalID: "seeded",
				Agent:      "claude",
				Status:     "working",
				Source:     protocol.ObservedSourceHook,
			}

			disc.PollHookEvents(context.Background())
			disc.scanProcessList(context.Background(), []psEntry{
				{pid: 6000, ppid: 1, pcpu: 12.0, comm: "/usr/local/bin/claude"},
				{pid: 6001, ppid: 1, pcpu: 0.5, comm: "codex"},
			})
			disc.ScanPassiveProcesses(context.Background())
			disc.Resync()

			// Run must return immediately without starting tickers or emitting.
			done := make(chan struct{})
			go func() {
				disc.Run(context.Background())
				close(done)
			}()
			select {
			case <-done:
			case <-time.After(2 * time.Second):
				t.Fatal("SessionDiscovery.Run did not return promptly when agent discovery is disabled")
			}

			if got := log.all(); len(got) != 0 {
				t.Fatalf("expected no external sessions when %s=%s, got %+v", DisableAgentDiscoveryEnv, envVal, got)
			}
		})
	}
}

func TestDisableAgentDiscoveryDaemonKeepsManagedSessions(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv(StateDirEnv, t.TempDir())
	t.Setenv(DisableAgentDiscoveryEnv, "1")

	// Pre-populate a host hook event that a normal daemon would pick up.
	path := HookEventsPath(home)
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(`{"session_id":"host-ext","agent":"claude","event":"working","cwd":"/host","ts":"2026-01-01T00:00:00Z"}`+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	hub := newFakeHub(t)
	d, _ := startTestDaemon(t, hub, nil)
	if d.discovery != nil {
		t.Fatal("Daemon.discovery must be nil when agent discovery is disabled")
	}
	c := hub.accept(t)
	c.waitFor(t, 5*time.Second, "worker.hello", isType(protocol.MsgWorkerHello))

	// Managed mock chat must continue to work normally.
	c.send(t, protocol.MsgAgentChatOpen, "", protocol.AgentChatOpen{ChatID: "managed-1", Agent: "mock", AccountID: "mock", Cwd: t.TempDir(), CredentialLease: &protocol.CredentialLease{SubscriptionID: "mock", Provider: "mock"}})
	c.send(t, protocol.MsgAgentChatPrompt, "", protocol.AgentChatPrompt{ChatID: "managed-1", TurnID: "t1", Text: "hello"})

	var sawExternal bool
	for {
		env := c.waitFor(t, 10*time.Second, "managed chat turn_end", func(e protocol.Envelope) bool {
			if e.Type == protocol.MsgExternalSession {
				sawExternal = true
				return false
			}
			if e.Type != protocol.MsgAgentChatEvent {
				return false
			}
			ev, err := protocol.DecodePayload[protocol.AgentChatEvent](e)
			return err == nil && ev.ChatID == "managed-1" && ev.Kind == protocol.EventTurnEnd && ev.TurnID == "t1"
		})
		_ = env
		break
	}
	if sawExternal {
		t.Fatal("daemon emitted MsgExternalSession while agent discovery is disabled")
	}
}

// A passive process's cwd is resolved once, not on every scan.
func TestPassiveScanResolvesCwdOnce(t *testing.T) {
	disc := NewSessionDiscovery(t.TempDir(), nil, func(protocol.ExternalSessionPayload) {})
	calls := 0
	disc.resolveCwd = func(context.Context, int) string { calls++; return "/repo" }
	procs := []psEntry{{pid: 7100, ppid: 1, comm: "codex"}}
	for range 3 {
		disc.scanProcessList(context.Background(), procs)
	}
	if calls != 1 {
		t.Fatalf("cwd resolved %d times over three scans, want once", calls)
	}
	// A new process on the same PID is resolved again.
	disc.scanProcessList(context.Background(), []psEntry{{pid: 7100, ppid: 1, comm: "claude"}})
	if calls != 2 {
		t.Fatalf("a reused PID's cwd was not resolved again (%d calls)", calls)
	}
}

// A session that ended is forgotten after its end was reported, so the roster does not
// grow with every agent process ever seen.
func TestDiscoveryForgetsEndedSessions(t *testing.T) {
	var log emitLog
	disc := NewSessionDiscovery(t.TempDir(), nil, log.emit)
	disc.resolveCwd = func(context.Context, int) string { return "/repo" }
	for pid := 7200; pid < 7210; pid++ {
		disc.scanProcessList(context.Background(), []psEntry{{pid: pid, ppid: 1, comm: "codex"}})
	}
	disc.scanProcessList(context.Background(), nil)
	disc.scanProcessList(context.Background(), nil)
	disc.mu.Lock()
	n := len(disc.activeExternal)
	disc.mu.Unlock()
	if n != 0 {
		t.Fatalf("%d ended sessions kept", n)
	}
	done := 0
	for _, p := range log.all() {
		if p.Status == protocol.ChatStatusDone {
			done++
		}
	}
	if done != 10 {
		t.Fatalf("%d ends reported, want 10", done)
	}
}

// gitBranchOf reads what git rev-parse --abbrev-ref HEAD prints, without running git: in
// a repository, a subfolder, a linked worktree, detached, and outside any repository.
func TestGitBranchOfMatchesGit(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("no git")
	}
	repo := initGitRepo(t)
	sub := filepath.Join(repo, "a", "b")
	if err := os.MkdirAll(sub, 0o755); err != nil {
		t.Fatal(err)
	}
	gittest.Run(t, repo, "checkout", "-q", "-b", "feature/x")
	wt := filepath.Join(t.TempDir(), "wt")
	gittest.Run(t, repo, "worktree", "add", "-q", "-b", "syre/wt", wt)
	detached := filepath.Join(t.TempDir(), "det")
	gittest.Run(t, repo, "worktree", "add", "-q", "--detach", detached)

	for _, dir := range []string{repo, sub, wt, detached} {
		if got, want := gitBranchOf(dir), gittest.Run(t, dir, "rev-parse", "--abbrev-ref", "HEAD"); got != want {
			t.Errorf("gitBranchOf(%s) = %q, git says %q", dir, got, want)
		}
	}
	if got := gitBranchOf(t.TempDir()); got != "" {
		t.Errorf("outside a repository = %q", got)
	}
}
