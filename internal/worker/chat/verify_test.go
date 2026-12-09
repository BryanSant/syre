package chat

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/BryanSant/syre/internal/protocol"
)

func TestManagerTurnEndVerifyDigest(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("uses sh syntax")
	}
	dir := t.TempDir()

	var (
		mu     sync.Mutex
		events []protocol.AgentChatEvent
		doneCh = make(chan protocol.AgentChatEvent, 8)
	)
	isolateState(t)
	mgr := NewManager(ManagerOptions{
		Engines: map[string]Engine{MockAgent: NewMockEngine()},
		Sink: func(ev protocol.AgentChatEvent) {
			mu.Lock()
			events = append(events, ev)
			mu.Unlock()
			if ev.Kind == protocol.EventTurnEnd {
				doneCh <- ev
			}
		},
		MachineName: "test-box",
	})
	defer mgr.Shutdown(context.Background())

	waitTurnEnd := func(chatID string) protocol.AgentChatEvent {
		t.Helper()
		timeout := time.After(5 * time.Second)
		for {
			select {
			case ev := <-doneCh:
				if ev.ChatID == chatID {
					return ev
				}
			case <-timeout:
				t.Fatalf("timed out waiting for turn_end on %s", chatID)
			}
		}
	}

	// 1. No verify command and no pipeline -> no gate, Verify nil, status review.
	mgr.Open(withLease(protocol.AgentChatOpen{
		ChatID:   "c-skip",
		Agent:    MockAgent,
		Cwd:      dir,
		IssueSID: "SYR-SKIP1",
	}))
	mgr.Prompt(protocol.AgentChatPrompt{ChatID: "c-skip", TurnID: "t1", Text: "hello"})
	evSkip := waitTurnEnd("c-skip")
	if evSkip.Digest == nil || evSkip.Digest.Verify != nil || evSkip.Digest.Status != protocol.DigestStatusReview {
		t.Fatalf("skip digest = %+v", evSkip.Digest)
	}

	// 2. Failing verify command -> status failed, Failure.Category=verify, tests + tail populated.
	failCmd := "printf '%s\\n' '--- FAIL: TestGate (0.00s)' '    gate_test.go:9: boom' 'FAIL\texample.com/gate\t0.01s' && exit 1"
	mgr.Open(withLease(protocol.AgentChatOpen{
		ChatID:    "c-fail",
		Agent:     MockAgent,
		Cwd:       dir,
		IssueSID:  "SYR-FAIL1",
		VerifyCmd: failCmd,
	}))
	mgr.Prompt(protocol.AgentChatPrompt{ChatID: "c-fail", TurnID: "t1", Text: "hello"})
	evFail := waitTurnEnd("c-fail")
	if evFail.Digest == nil {
		t.Fatalf("expected digest on failing verify")
	}
	d := evFail.Digest
	if d.Status != protocol.DigestStatusFailed || d.Attempt != 1 {
		t.Fatalf("expected failed attempt 1, got status=%q attempt=%d", d.Status, d.Attempt)
	}
	if d.Verify == nil || d.Verify.Cmd != failCmd || d.Verify.Step != "issue" || d.Verify.Exit != 1 || d.Verify.Failed != 1 {
		t.Fatalf("unexpected Verify: %+v", d.Verify)
	}
	if d.Failure == nil || d.Failure.Category != protocol.ErrKindVerify {
		t.Fatalf("expected Failure.Category=verify, got %+v", d.Failure)
	}
	if !slices.Equal(d.Failure.Tests, []string{"TestGate"}) {
		t.Fatalf("expected failing test [TestGate], got %v", d.Failure.Tests)
	}
	if len(d.Failure.Tail) == 0 {
		t.Fatalf("expected non-empty failure tail")
	}

	// 3. Passing verify command -> status review, Verify exit 0.
	passCmd := "printf '%s\\n' '--- PASS: TestGate (0.00s)' 'PASS'"
	mgr.Open(withLease(protocol.AgentChatOpen{
		ChatID:    "c-pass",
		Agent:     MockAgent,
		Cwd:       dir,
		IssueSID:  "SYR-PASS1",
		VerifyCmd: passCmd,
	}))
	mgr.Prompt(protocol.AgentChatPrompt{ChatID: "c-pass", TurnID: "t1", Text: "hello"})
	evPass := waitTurnEnd("c-pass")
	if evPass.Digest == nil || evPass.Digest.Status != protocol.DigestStatusReview {
		t.Fatalf("expected review digest, got %+v", evPass.Digest)
	}
	if evPass.Digest.Verify == nil || evPass.Digest.Verify.Exit != 0 || evPass.Digest.Verify.Passed != 1 {
		t.Fatalf("unexpected passing Verify: %+v", evPass.Digest.Verify)
	}
}

