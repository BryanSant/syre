package install

import (
	"context"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/BryanSant/syre/internal/running"
)

// holder is a process that stays up until ended (the lock holder of TestMain). It is
// reaped as soon as it exits, so a SIGTERM ends it for good (no zombie that still looks
// alive).
type holder struct {
	cmd  *exec.Cmd
	done chan struct{}
	rec  running.Entry
}

// end kills the holder and waits until it is reaped.
func (h *holder) end() {
	_ = h.cmd.Process.Kill()
	<-h.done
}

// alive reports whether the holder's process still runs, by the criterion the install
// waits on (its pid still has the recorded start time; on Windows, its exit code is not
// yet set). Not by h.done: that closes only once the reaping goroutine has run, a moment
// after the OS reports the process gone, so a check right after a wait returned could
// still see it "running".
func (h *holder) alive() bool {
	start, err := running.ProcessStart(h.cmd.Process.Pid)
	return err == nil && start == h.rec.Start
}

// startHolder starts a holder and records it as home's process of kind (a syred of
// instance), run by svc (nil: started by hand).
func startHolder(t *testing.T, home, kind, instance string, svc *running.Service) *holder {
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
	h := &holder{cmd: cmd, done: make(chan struct{})}
	buf := make([]byte, 16)
	n, _ := stdout.Read(buf)
	go func() { _ = cmd.Wait(); close(h.done) }()
	t.Cleanup(h.end)
	if !strings.Contains(string(buf[:n]), "locked") {
		t.Fatalf("holder: %q", buf[:n])
	}
	start, err := running.ProcessStart(cmd.Process.Pid)
	if err != nil {
		t.Fatal(err)
	}
	rec := running.Record{Kind: kind, PID: cmd.Process.Pid, Start: start, Home: home, Service: svc, Instance: instance}
	if _, err := running.Write(rec); err != nil {
		t.Fatal(err)
	}
	h.rec = running.Entry{Path: filepath.Join(running.RunDir(home), kind+"-"+strconv.Itoa(rec.PID)+".json"), Record: rec}
	return h
}

// endOnStopRequest ends h once a stop request for it appears (on Windows a process
// without a console of ours is asked to stop with a file; elsewhere SIGTERM ends it).
func endOnStopRequest(h *holder) {
	go func() {
		for h.alive() {
			if _, err := os.Stat(running.StopRequestPath(h.rec)); err == nil {
				h.end()
				return
			}
			time.Sleep(20 * time.Millisecond)
		}
	}()
}

func shortWaits(t *testing.T, d time.Duration) {
	t.Helper()
	dw, hw := daemonGoneWait, hubGoneWait
	t.Cleanup(func() { daemonGoneWait, hubGoneWait = dw, hw })
	daemonGoneWait, hubGoneWait = d, d
}

// A replaced daemon is waited for until its process is gone, and an install fails,
// naming it, when it does not go in time.
func TestWaitForTheEndedDaemon(t *testing.T) {
	home := t.TempDir()
	in := &Installer{Env: Env{ConfigDir: home, LockDir: home}, Out: &syncBuffer{}}
	svc := running.Service{Mechanism: running.Schtasks, Name: TaskName("")}
	h := startHolder(t, home, running.KindSyred, "", &svc)
	pid := h.cmd.Process.Pid
	// Another instance's daemon is not this registration's.
	if got := in.instanceDaemons("box"); len(got) != 0 {
		t.Fatalf("another instance's daemons: %+v", got)
	}
	olds := in.instanceDaemons("")
	if len(olds) != 1 || olds[0].PID != pid {
		t.Fatalf("daemons %+v", olds)
	}

	shortWaits(t, 300*time.Millisecond)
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
	if got := in.instanceDaemons(""); len(got) != 0 {
		t.Fatalf("an exited daemon counts: %+v", got)
	}
}

