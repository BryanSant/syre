package worker

import (
	"context"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/BryanSant/syre/internal/protocol"
)

func sleepCmd(seconds int) string {
	if runtime.GOOS == "windows" {
		// Works in both Git Bash and PowerShell when using sleep/Start-Sleep,
		// so pick the matching syntax based on whether Git Bash is detected.
		sh, _ := execShellCommand("", "")
		if strings.Contains(strings.ToLower(sh), "bash") {
			return "sleep " + itoa(seconds)
		}
		return "Start-Sleep -Seconds " + itoa(seconds)
	}
	return "sleep " + itoa(seconds)
}

func itoa(n int) string {
	if n == 0 {
		return "0"
	}
	var b [20]byte
	i := len(b)
	for n > 0 {
		i--
		b[i] = byte('0' + n%10)
		n /= 10
	}
	return string(b[i:])
}

func TestExecSupervisorRejectsMissingGuard(t *testing.T) {
	var sup execSupervisor
	res := sup.Run(context.Background(), protocol.ExecRunPayload{
		ExecID:  "ex-1",
		Command: "echo hi",
	}, nil)
	if res.Status != protocol.ExecStatusRejected {
		t.Fatalf("status = %q, want %q (err=%q)", res.Status, protocol.ExecStatusRejected, res.Error)
	}
}

func TestExecSupervisorBoundedSyncSuccessAndTimeout(t *testing.T) {
	var sup execSupervisor
	defer sup.CloseAll()

	okRes := sup.Run(context.Background(), protocol.ExecRunPayload{
		ExecID:         "ex-ok",
		Command:        "echo hello-fleet",
		TimeoutSeconds: 10,
	}, nil)
	if okRes.Status != protocol.ExecStatusCompleted {
		t.Fatalf("ok status = %q, err = %q, stderr = %q", okRes.Status, okRes.Error, okRes.StderrTail)
	}
	if !strings.Contains(okRes.StdoutTail, "hello-fleet") {
		t.Fatalf("stdout = %q, want hello-fleet", okRes.StdoutTail)
	}

	toRes := sup.Run(context.Background(), protocol.ExecRunPayload{
		ExecID:         "ex-to",
		Command:        sleepCmd(15),
		TimeoutSeconds: 1,
	}, nil)
	if toRes.Status != protocol.ExecStatusTimedOut {
		t.Fatalf("timeout status = %q, want %q (err=%q)", toRes.Status, protocol.ExecStatusTimedOut, toRes.Error)
	}
}

func TestExecSupervisorLocalWatchdogKillsSilentProcess(t *testing.T) {
	var sup execSupervisor
	defer sup.CloseAll()

	finished := make(chan protocol.ExecEventPayload, 4)
	res := sup.Run(context.Background(), protocol.ExecRunPayload{
		ExecID:               "ex-hung",
		Command:              sleepCmd(20),
		CheckIntervalSeconds: 1,
		MaxSilentIntervals:   1,
		CheckMode:            protocol.ExecCheckLocal,
	}, func(ev protocol.ExecEventPayload) {
		if ev.Kind == protocol.ExecEventFinished {
			finished <- ev
		}
	})
	if res.Status != protocol.ExecStatusRunning {
		t.Fatalf("start status = %q, want running (err=%q)", res.Status, res.Error)
	}

	select {
	case ev := <-finished:
		if ev.Status != protocol.ExecStatusHungKilled {
			t.Fatalf("finished status = %q, want %q (err=%q)", ev.Status, protocol.ExecStatusHungKilled, ev.Error)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("timed out waiting for local watchdog to kill silent process")
	}
}

func TestExecSupervisorOrchestratorCheckinAndDeadmanKill(t *testing.T) {
	var sup execSupervisor
	defer sup.CloseAll()

	var mu sync.Mutex
	var checkins int
	finished := make(chan protocol.ExecEventPayload, 4)

	res := sup.Run(context.Background(), protocol.ExecRunPayload{
		ExecID:               "ex-orch",
		Command:              sleepCmd(20),
		CheckIntervalSeconds: 1,
		CheckMode:            protocol.ExecCheckOrchestrator,
		CheckinGraceSeconds:  1,
	}, func(ev protocol.ExecEventPayload) {
		switch ev.Kind {
		case protocol.ExecEventCheckin:
			mu.Lock()
			checkins++
			n := checkins
			mu.Unlock()
			if n == 1 {
				// Keep alive once, then stop responding so the dead-man's switch fires.
				ka := sup.Keepalive("ex-orch", 1)
				if !ka.OK {
					t.Errorf("keepalive failed: %+v", ka)
				}
			}
		case protocol.ExecEventFinished:
			finished <- ev
		}
	})
	if res.Status != protocol.ExecStatusRunning {
		t.Fatalf("start status = %q, want running", res.Status)
	}

	select {
	case ev := <-finished:
		if ev.Status != protocol.ExecStatusTimedOut {
			t.Fatalf("finished status = %q, want %q (err=%q)", ev.Status, protocol.ExecStatusTimedOut, ev.Error)
		}
		mu.Lock()
		gotCheckins := checkins
		mu.Unlock()
		if gotCheckins < 2 {
			t.Fatalf("checkins = %d, want >= 2 (one kept alive, second expired)", gotCheckins)
		}
	case <-time.After(12 * time.Second):
		t.Fatal("timed out waiting for dead-man's switch to kill process")
	}
}

func TestExecSupervisorCancel(t *testing.T) {
	var sup execSupervisor
	defer sup.CloseAll()

	res := sup.Run(context.Background(), protocol.ExecRunPayload{
		ExecID:               "ex-cancel",
		Command:              sleepCmd(20),
		CheckIntervalSeconds: 10,
		CheckMode:            protocol.ExecCheckLocal,
	}, nil)
	if res.Status != protocol.ExecStatusRunning {
		t.Fatalf("start status = %q, want running", res.Status)
	}
	c := sup.Cancel("ex-cancel")
	if !c.OK || c.Status != protocol.ExecStatusCanceled {
		t.Fatalf("cancel = %+v, want OK + canceled", c)
	}
}
