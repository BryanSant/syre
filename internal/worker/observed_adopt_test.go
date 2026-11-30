package worker

import (
	"context"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/worker/chat"
	"github.com/BryanSant/syre/internal/worker/observe"
	"github.com/BryanSant/syre/internal/worker/procs"
)

func TestBuildCLIResumeHint(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name    string
		agent   string
		acct    chat.Account
		sid     string
		cwd     string
		wantCmd string
		wantEnv map[string]string
	}{
		{
			name:    "claude default",
			agent:   "claude",
			acct:    chat.Account{Agent: "claude", IsDefault: true},
			sid:     "sess-123",
			cwd:     "/tmp/my repo",
			wantCmd: "cd '/tmp/my repo' && claude --resume sess-123",
		},
		{
			name:  "claude secondary excludes secrets",
			agent: "claude",
			acct: chat.Account{
				Agent: "claude",
				Env: map[string]string{
					"CLAUDE_CONFIG_DIR":       "/home/u/.claude2",
					"CLAUDE_CODE_OAUTH_TOKEN": "super-secret-token",
				},
			},
			sid:     "sess-456",
			cwd:     "/src/syre",
			wantCmd: "cd /src/syre && CLAUDE_CONFIG_DIR=/home/u/.claude2 claude --resume sess-456",
			wantEnv: map[string]string{"CLAUDE_CONFIG_DIR": "/home/u/.claude2"},
		},
		{
			name:    "codex",
			agent:   "codex",
			acct:    chat.Account{Agent: "codex", IsDefault: true},
			sid:     "thr-1",
			cwd:     "/src/app",
			wantCmd: "cd /src/app && codex resume thr-1",
		},
		{
			name:    "grok",
			agent:   "grok",
			acct:    chat.Account{Agent: "grok", IsDefault: true},
			sid:     "g-1",
			cwd:     "/src/app",
			wantCmd: "cd /src/app && grok -r g-1",
		},
		{
			name:    "agy",
			agent:   "agy",
			acct:    chat.Account{Agent: "agy", IsDefault: true},
			sid:     "conv-1",
			cwd:     "/src/app",
			wantCmd: "cd /src/app && agy -c conv-1",
		},
		{
			name:    "copilot",
			agent:   "copilot",
			acct:    chat.Account{Agent: "copilot", IsDefault: true},
			sid:     "cop-1",
			cwd:     "/src/app",
			wantCmd: "cd /src/app && copilot --resume cop-1",
		},
		{
			name:    "muse has no verified cli resume flag",
			agent:   "muse",
			acct:    chat.Account{Agent: "muse", IsDefault: true},
			sid:     "m-1",
			cwd:     "/src/app",
			wantCmd: "",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cmd, env := BuildCLIResumeHint(tc.agent, tc.acct, tc.sid, tc.cwd)
			if cmd != tc.wantCmd {
				t.Fatalf("cmd = %q, want %q", cmd, tc.wantCmd)
			}
			if strings.Contains(cmd, "super-secret") {
				t.Fatalf("secret leaked into command: %q", cmd)
			}
			if len(env) != len(tc.wantEnv) {
				t.Fatalf("env = %v, want %v", env, tc.wantEnv)
			}
			for k, v := range tc.wantEnv {
				if env[k] != v {
					t.Fatalf("env[%s] = %q, want %q", k, env[k], v)
				}
			}
		})
	}
}

func TestAdoptEligibleAndIDEClient(t *testing.T) {
	t.Parallel()
	for _, a := range []string{"claude", "codex", "grok", "agy", "copilot", "muse", "mock"} {
		if ok, why := AdoptEligibleAgent(a); !ok {
			t.Fatalf("%s should be eligible, got %q", a, why)
		}
	}
	if ok, _ := AdoptEligibleAgent("cursor"); ok {
		t.Fatal("cursor should be gated until chats/ vs acp-sessions/ is verified")
	}
	if !IsIDEClient("vscode-agent-host") || !IsIDEClient("Claude Desktop") {
		t.Fatal("expected IDE clients to be detected")
	}
	if IsIDEClient("github/cli") || IsIDEClient("") {
		t.Fatal("CLI client should not be treated as IDE client")
	}
}

func TestManagedSetUnmark(t *testing.T) {
	t.Parallel()
	var ms observe.ManagedSet
	s := observe.Session{Agent: "claude", ID: "sess-1"}
	ms.Mark("", "sess-1")
	if !ms.Has(s) {
		t.Fatal("expected session marked managed")
	}
	ms.Unmark("claude", "sess-1")
	if ms.Has(s) {
		t.Fatal("expected session unmarked")
	}
}

type fakeAdoptKiller struct {
	terminated atomic.Int32
	killed     atomic.Int32
	onSignal   func(pid int)
}

func (f *fakeAdoptKiller) Terminate(pid int) error {
	f.terminated.Add(1)
	if f.onSignal != nil {
		f.onSignal(pid)
	}
	return nil
}

func (f *fakeAdoptKiller) Kill(pid int) error {
	f.killed.Add(1)
	if f.onSignal != nil {
		f.onSignal(pid)
	}
	return nil
}

func TestStopObservedPID(t *testing.T) {
	origTable := adoptProcTable
	t.Cleanup(func() { adoptProcTable = origTable })

	var alive atomic.Bool
	alive.Store(true)
	start := time.Now().Add(-10 * time.Second)
	adoptProcTable = func() ([]procs.Proc, error) {
		if !alive.Load() {
			return nil, nil
		}
		return []procs.Proc{{PID: 99991, PPID: 1, Name: "claude", Start: start}}, nil
	}
	killer := &fakeAdoptKiller{onSignal: func(int) { alive.Store(false) }}
	if err := stopObservedPID(context.Background(), 99991, time.Second, killer); err != nil {
		t.Fatalf("stopObservedPID failed: %v", err)
	}
	if killer.terminated.Load() != 1 || killer.killed.Load() != 0 {
		t.Fatalf("expected graceful terminate only, got term=%d kill=%d", killer.terminated.Load(), killer.killed.Load())
	}
	if err := stopObservedPID(context.Background(), 1, time.Second, killer); err == nil {
		t.Fatal("expected PID 1 to be refused")
	}
}

func TestCloseChatWait(t *testing.T) {
	t.Parallel()
	eng := chat.NewMockEngine()
	mgr := chat.NewManager(chat.ManagerOptions{
		Engines: map[string]chat.Engine{chat.MockAgent: eng},
		Accounts: chat.NewAccountRegistry(chat.AccountOptions{
			EnableMock:      true,
			DisableWrappers: true,
			LookPath:        func(string) (string, bool) { return "", false },
		}),
	})
	defer mgr.Shutdown(context.Background())

	mgr.Open(protocol.AgentChatOpen{ChatID: "c-rel-1", Agent: chat.MockAgent, Cwd: t.TempDir()})
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if list := mgr.Chats(); len(list) == 1 && list[0].Open {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	if err := mgr.CloseChatWait(ctx, "c-rel-1", false, time.Second); err != nil {
		t.Fatalf("CloseChatWait: %v", err)
	}
	for _, c := range mgr.Chats() {
		if c.ChatID == "c-rel-1" && c.Open {
			t.Fatal("expected chat to be closed after CloseChatWait returned")
		}
	}
}
