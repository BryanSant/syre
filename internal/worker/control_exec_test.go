package worker

import (
	"runtime"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/BryanSant/syre/internal/protocol"
)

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

func (e *execEvents) wait(t *testing.T, n int) []protocol.ExecEventPayload {
	t.Helper()
	deadline := time.Now().Add(20 * time.Second)
	for {
		e.mu.Lock()
		got := append([]protocol.ExecEventPayload(nil), e.evs...)
		e.mu.Unlock()
		if len(got) >= n {
			return got
		}
		if time.Now().After(deadline) {
			t.Fatalf("got %d exec events, want %d", len(got), n)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func TestExecRunReturnsTheResultOfACommandThatEndsWithinTheWait(t *testing.T) {
	var s execSupervisor
	var evs execEvents
	res := s.Run(protocol.ExecRunPayload{ExecID: "x1", Command: "echo hello", TimeoutSeconds: 30, WaitSeconds: 20}, evs.emit)
	if res.Status != protocol.ExecStatusCompleted || res.ExitCode == nil || *res.ExitCode != 0 || !strings.Contains(res.Stdout, "hello") {
		t.Fatalf("result = %+v", res)
	}
	// Answered with its result: no event repeats it.
	time.Sleep(100 * time.Millisecond)
	if len(evs.evs) != 0 {
		t.Fatalf("events for a command answered inline: %+v", evs.evs)
	}
	// Kept for exec.status.
	if st := s.Status(protocol.ExecControlPayload{ExecID: "x1"}); st.Status != protocol.ExecStatusCompleted {
		t.Fatalf("status = %+v", st)
	}
	fail := s.Run(protocol.ExecRunPayload{ExecID: "x2", Command: "exit 3", TimeoutSeconds: 30, WaitSeconds: 20}, evs.emit)
	if fail.Status != protocol.ExecStatusFailed || fail.ExitCode == nil || *fail.ExitCode != 3 {
		t.Fatalf("failed result = %+v", fail)
	}
}

func TestExecRunRefusesWhatItMustNotRun(t *testing.T) {
	var s execSupervisor
	for name, req := range map[string]protocol.ExecRunPayload{
		"no limit":      {ExecID: "a", Command: "echo x"},
		"no command":    {ExecID: "b", Command: "  ", TimeoutSeconds: 5},
		"no id":         {Command: "echo x", TimeoutSeconds: 5},
		"limit too big": {ExecID: "c", Command: "echo x", TimeoutSeconds: protocol.ExecMaxTimeoutSeconds + 1},
	} {
		if res := s.Run(req, nil); res.Status != protocol.ExecStatusRejected || res.Error == "" {
			t.Fatalf("%s: result = %+v, want rejected with a reason", name, res)
		}
	}
	if res := s.Run(protocol.ExecRunPayload{ExecID: "d", Command: "echo x", TimeoutSeconds: 5, Shell: "tcsh-nope"}, nil); res.Status != protocol.ExecStatusFailed || !strings.Contains(res.Error, "shell") {
		t.Fatalf("unknown shell: result = %+v", res)
	}
	if res := s.Run(protocol.ExecRunPayload{ExecID: "e", Command: "echo x", TimeoutSeconds: 5, Dir: "/no/such/dir/anywhere"}, nil); res.Status != protocol.ExecStatusFailed || !strings.Contains(res.Error, "dir") {
		t.Fatalf("missing dir: result = %+v", res)
	}
	if st := s.Status(protocol.ExecControlPayload{ExecID: "never"}); st.Status != protocol.ExecStatusUnknown {
		t.Fatalf("status of an unknown command = %+v", st)
	}
}

func TestExecRunKillsAtTheWallClockLimit(t *testing.T) {
	var s execSupervisor
	shell, cmd := execSleep(30)
	started := time.Now()
	res := s.Run(protocol.ExecRunPayload{ExecID: "x1", Shell: shell, Command: cmd, TimeoutSeconds: 1, WaitSeconds: 20}, nil)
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
	var s execSupervisor
	shell, cmd := execSleep(30)
	res := s.Run(protocol.ExecRunPayload{ExecID: "x1", Shell: shell, Command: cmd, TimeoutSeconds: 60, IdleTimeoutSeconds: 1, WaitSeconds: 20}, nil)
	if res.Status != protocol.ExecStatusStalled || !strings.Contains(res.Error, "no output for 1s") {
		t.Fatalf("result = %+v", res)
	}
}

func TestExecRunAnswersRunningAfterTheWaitAndReportsTheEnd(t *testing.T) {
	var s execSupervisor
	var evs execEvents
	shell, cmd := execSleep(2)
	res := s.Run(protocol.ExecRunPayload{ExecID: "x1", Shell: shell, Command: cmd, TimeoutSeconds: 60, WaitSeconds: 0, OriginChatID: "chat-1"}, evs.emit)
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
	// A check interval's "second" is a millisecond here: a check-in every 300ms.
	s := execSupervisor{second: time.Millisecond}
	var evs execEvents
	shell, cmd := execSleep(30)
	// No wall-clock limit at all: allowed with check-ins, refused without.
	if res := s.Run(protocol.ExecRunPayload{ExecID: "n1", Shell: shell, Command: cmd}, evs.emit); res.Status != protocol.ExecStatusRejected {
		t.Fatalf("a command with no limit and no check-ins ran: %+v", res)
	}
	res := s.Run(protocol.ExecRunPayload{ExecID: "c1", Shell: shell, Command: cmd, CheckIntervalSeconds: protocol.ExecMinCheckIntervalSeconds, OriginChatID: "chat-1"}, evs.emit)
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

func TestExecCancelAndShutdownKillAndReport(t *testing.T) {
	var s execSupervisor
	var evs execEvents
	shell, cmd := execSleep(30)
	for _, id := range []string{"x1", "x2"} {
		if res := s.Run(protocol.ExecRunPayload{ExecID: id, Shell: shell, Command: cmd, TimeoutSeconds: 60}, evs.emit); res.Status != protocol.ExecStatusRunning {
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
	s.CloseAll()
	// The shutdown is reported; the cancel was answered to its caller and is not.
	got := evs.wait(t, 1)
	if len(got) != 1 || got[0].ExecID != "x2" || got[0].Status != protocol.ExecStatusCanceled || !strings.Contains(got[0].Error, "syred stopped") {
		t.Fatalf("events = %+v", got)
	}
}

func TestExecOutputTailIsBoundedAndSaysWhenCut(t *testing.T) {
	w := newExecOutput()
	for i := 0; i < 200; i++ {
		_, _ = w.Write([]byte("line of output number " + itoa(i%100) + "\n"))
	}
	text, cut := w.tail(256)
	if len(text) > 256 || !cut || !strings.HasPrefix(text, "line of output") {
		t.Fatalf("tail = %q (cut %v)", text, cut)
	}
	if all, cut := w.tail(protocol.ExecMaxOutputBytes); cut || !strings.HasSuffix(all, "number 99\n") {
		t.Fatalf("whole output reported cut %v", cut)
	}
}

func TestExecPruneForgetsOldEndedCommands(t *testing.T) {
	var s execSupervisor
	s.Run(protocol.ExecRunPayload{ExecID: "old", Command: "echo x", TimeoutSeconds: 30, WaitSeconds: 20}, nil)
	s.mu.Lock()
	s.runs["old"].endedAt = time.Now().Add(-2 * execKeepFor)
	s.pruneLocked(time.Now())
	_, kept := s.runs["old"]
	s.mu.Unlock()
	if kept {
		t.Fatal("a command that ended two hours ago is still kept")
	}
}