// Replacing an instance's daemon ends every daemon of that instance, whatever started
// it: the one the service runs through the service's own stop, and one started by hand
// (or by an older build, under another service name) directly; the new one starts only
// once they are all gone. Another instance's daemon is left alone.
func TestReplaceDaemonsEndsEveryDaemonOfTheInstance(t *testing.T) {
	home := t.TempDir()
	out := &syncBuffer{}
	in := &Installer{Env: Env{ConfigDir: home, LockDir: home}, Out: out}
	svc := running.Service{Mechanism: running.Schtasks, Name: TaskName("")}
	other := running.Service{Mechanism: running.Schtasks, Name: `\syred-old`}
	byService := startHolder(t, home, running.KindSyred, "", &svc)
	byHand := startHolder(t, home, running.KindSyred, "", nil)
	byOldName := startHolder(t, home, running.KindSyred, "", &other)
	otherInstance := startHolder(t, home, running.KindSyred, "box", &svc)
	endOnStopRequest(byHand)
	endOnStopRequest(byOldName)

	shortWaits(t, 20*time.Second)
	stopped := false
	err := in.replaceDaemons(context.Background(), Spec{}, svc, func() {
		stopped = true
		go byService.end() // the service's stop ends its process a moment later
	})
	if err != nil {
		t.Fatalf("replace: %v\n%s", err, out)
	}
	if !stopped || byService.alive() || byHand.alive() || byOldName.alive() {
		t.Fatalf("left running: service=%v hand=%v old=%v", byService.alive(), byHand.alive(), byOldName.alive())
	}
	if !otherInstance.alive() {
		t.Fatal("ended another instance's daemon")
	}
	if !strings.Contains(out.String(), "Asked the running syred (pid "+strconv.Itoa(byHand.cmd.Process.Pid)+", started by hand") {
		t.Errorf("output:\n%s", out)
	}
	if strings.Contains(out.String(), "pid "+strconv.Itoa(byService.cmd.Process.Pid)+",") {
		t.Errorf("asked the service's own daemon directly too:\n%s", out)
	}
}

// A syred that left no process record still holds the instance's socket: the install
// waits until nothing serves it, and fails, naming the socket, when something still does.
func TestReplaceDaemonsWaitsForTheSocket(t *testing.T) {
	dir, err := os.MkdirTemp("", "sy")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	sock := filepath.Join(dir, "w.sock")
	ln, err := net.Listen("unix", sock)
	if err != nil {
		t.Skipf("no AF_UNIX here: %v", err)
	}
	if ul, ok := ln.(*net.UnixListener); ok {
		ul.SetUnlinkOnClose(false)
	}
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			_ = c.Close()
		}
	}()
	in := &Installer{Env: Env{ConfigDir: dir, LockDir: dir}, Out: &syncBuffer{}}
	shortWaits(t, 300*time.Millisecond)
	err = in.replaceDaemons(context.Background(), Spec{Socket: sock}, running.Service{}, func() {})
	if err == nil || !strings.Contains(err.Error(), sock) || !strings.Contains(err.Error(), "no process record") {
		t.Fatalf("a socket still served: %v", err)
	}
	_ = ln.Close()
	if err := in.replaceDaemons(context.Background(), Spec{Socket: sock}, running.Service{}, func() {}); err != nil {
		t.Fatalf("a socket file nobody serves: %v", err)
	}
}

// Installing the hub's logon service stops every hub of its home (the service's, and
// one `syre open` started) and starts the new one only once they have exited.
func TestReplaceHubsWaitsForTheOldHub(t *testing.T) {
	home := t.TempDir()
	out := &syncBuffer{}
	in := &Installer{Env: Env{ConfigDir: home, LockDir: home}, Out: out}
	def := LogonService{Name: "syre-hub", Home: home}
	svc := running.Service{Mechanism: running.Schtasks, Name: `\syre-hub`}
	old := startHolder(t, home, running.KindHub, "", &svc)

	shortWaits(t, 300*time.Millisecond)
	err := in.replaceHubs(context.Background(), def, svc, func() {})
	if err == nil || !strings.Contains(err.Error(), "the previous hub (pid "+strconv.Itoa(old.cmd.Process.Pid)+")") {
		t.Fatalf("a hub that does not exit: %v", err)
	}

	byOpen := startHolder(t, home, running.KindHub, "", nil)
	endOnStopRequest(byOpen)
	shortWaits(t, 20*time.Second)
	if err := in.replaceHubs(context.Background(), def, svc, func() { go old.end() }); err != nil {
		t.Fatalf("replace: %v\n%s", err, out)
	}
	if old.alive() || byOpen.alive() {
		t.Fatalf("left running: service=%v open=%v", old.alive(), byOpen.alive())
	}
	contains := out.String()
	if !strings.Contains(contains, "The previous hub has exited.") {
		t.Errorf("output:\n%s", contains)
	}
}