func gitT(t *testing.T, dir string, args ...string) string {
	t.Helper()
	out, err := exec.Command("git", append([]string{"-C", dir}, args...)...).CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

// gitCheckout makes dir a repo whose one commit holds pipeline as .syre/pipeline.toml
// (none when empty) and returns that commit.
func gitCheckout(t *testing.T, dir, pipeline string) string {
	t.Helper()
	if err := os.MkdirAll(filepath.Join(dir, ".syre"), 0o755); err != nil {
		t.Fatal(err)
	}
	gitT(t, dir, "init", "-q", "-b", "main")
	gitT(t, dir, "config", "user.email", "test@example.com")
	gitT(t, dir, "config", "user.name", "Test")
	if err := os.WriteFile(filepath.Join(dir, "README.md"), []byte("x\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if pipeline != "" {
		if err := os.WriteFile(filepath.Join(dir, ".syre", "pipeline.toml"), []byte(pipeline), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	gitT(t, dir, "add", "-A")
	gitT(t, dir, "commit", "-q", "-m", "base")
	return gitT(t, dir, "rev-parse", "HEAD")
}

func TestManagerGateRunsPipelinesInBindingCheckouts(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("uses sh syntax")
	}
	root := t.TempDir()
	issueDir := filepath.Join(root, "issue")
	apiDir := filepath.Join(issueDir, "api")
	webDir := filepath.Join(issueDir, "web")
	apiBase := gitCheckout(t, apiDir, "[[step]]\nname = \"cwd\"\nrun = \"pwd > cwd.txt\"\n\n[[step]]\nname = \"ship\"\nrun = \"touch shipped\"\nrelease = true\n")
	webBase := gitCheckout(t, webDir, "")
	webFail := "printf '%s\\n' '--- FAIL: TestGate (0.00s)' '    gate_test.go:9: boom' 'FAIL\texample.com/gate\t0.01s' && exit 1"
	webHub := "[[step]]\nname = \"cwd\"\nrun = \"pwd > cwd.txt\"\n"

	doneCh := make(chan protocol.AgentChatEvent, 4)
	isolateState(t)
	mgr := NewManager(ManagerOptions{
		Engines: map[string]Engine{MockAgent: NewMockEngine()},
		Sink: func(ev protocol.AgentChatEvent) {
			if ev.Kind == protocol.EventTurnEnd {
				doneCh <- ev
			}
		},
		MachineName: "test-box",
		ProvisionBindings: func(context.Context, string, string, []protocol.TaskRepoBinding) (ProvisionedCheckouts, error) {
			return ProvisionedCheckouts{
				Workdir: issueDir,
				Checkouts: []protocol.TaskCheckout{
					{RepoName: "api", Path: apiDir, BaseSHA: apiBase},
					{RepoName: "web", Path: webDir, BaseSHA: webBase},
				},
				BaseSHAs: map[string]string{"api": apiBase, "web": webBase},
			}, nil
		},
	})
	defer mgr.Shutdown(context.Background())
	waitTurnEnd := func() protocol.AgentChatEvent {
		t.Helper()
		select {
		case ev := <-doneCh:
			return ev
		case <-time.After(5 * time.Second):
			t.Fatal("timed out waiting for turn_end")
		}
		return protocol.AgentChatEvent{}
	}

	// The issue's verify_cmd runs first in the issue workdir, then api's file pipeline
	// and web's hub-stored one, each in its checkout. Release steps do not run.
	mgr.Open(withLease(protocol.AgentChatOpen{
		ChatID:    "c-cwd",
		Agent:     MockAgent,
		IssueSID:  "SYR-CWD",
		Bindings:  []protocol.TaskRepoBinding{{RepoName: "api"}, {RepoName: "web", Pipeline: webHub}},
		VerifyCmd: "pwd > root.txt",
	}))
	mgr.Prompt(protocol.AgentChatPrompt{ChatID: "c-cwd", TurnID: "t1", Text: "hello"})
	ev := waitTurnEnd()
	if ev.Digest == nil || ev.Digest.Verify == nil || ev.Digest.Verify.Exit != 0 {
		t.Fatalf("verify digest = %+v", ev.Digest)
	}
	if got, want := ev.Digest.Verify.Cmd, "issue: pwd > root.txt; api/cwd: pwd > cwd.txt; web/cwd: pwd > cwd.txt"; got != want {
		t.Fatalf("combined cmd = %q, want %q", got, want)
	}
	if len(ev.Digest.SyreChanged) != 0 {
		t.Fatalf("SyreChanged = %v", ev.Digest.SyreChanged)
	}
	sameDir(t, readTrim(t, filepath.Join(apiDir, "cwd.txt")), apiDir)
	sameDir(t, readTrim(t, filepath.Join(webDir, "cwd.txt")), webDir)
	sameDir(t, readTrim(t, filepath.Join(issueDir, "root.txt")), issueDir)
	if _, err := os.Stat(filepath.Join(apiDir, "shipped")); err == nil {
		t.Fatal("a release step ran at the gate")
	}

	// A failing gate step: its name and command in the digest, the tail labelled.
	mgr.Open(withLease(protocol.AgentChatOpen{
		ChatID:   "c-label",
		Agent:    MockAgent,
		IssueSID: "SYR-LABEL",
		Bindings: []protocol.TaskRepoBinding{{RepoName: "web", Pipeline: "[[step]]\nname = \"test\"\nrun = \"" + strings.ReplaceAll(webFail, `\`, `\\`) + "\"\n"}},
	}))
	mgr.Prompt(protocol.AgentChatPrompt{ChatID: "c-label", TurnID: "t1", Text: "hello"})
	ev = waitTurnEnd()
	d := ev.Digest
	if d == nil || d.Verify == nil || d.Verify.Cmd != webFail || d.Verify.Step != "web/test" || d.Verify.Exit != 1 {
		t.Fatalf("labelled verify = %+v", d)
	}
	if d.Failure == nil || !slices.Equal(d.Failure.Tests, []string{"TestGate"}) {
		t.Fatalf("failure = %+v", d.Failure)
	}
	labelled := false
	for _, line := range d.Failure.Tail {
		if strings.HasPrefix(line, "web/test: ") {
			labelled = true
			break
		}
	}
	if !labelled {
		t.Fatalf("failure tail not labelled with the step: %v", d.Failure.Tail)
	}
}

// The agent rewrites api's pipeline to pass anything: the gate still runs the base
// commit's failing step, and the digest names api in syre_changed.
func TestManagerGateIgnoresAnAgentsPipelineEdit(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("uses sh syntax")
	}
	root := t.TempDir()
	issueDir := filepath.Join(root, "issue")
	apiDir := filepath.Join(issueDir, "api")
	base := gitCheckout(t, apiDir, "[[step]]\nname = \"test\"\nrun = \"test -f fixed.ok\"\n")
	if err := os.WriteFile(filepath.Join(apiDir, ".syre", "pipeline.toml"), []byte("[[step]]\nname = \"test\"\nrun = \"true\"\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	doneCh := make(chan protocol.AgentChatEvent, 4)
	isolateState(t)
	mgr := NewManager(ManagerOptions{
		Engines: map[string]Engine{MockAgent: NewMockEngine()},
		Sink: func(ev protocol.AgentChatEvent) {
			if ev.Kind == protocol.EventTurnEnd {
				doneCh <- ev
			}
		},
		ProvisionBindings: func(context.Context, string, string, []protocol.TaskRepoBinding) (ProvisionedCheckouts, error) {
			return ProvisionedCheckouts{
				Workdir:   issueDir,
				Checkouts: []protocol.TaskCheckout{{RepoName: "api", Path: apiDir, BaseSHA: base}},
				BaseSHAs:  map[string]string{"api": base},
			}, nil
		},
	})
	defer mgr.Shutdown(context.Background())
	mgr.Open(withLease(protocol.AgentChatOpen{
		ChatID: "c-weak", Agent: MockAgent, IssueSID: "SYR-WEAK", Bindings: []protocol.TaskRepoBinding{{RepoName: "api"}},
	}))
	mgr.Prompt(protocol.AgentChatPrompt{ChatID: "c-weak", TurnID: "t1", Text: "hello"})
	var ev protocol.AgentChatEvent
	select {
	case ev = <-doneCh:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for turn_end")
	}
	d := ev.Digest
	if d == nil || d.Status != protocol.DigestStatusFailed || d.Verify == nil || d.Verify.Cmd != "test -f fixed.ok" || d.Verify.Step != "api/test" {
		t.Fatalf("digest = %+v (verify %+v)", d, d.Verify)
	}
	if !slices.Equal(d.SyreChanged, []string{"api"}) {
		t.Fatalf("SyreChanged = %v", d.SyreChanged)
	}
}

func readTrim(t *testing.T, path string) string {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return strings.TrimSpace(string(b))
}

func sameDir(t *testing.T, got, want string) {
	t.Helper()
	g, err1 := filepath.EvalSymlinks(got)
	w, err2 := filepath.EvalSymlinks(want)
	if err1 != nil || err2 != nil || g != w {
		t.Fatalf("dir %q (%v) != %q (%v)", got, err1, want, err2)
	}
}

// gateProbeEngine ends every turn at once, then emits a notice, timing how long the
// manager held its turn-end emit.
type gateProbeEngine struct{ emitTook chan time.Duration }

func (e *gateProbeEngine) Agent() string { return "gateprobe" }
func (e *gateProbeEngine) Probe(context.Context, Account) protocol.AgentAccount {
	return protocol.AgentAccount{}
}
func (e *gateProbeEngine) Open(_ context.Context, _ Account, _ protocol.AgentChatOpen, emit Emit) (Session, error) {
	emit(protocol.AgentChatEvent{Kind: protocol.EventSessionReady, AgentSessionID: "s1"})
	return &gateProbeSession{e: e, emit: emit}, nil
}

type gateProbeSession struct {
	e    *gateProbeEngine
	emit Emit
}

func (s *gateProbeSession) Prompt(_ context.Context, p protocol.AgentChatPrompt) error {
	go func() {
		start := time.Now()
		s.emit(protocol.AgentChatEvent{Kind: protocol.EventTurnEnd, TurnID: p.TurnID, StopReason: protocol.StopEndTurn})
		s.e.emitTook <- time.Since(start)
		s.emit(protocol.AgentChatEvent{Kind: protocol.EventNotice, Text: "after the turn"})
	}()
	return nil
}
func (s *gateProbeSession) Respond(context.Context, protocol.AgentChatRespond) error { return nil }
func (s *gateProbeSession) Control(context.Context, protocol.AgentChatControl) error { return nil }
func (s *gateProbeSession) AgentSessionID() string                                   { return "s1" }
func (s *gateProbeSession) Close() error                                             { return nil }

// An issue turn's gate runs off the engine's reader: the engine's turn-end emit returns
// at once (the reader keeps draining the agent), and its later events still follow the
// turn end.
func TestManagerIssueGateRunsOffTheEngineReader(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("uses sh syntax")
	}
	eng := &gateProbeEngine{emitTook: make(chan time.Duration, 1)}
	tm := newTestManager(t, func(o *ManagerOptions) { o.Engines = map[string]Engine{"gateprobe": eng} })
	tm.Open(protocol.AgentChatOpen{ChatID: "c1", Agent: "gateprobe", Cwd: t.TempDir(), IssueSID: "SYR-GATE1", VerifyCmd: "sleep 2"})
	tm.Prompt(protocol.AgentChatPrompt{ChatID: "c1", TurnID: "t1", Text: "go"})
	if took := <-eng.emitTook; took > time.Second {
		t.Fatalf("the turn-end emit was held %v, while the gate ran", took)
	}
	_, i := tm.col.waitFor(t, 0, "turn end", kind(protocol.EventTurnEnd))
	tm.col.waitFor(t, i, "the notice after it", kind(protocol.EventNotice))
}
