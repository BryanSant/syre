package worker

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/BryanSant/syre/internal/executil"
	"github.com/BryanSant/syre/internal/protocol"
)

// execHostHelperEnv makes the test binary host the fleet command of the directory it
// names (TestMain), as `syred exec-host --dir` does.
const execHostHelperEnv = "SYRE_TEST_EXEC_HOST"

// execSleep is a command that prints "start", then sleeps secs seconds.
func execSleep(secs int) (shell, command string) {
	if runtime.GOOS == "windows" {
		return "pwsh", "Write-Output start; Start-Sleep -Seconds " + itoa(secs)
	}
	return "sh", "echo start; sleep " + itoa(secs)
}

func itoa(n int) string { return strconv.Itoa(n) }

type execEvents struct {
	mu  sync.Mutex
	evs []protocol.ExecEventPayload
}

func (e *execEvents) emit(ev protocol.ExecEventPayload) {
	e.mu.Lock()
	e.evs = append(e.evs, ev)
	e.mu.Unlock()
}

func (e *execEvents) all() []protocol.ExecEventPayload {
	e.mu.Lock()
	defer e.mu.Unlock()
	return append([]protocol.ExecEventPayload(nil), e.evs...)
}

func (e *execEvents) wait(t *testing.T, n int) []protocol.ExecEventPayload {
	t.Helper()
	deadline := time.Now().Add(30 * time.Second)
	for {
		got := e.all()
		if len(got) >= n {
			return got
		}
		if time.Now().After(deadline) {
			t.Fatalf("got %d exec events, want %d", len(got), n)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// ends are the events that report an end (not the check-ins).
func (e *execEvents) ends() []protocol.ExecEventPayload {
	var out []protocol.ExecEventPayload
	for _, ev := range e.all() {
		if ev.Status.Ended() {
			out = append(out, ev)
		}
	}
	return out
}

// execSyred is a supervisor over dir, as a syred that starts there has one: it adopts
// what it finds. Its hosts are this test binary. When the test ends, the commands still
// running are canceled.
func execSyred(t *testing.T, dir string, evs *execEvents) *execSupervisor {
	t.Helper()
	var emit func(protocol.ExecEventPayload)
	if evs != nil {
		emit = evs.emit
	}
	s := newExecSupervisor(dir, emit, nil)
	s.host = func(runDir string) (*exec.Cmd, error) {
		exe, err := os.Executable()
		if err != nil {
			return nil, err
		}
		cmd := exec.Command(exe)
		cmd.Env = append(os.Environ(), execHostHelperEnv+"="+runDir)
		return cmd, nil
	}
	t.Cleanup(func() {
		select {
		case <-s.stopped:
			return // a syred the test stopped: its commands are a later one's
		default:
		}
		s.mu.Lock()
		var ids []string
		for id, r := range s.runs {
			r.mu.Lock()
			if !r.ended {
				ids = append(ids, id)
			}
			r.mu.Unlock()
		}
		s.mu.Unlock()
		for _, id := range ids {
			s.Cancel(protocol.ExecControlPayload{ExecID: id})
		}
		s.StopWatching()
	})
	s.Adopt()
	return s
}

// execWaitState waits, with no supervisor's help, for the host's record of dir/id to
// satisfy ok.
func execWaitState(t *testing.T, dir, id string, ok func(execState) bool) execState {
	t.Helper()
	deadline := time.Now().Add(30 * time.Second)
	for {
		st, have := readExecState(filepath.Join(dir, id))
		if have && ok(st) {
			return st
		}
		if time.Now().After(deadline) {
			t.Fatalf("the record of %s is %+v (read %v)", id, st, have)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func execEnded(st execState) bool { return st.Status.Ended() }

// execWaitStarted waits until the command of dir/id has written its first line, and
// returns its host's record.
func execWaitStarted(t *testing.T, dir, id string) execState {
	t.Helper()
	st := execWaitState(t, dir, id, func(st execState) bool { return st.ChildPID > 0 })
	for deadline := time.Now().Add(30 * time.Second); ; time.Sleep(20 * time.Millisecond) {
		if out, _ := readExecTail(filepath.Join(dir, id, execStdoutFile), 256); strings.Contains(out, "start") {
			return st
		}
		if time.Now().After(deadline) {
			t.Fatalf("%s wrote nothing", id)
		}
	}
}

func execWaitGone(t *testing.T, what string, pid int) {
	t.Helper()
	for deadline := time.Now().Add(15 * time.Second); executil.ProcessAlive(pid); {
		if time.Now().After(deadline) {
			t.Fatalf("%s (pid %d) still runs", what, pid)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func TestExecRunReturnsTheResultOfACommandThatEndsWithinTheWait(t *testing.T) {
	var evs execEvents
	dir := t.TempDir()
	s := execSyred(t, dir, &evs)
	res := s.Run(protocol.ExecRunPayload{ExecID: "x1", Command: "echo hello", TimeoutSeconds: 30, WaitSeconds: 20})
	if res.Status != protocol.ExecStatusCompleted || res.ExitCode == nil || *res.ExitCode != 0 || !strings.Contains(res.Stdout, "hello") {
		t.Fatalf("result = %+v", res)
	}
	// Answered with its result: no event repeats it, now or after a restart.
	time.Sleep(100 * time.Millisecond)
	if got := evs.all(); len(got) != 0 {
		t.Fatalf("events for a command answered inline: %+v", got)
	}
	// Kept for exec.status.
	if st := s.Status(protocol.ExecControlPayload{ExecID: "x1"}); st.Status != protocol.ExecStatusCompleted {
		t.Fatalf("status = %+v", st)
	}
	fail := s.Run(protocol.ExecRunPayload{ExecID: "x2", Command: "exit 3", TimeoutSeconds: 30, WaitSeconds: 20})
	if fail.Status != protocol.ExecStatusFailed || fail.ExitCode == nil || *fail.ExitCode != 3 {
		t.Fatalf("failed result = %+v", fail)
	}
	if dup := s.Run(protocol.ExecRunPayload{ExecID: "x1", Command: "echo again", TimeoutSeconds: 30, WaitSeconds: 20}); dup.Status != protocol.ExecStatusRejected {
		t.Fatalf("a second command with the id of the first = %+v", dup)
	}
	s.StopWatching()
	var later execEvents
	next := execSyred(t, dir, &later)
	if st := next.Status(protocol.ExecControlPayload{ExecID: "x1"}); st.Status != protocol.ExecStatusCompleted || !strings.Contains(st.Stdout, "hello") {
		t.Fatalf("status after a restart = %+v", st)
	}
	if got := later.all(); len(got) != 0 {
		t.Fatalf("a restarted syred reported commands that were answered inline: %+v", got)
	}
}

func TestExecRunRefusesWhatItMustNotRun(t *testing.T) {
	dir := t.TempDir()
	s := execSyred(t, dir, nil)
	for name, req := range map[string]protocol.ExecRunPayload{
		"no limit":      {ExecID: "a", Command: "echo x"},
		"no command":    {ExecID: "b", Command: "  ", TimeoutSeconds: 5},
		"no id":         {Command: "echo x", TimeoutSeconds: 5},
		"a path as id":  {ExecID: "../c", Command: "echo x", TimeoutSeconds: 5},
		"limit too big": {ExecID: "c", Command: "echo x", TimeoutSeconds: protocol.ExecMaxTimeoutSeconds + 1},
	} {
		if res := s.Run(req); res.Status != protocol.ExecStatusRejected || res.Error == "" {
			t.Fatalf("%s: result = %+v, want rejected with a reason", name, res)
		}
	}
	if res := s.Run(protocol.ExecRunPayload{ExecID: "d", Command: "echo x", TimeoutSeconds: 5, Shell: "tcsh-nope"}); res.Status != protocol.ExecStatusFailed || !strings.Contains(res.Error, "shell") {
		t.Fatalf("unknown shell: result = %+v", res)
	}
	if res := s.Run(protocol.ExecRunPayload{ExecID: "e", Command: "echo x", TimeoutSeconds: 5, Dir: "/no/such/dir/anywhere"}); res.Status != protocol.ExecStatusFailed || !strings.Contains(res.Error, "dir") {
		t.Fatalf("missing dir: result = %+v", res)
	}
	if st := s.Status(protocol.ExecControlPayload{ExecID: "never"}); st.Status != protocol.ExecStatusUnknown {
		t.Fatalf("status of an unknown command = %+v", st)
	}
	// What never ran leaves no directory behind.
	if left, _ := os.ReadDir(dir); len(left) != 0 {
		t.Fatalf("refused commands left %d directories", len(left))
	}
}

func TestExecRunKillsAtTheWallClockLimit(t *testing.T) {
	s := execSyred(t, t.TempDir(), nil)
	shell, cmd := execSleep(30)
	started := time.Now()
	res := s.Run(protocol.ExecRunPayload{ExecID: "x1", Shell: shell, Command: cmd, TimeoutSeconds: 1, WaitSeconds: 20})
	if res.Status != protocol.ExecStatusTimedOut || !strings.Contains(res.Error, "1s limit") {
		t.Fatalf("result = %+v", res)
	}
	if took := time.Since(started); took > 15*time.Second {
		t.Fatalf("the kill took %s", took)
	}
	if !strings.Contains(res.Stdout, "start") {
		t.Fatalf("output before the kill is lost: %+v", res)
	}
}

func TestExecRunKillsACommandThatGoesQuiet(t *testing.T) {
	s := execSyred(t, t.TempDir(), nil)
	shell, cmd := execSleep(30)
	res := s.Run(protocol.ExecRunPayload{ExecID: "x1", Shell: shell, Command: cmd, TimeoutSeconds: 60, IdleTimeoutSeconds: 1, WaitSeconds: 20})
	if res.Status != protocol.ExecStatusStalled || !strings.Contains(res.Error, "no output for 1s") {
		t.Fatalf("result = %+v", res)
	}
}

func TestExecRunAnswersRunningAfterTheWaitAndReportsTheEnd(t *testing.T) {
	var evs execEvents
	s := execSyred(t, t.TempDir(), &evs)
	shell, cmd := execSleep(2)
	res := s.Run(protocol.ExecRunPayload{ExecID: "x1", Shell: shell, Command: cmd, TimeoutSeconds: 60, WaitSeconds: 0, OriginChatID: "chat-1"})
	if res.Status != protocol.ExecStatusRunning {
		t.Fatalf("result = %+v, want running", res)
	}
	got := evs.wait(t, 1)
	ev := got[0]
	if ev.ExecID != "x1" || ev.OriginChatID != "chat-1" || ev.Status != protocol.ExecStatusCompleted || ev.ExitCode == nil || *ev.ExitCode != 0 {
		t.Fatalf("event = %+v", ev)
	}
	if !strings.Contains(ev.OutputTail, "start") || ev.Command == "" || ev.EndedAt.IsZero() {
		t.Fatalf("event lacks what the pulse needs: %+v", ev)
	}
}

func TestExecCheckinsReportARunningCommandAndKillNothing(t *testing.T) {
	var evs execEvents
	s := execSyred(t, t.TempDir(), &evs)
	// A check interval's "second" is a millisecond here: a check-in every 300ms.
	s.second = time.Millisecond
	shell, cmd := execSleep(30)
	// No wall-clock limit at all: allowed with check-ins, refused without.
	if res := s.Run(protocol.ExecRunPayload{ExecID: "n1", Shell: shell, Command: cmd}); res.Status != protocol.ExecStatusRejected {
		t.Fatalf("a command with no limit and no check-ins ran: %+v", res)
	}
	res := s.Run(protocol.ExecRunPayload{ExecID: "c1", Shell: shell, Command: cmd, CheckIntervalSeconds: protocol.ExecMinCheckIntervalSeconds, OriginChatID: "chat-1"})
	if res.Status != protocol.ExecStatusRunning {
		t.Fatalf("result = %+v", res)
	}
	got := evs.wait(t, 2)
	for _, ev := range got[:2] {
		if ev.ExecID != "c1" || ev.Status != protocol.ExecStatusRunning || ev.OriginChatID != "chat-1" || ev.DurationMS <= 0 || !ev.EndedAt.IsZero() {
			t.Fatalf("check-in = %+v", ev)
		}
	}
	// Nobody answered the check-ins, and the command is still running.
	if st := s.Status(protocol.ExecControlPayload{ExecID: "c1"}); st.Status != protocol.ExecStatusRunning {
		t.Fatalf("after unanswered check-ins the command is %s", st.Status)
	}
	if res := s.Cancel(protocol.ExecControlPayload{ExecID: "c1"}); res.Status != protocol.ExecStatusCanceled {
		t.Fatalf("cancel = %+v", res)
	}
}

func TestExecStatusSaysHowLongACommandHasBeenQuiet(t *testing.T) {
	dir := t.TempDir()
	s := execSyred(t, dir, nil)
	shell, quiet := execSleep(30)
	chatty := "echo start; for i in 1 2 3 4 5 6 7 8 9 10 11 12 13 14 15 16 17 18 19 20; do echo tick; sleep 0.25; done"
	if runtime.GOOS == "windows" {
		chatty = "Write-Output start; 1..20 | ForEach-Object { Write-Output tick; Start-Sleep -Milliseconds 250 }"
	}
	for id, cmd := range map[string]string{"quiet": quiet, "chatty": chatty} {
		if res := s.Run(protocol.ExecRunPayload{ExecID: id, Shell: shell, Command: cmd, TimeoutSeconds: 60}); res.Status != protocol.ExecStatusRunning {
			t.Fatalf("%s: result = %+v", id, res)
		}
	}
	execWaitStarted(t, dir, "quiet")
	execWaitStarted(t, dir, "chatty")
	time.Sleep(2500 * time.Millisecond)
	q, c := s.Status(protocol.ExecControlPayload{ExecID: "quiet"}), s.Status(protocol.ExecControlPayload{ExecID: "chatty"})
	if q.Status != protocol.ExecStatusRunning || q.IdleSeconds < 2 {
		t.Fatalf("a command quiet for 2.5s: %+v", q)
	}
	if c.Status != protocol.ExecStatusRunning || c.IdleSeconds != 0 || !strings.Contains(c.Stdout, "tick") {
		t.Fatalf("a command that writes four times a second: %+v", c)
	}
}

func TestExecCancelKillsAndSyredStoppingDoesNot(t *testing.T) {
	var evs execEvents
	dir := t.TempDir()
	s := execSyred(t, dir, &evs)
	shell, cmd := execSleep(30)
	for _, id := range []string{"x1", "x2"} {
		if res := s.Run(protocol.ExecRunPayload{ExecID: id, Shell: shell, Command: cmd, TimeoutSeconds: 60}); res.Status != protocol.ExecStatusRunning {
			t.Fatalf("%s: result = %+v", id, res)
		}
	}
	if res := s.Cancel(protocol.ExecControlPayload{ExecID: "x1"}); res.Status != protocol.ExecStatusCanceled {
		t.Fatalf("cancel = %+v", res)
	}
	// Canceling again returns how it ended.
	if res := s.Cancel(protocol.ExecControlPayload{ExecID: "x1"}); res.Status != protocol.ExecStatusCanceled {
		t.Fatalf("second cancel = %+v", res)
	}
	x2 := execWaitState(t, dir, "x2", func(st execState) bool { return st.ChildPID > 0 })
	s.StopWatching()
	time.Sleep(time.Second)
	// syred stopping kills nothing and reports nothing; the cancel was answered to its
	// caller and is not reported either.
	if st, _ := readExecState(filepath.Join(dir, "x2")); st.Status != protocol.ExecStatusRunning || !executil.ProcessAlive(x2.ChildPID) || !execHostAlive(filepath.Join(dir, "x2")) {
		t.Fatalf("after syred stopped, x2 is %+v (command alive %v)", st, executil.ProcessAlive(x2.ChildPID))
	}
	if got := evs.all(); len(got) != 0 {
		t.Fatalf("events = %+v", got)
	}
	// The command syred left running is the next syred's to cancel.
	next := execSyred(t, dir, &evs)
	if res := next.Cancel(protocol.ExecControlPayload{ExecID: "x2"}); res.Status != protocol.ExecStatusCanceled {
		t.Fatalf("cancel by the next syred = %+v", res)
	}
	execWaitGone(t, "the canceled command", x2.ChildPID)
}

func TestExecCommandSurvivesASyredRestart(t *testing.T) {
	dir := t.TempDir()
	var evsA, evsB execEvents
	a := execSyred(t, dir, &evsA)
	a.second = time.Millisecond
	shell, cmd := execSleep(60)
	res := a.Run(protocol.ExecRunPayload{ExecID: "x1", Shell: shell, Command: cmd, CheckIntervalSeconds: protocol.ExecMinCheckIntervalSeconds, OriginChatID: "chat-1"})
	if res.Status != protocol.ExecStatusRunning {
		t.Fatalf("result = %+v", res)
	}
	before := execWaitStarted(t, dir, "x1")
	// syred A stops. Nothing is killed.
	a.StopWatching()
	time.Sleep(500 * time.Millisecond)
	if !executil.ProcessAlive(before.HolderPID) || !executil.ProcessAlive(before.ChildPID) {
		t.Fatal("the command or its host died with syred")
	}

	// syred B starts over the same state and adopts the command.
	b := newExecSupervisor(dir, evsB.emit, nil)
	b.second = time.Millisecond
	t.Cleanup(func() {
		b.Cancel(protocol.ExecControlPayload{ExecID: "x1"})
		b.StopWatching()
	})
	b.Adopt()
	st := b.Status(protocol.ExecControlPayload{ExecID: "x1"})
	if st.Status != protocol.ExecStatusRunning || !strings.Contains(st.Stdout, "start") || st.DurationMS < 500 {
		t.Fatalf("status from the next syred = %+v", st)
	}
	// It counts against the machine's limit, and its id stays taken.
	b.mu.Lock()
	running := b.runningLocked()
	b.mu.Unlock()
	if running != 1 {
		t.Fatalf("the next syred counts %d running commands, want 1", running)
	}
	if dup := b.Run(protocol.ExecRunPayload{ExecID: "x1", Command: "echo x", TimeoutSeconds: 5}); dup.Status != protocol.ExecStatusRejected {
		t.Fatalf("a new command with an adopted one's id = %+v", dup)
	}
	// Check-ins go on, to the chat that ran it.
	for _, ev := range evsB.wait(t, 2)[:2] {
		if ev.ExecID != "x1" || ev.Status != protocol.ExecStatusRunning || ev.OriginChatID != "chat-1" || ev.DurationMS < 500 {
			t.Fatalf("check-in from the next syred = %+v", ev)
		}
	}
	if res := b.Cancel(protocol.ExecControlPayload{ExecID: "x1"}); res.Status != protocol.ExecStatusCanceled {
		t.Fatalf("cancel by the next syred = %+v", res)
	}
	execWaitGone(t, "the canceled command", before.ChildPID)
	execWaitGone(t, "the canceled command's host", before.HolderPID)
	if ends := append(evsA.ends(), evsB.ends()...); len(ends) != 0 {
		t.Fatalf("a cancel answered to its caller was reported too: %+v", ends)
	}
}

func TestExecEndIsReportedOnceAcrossSyredRestarts(t *testing.T) {
	dir := t.TempDir()
	var evs execEvents
	a := execSyred(t, dir, &evs)
	shell, cmd := execSleep(3)
	if res := a.Run(protocol.ExecRunPayload{ExecID: "x1", Shell: shell, Command: cmd, TimeoutSeconds: 60, OriginChatID: "chat-1"}); res.Status != protocol.ExecStatusRunning {
		t.Fatalf("result = %+v", res)
	}
	a.StopWatching()
	// The command ends under syred B, which adopted it.
	b := execSyred(t, dir, &evs)
	got := evs.wait(t, 1)
	if got[0].ExecID != "x1" || got[0].Status != protocol.ExecStatusCompleted || got[0].OriginChatID != "chat-1" || !strings.Contains(got[0].OutputTail, "start") {
		t.Fatalf("event = %+v", got[0])
	}
	b.StopWatching()
	// syred C finds it ended and reported: it says nothing, and still answers for it.
	c := execSyred(t, dir, &evs)
	time.Sleep(300 * time.Millisecond)
	if got := evs.all(); len(got) != 1 {
		t.Fatalf("the end was reported %d times: %+v", len(got), got)
	}
	if st := c.Status(protocol.ExecControlPayload{ExecID: "x1"}); st.Status != protocol.ExecStatusCompleted {
		t.Fatalf("status = %+v", st)
	}
}

func TestExecEndWhileNoSyredRunsIsReportedByTheNext(t *testing.T) {
	dir := t.TempDir()
	var evs execEvents
	a := execSyred(t, dir, &evs)
	shell, cmd := execSleep(1)
	// One the hub was told is running, and one syred stopped before it could answer for.
	if res := a.Run(protocol.ExecRunPayload{ExecID: "told", Shell: shell, Command: cmd, TimeoutSeconds: 60, OriginChatID: "chat-1"}); res.Status != protocol.ExecStatusRunning {
		t.Fatalf("result = %+v", res)
	}
	unanswered := make(chan protocol.ExecRunResult, 1)
	go func() {
		unanswered <- a.Run(protocol.ExecRunPayload{ExecID: "waited", Shell: shell, Command: cmd, TimeoutSeconds: 60, WaitSeconds: 30, OriginChatID: "chat-2"})
	}()
	execWaitState(t, dir, "waited", func(st execState) bool { return st.ChildPID > 0 })
	a.StopWatching()
	if res := <-unanswered; res.Status != protocol.ExecStatusRunning {
		t.Fatalf("the command syred stopped under = %+v, want running", res)
	}
	execWaitState(t, dir, "told", execEnded)
	execWaitState(t, dir, "waited", execEnded)
	if got := evs.all(); len(got) != 0 {
		t.Fatalf("a stopped syred reported: %+v", got)
	}

	b := execSyred(t, dir, &evs)
	got := evs.wait(t, 2)
	chats := map[string]string{}
	for _, ev := range got {
		if ev.Status != protocol.ExecStatusCompleted || ev.EndedAt.IsZero() {
			t.Fatalf("event = %+v", ev)
		}
		chats[ev.ExecID] = ev.OriginChatID
	}
	if len(got) != 2 || chats["told"] != "chat-1" || chats["waited"] != "chat-2" {
		t.Fatalf("events = %+v", got)
	}
	b.StopWatching()
	execSyred(t, dir, &evs)
	time.Sleep(200 * time.Millisecond)
	if got := evs.all(); len(got) != 2 {
		t.Fatalf("the ends were reported again: %+v", got)
	}
}

func TestExecLimitsHoldWithNoSyredRunning(t *testing.T) {
	dir := t.TempDir()
	a := execSyred(t, dir, nil)
	shell, cmd := execSleep(60)
	for id, req := range map[string]protocol.ExecRunPayload{
		"limit": {TimeoutSeconds: 2},
		"quiet": {TimeoutSeconds: 120, IdleTimeoutSeconds: 2},
	} {
		req.ExecID, req.Shell, req.Command, req.OriginChatID = id, shell, cmd, "chat-1"
		if res := a.Run(req); res.Status != protocol.ExecStatusRunning {
			t.Fatalf("%s: result = %+v", id, res)
		}
	}
	a.StopWatching()
	limit := execWaitState(t, dir, "limit", execEnded)
	quiet := execWaitState(t, dir, "quiet", execEnded)
	if limit.Status != protocol.ExecStatusTimedOut || quiet.Status != protocol.ExecStatusStalled {
		t.Fatalf("with no syred running: limit ended %s (%s), quiet ended %s (%s)", limit.Status, limit.Error, quiet.Status, quiet.Error)
	}
	execWaitGone(t, "the command killed at its limit", limit.ChildPID)
	execWaitGone(t, "the command killed for its silence", quiet.ChildPID)
	var evs execEvents
	execSyred(t, dir, &evs)
	if got := evs.wait(t, 2); len(got) != 2 {
		t.Fatalf("events = %+v", got)
	}
}

func TestExecDeadHostIsReportedFailed(t *testing.T) {
	dir := t.TempDir()
	a := execSyred(t, dir, nil)
	shell, cmd := execSleep(60)
	if res := a.Run(protocol.ExecRunPayload{ExecID: "x1", Shell: shell, Command: cmd, TimeoutSeconds: 120, OriginChatID: "chat-1"}); res.Status != protocol.ExecStatusRunning {
		t.Fatalf("result = %+v", res)
	}
	st := execWaitStarted(t, dir, "x1")
	a.StopWatching()
	host, err := os.FindProcess(st.HolderPID)
	if err != nil {
		t.Fatal(err)
	}
	if err := host.Kill(); err != nil {
		t.Fatal(err)
	}
	execWaitGone(t, "the killed host", st.HolderPID)

	var evs execEvents
	b := execSyred(t, dir, &evs)
	got := evs.wait(t, 1)
	if got[0].ExecID != "x1" || got[0].Status != protocol.ExecStatusFailed || !strings.Contains(got[0].Error, "host process died") || got[0].OriginChatID != "chat-1" {
		t.Fatalf("event = %+v", got[0])
	}
	// Nothing watches the command's limits any more: it is not left running.
	execWaitGone(t, "the command of the dead host", st.ChildPID)
	if res := b.Status(protocol.ExecControlPayload{ExecID: "x1"}); res.Status != protocol.ExecStatusFailed || !strings.Contains(res.Stdout, "start") {
		t.Fatalf("status = %+v", res)
	}
	b.StopWatching()
	execSyred(t, dir, &evs)
	time.Sleep(200 * time.Millisecond)
	if got := evs.all(); len(got) != 1 {
		t.Fatalf("the dead host was reported %d times", len(got))
	}
}

func TestExecRecordOfAnotherVersionIsKilledAndReportedCanceled(t *testing.T) {
	dir := t.TempDir()
	a := execSyred(t, dir, nil)
	shell, cmd := execSleep(60)
	if res := a.Run(protocol.ExecRunPayload{ExecID: "x1", Shell: shell, Command: cmd, TimeoutSeconds: 120, OriginChatID: "chat-1"}); res.Status != protocol.ExecStatusRunning {
		t.Fatalf("result = %+v", res)
	}
	st := execWaitState(t, dir, "x1", func(st execState) bool { return st.ChildPID > 0 })
	a.StopWatching()
	// The record as another version of Syre writes it: its own fields, and the header.
	other, err := json.Marshal(map[string]any{
		"version": execHostVersion + 1, "holder_pid": st.HolderPID, "child_pid": st.ChildPID, "started_at": st.StartedAt,
		"phase": "going",
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "x1", execStateFile), other, 0o600); err != nil {
		t.Fatal(err)
	}

	var evs execEvents
	b := execSyred(t, dir, &evs)
	got := evs.wait(t, 1)
	if got[0].ExecID != "x1" || got[0].Status != protocol.ExecStatusCanceled || !strings.Contains(got[0].Error, "Syre update") || got[0].OriginChatID != "chat-1" {
		t.Fatalf("event = %+v", got[0])
	}
	execWaitGone(t, "the other version's host", st.HolderPID)
	execWaitGone(t, "the other version's command", st.ChildPID)
	if res := b.Status(protocol.ExecControlPayload{ExecID: "x1"}); res.Status != protocol.ExecStatusCanceled {
		t.Fatalf("status = %+v", res)
	}
	b.StopWatching()
	execSyred(t, dir, &evs)
	time.Sleep(200 * time.Millisecond)
	if got := evs.all(); len(got) != 1 {
		t.Fatalf("reported %d times", len(got))
	}
}

func TestExecKillSparesAProcessThatIsNotTheRecordsOwn(t *testing.T) {
	// This process started long before "now": a record that names its pid with a start
	// of now names another process (the pid was reused).
	killExecProcess(os.Getpid(), time.Now().Add(time.Hour))
}

func TestExecOutputFileIsBoundedAndItsTailSaysWhenCut(t *testing.T) {
	path := filepath.Join(t.TempDir(), execStdoutFile)
	w, err := openExecLog(path)
	if err != nil {
		t.Fatal(err)
	}
	defer w.Close()
	for i := 0; i < 200; i++ {
		_, _ = w.Write([]byte("line of output number " + itoa(i%100) + "\n"))
	}
	text, cut := readExecTail(path, 256)
	if len(text) > 256 || !cut || !strings.HasPrefix(text, "line of output") {
		t.Fatalf("tail = %q (cut %v)", text, cut)
	}
	if all, cut := readExecTail(path, protocol.ExecMaxOutputBytes); cut || !strings.HasSuffix(all, "number 99\n") {
		t.Fatalf("whole output reported cut %v", cut)
	}
	// A command that writes without end does not fill the disk.
	line := []byte(strings.Repeat("x", 99) + "\n")
	for i := 0; i < 3*execLogMax/len(line); i++ {
		_, _ = w.Write(line)
	}
	_, _ = w.Write([]byte("the last line\n"))
	fi, err := os.Stat(path)
	if err != nil || fi.Size() > execLogMax+int64(len(line)) {
		t.Fatalf("the output file is %d bytes (%v), want at most %d", fi.Size(), err, execLogMax)
	}
	if all, cut := readExecTail(path, protocol.ExecMaxOutputBytes); !cut || !strings.HasSuffix(all, "the last line\n") || len(all) > protocol.ExecMaxOutputBytes {
		t.Fatalf("tail of a cut file: %d bytes, cut %v, ends %q", len(all), cut, all[max(len(all)-20, 0):])
	}
}

func TestExecPruneForgetsOldEndedCommands(t *testing.T) {
	dir := t.TempDir()
	s := execSyred(t, dir, nil)
	s.Run(protocol.ExecRunPayload{ExecID: "old", Command: "echo x", TimeoutSeconds: 30, WaitSeconds: 20})
	s.Run(protocol.ExecRunPayload{ExecID: "new", Command: "echo x", TimeoutSeconds: 30, WaitSeconds: 20})
	s.mu.Lock()
	s.runs["old"].state.EndedAt = time.Now().Add(-2 * execKeepFor)
	s.pruneLocked(time.Now())
	_, kept := s.runs["old"]
	_, keptNew := s.runs["new"]
	s.mu.Unlock()
	if kept || !keptNew {
		t.Fatalf("after the prune: the command of two hours ago kept %v, the new one kept %v", kept, keptNew)
	}
	if _, err := os.Stat(filepath.Join(dir, "old")); !os.IsNotExist(err) {
		t.Fatalf("the pruned command's directory is still there (%v)", err)
	}
	if _, err := os.Stat(filepath.Join(dir, "new")); err != nil {
		t.Fatal(err)
	}
}
