package install

import (
	"context"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/BryanSant/syre/internal/running"
)

// holder is a process that stays up until ended (the lock holder of TestMain).
type holder struct {
	cmd     *exec.Cmd
	endOnce sync.Once
}

// end kills and reaps the holder. A Cmd may be waited for only once, so the test and
// its cleanup share this.
func (h *holder) end() {
	h.endOnce.Do(func() { _ = h.cmd.Process.Kill(); _ = h.cmd.Wait() })
}

// startHolder starts a holder and records it as home's syred run by svc.
func startHolder(t *testing.T, home string, svc running.Service) *holder {
	t.Helper()
	cmd := exec.Command(os.Args[0], "-test.run=^$")
	cmd.Env = append(os.Environ(), lockHolderEnv+"="+t.TempDir())
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	h := &holder{cmd: cmd}
	t.Cleanup(h.end)
	buf := make([]byte, 16)
	if n, _ := stdout.Read(buf); !strings.Contains(string(buf[:n]), "locked") {
		t.Fatalf("holder: %q", buf[:n])
	}
	start, err := running.ProcessStart(cmd.Process.Pid)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := running.Write(running.Record{Kind: running.KindSyred, PID: cmd.Process.Pid, Start: start, Home: home, Service: &svc}); err != nil {
		t.Fatal(err)
	}
	return h
}

// A replaced daemon is waited for until its process is gone, and an install fails,
// naming it, when it does not go in time.
func TestWaitForTheEndedDaemon(t *testing.T) {
	home := t.TempDir()
	in := &Installer{Env: Env{ConfigDir: home, LockDir: home}, Out: &syncBuffer{}}
	svc := running.Service{Mechanism: running.Schtasks, Name: TaskName("")}
	h := startHolder(t, home, svc)
	pid := h.cmd.Process.Pid
	// Another instance's daemon is not this registration's.
	if got := in.serviceDaemons(running.Service{Mechanism: running.Schtasks, Name: TaskName("box")}); len(got) != 0 {
		t.Fatalf("another instance's daemons: %+v", got)
	}
	olds := in.serviceDaemons(svc)
	if len(olds) != 1 || olds[0].PID != pid {
		t.Fatalf("daemons %+v", olds)
	}

	defer func(w time.Duration) { daemonGoneWait = w }(daemonGoneWait)
	daemonGoneWait = 300 * time.Millisecond
	err := in.waitDaemonsGone(context.Background(), olds)
	if err == nil || !strings.Contains(err.Error(), "pid "+strconv.Itoa(pid)) {
		t.Fatalf("a daemon that stays: %v", err)
	}

	daemonGoneWait = 20 * time.Second
	go func() {
		time.Sleep(200 * time.Millisecond)
		h.end()
	}()
	if err := in.waitDaemonsGone(context.Background(), olds); err != nil {
		t.Fatal(err)
	}
	if got := in.serviceDaemons(svc); len(got) != 0 {
		t.Fatalf("an exited daemon counts: %+v", got)
	}
}
