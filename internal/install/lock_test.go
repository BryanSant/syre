package install

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/BryanSant/syre/internal/filelock"
	"github.com/BryanSant/syre/internal/running"
)

// stepBackend records the end, register and start steps of each install, and fails the
// test when two installs' steps interleave.
type stepBackend struct {
	mu     sync.Mutex
	active int
	steps  []string
	t      *testing.T
	pause  time.Duration
}

func (b *stepBackend) step(who, s string) {
	b.mu.Lock()
	b.steps = append(b.steps, who+":"+s)
	b.mu.Unlock()
}

func (b *stepBackend) install(_ context.Context, _ *Installer, spec Spec) error {
	b.mu.Lock()
	b.active++
	if b.active > 1 {
		b.t.Errorf("two installs at once (%s)", spec.Exe)
	}
	b.mu.Unlock()
	for _, s := range []string{"end", "register", "start"} {
		b.step(spec.Exe, s)
		time.Sleep(b.pause)
	}
	b.mu.Lock()
	b.active--
	b.mu.Unlock()
	return nil
}

func (b *stepBackend) uninstall(context.Context, *Installer, string) error { return nil }
func (b *stepBackend) status(context.Context, *Installer, string) (Status, error) {
	return Status{}, nil
}
func (b *stepBackend) render(*Installer, Spec) (string, []byte, error) { return "", nil, nil }

func lockTestInstaller(home string, out *syncBuffer) *Installer {
	return &Installer{Env: Env{ConfigDir: home, LockDir: home}, Out: out, LockWait: 30 * time.Second}
}

type syncBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *syncBuffer) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}

func TestConcurrentInstallsOfAHomeNeverInterleave(t *testing.T) {
	home := t.TempDir()
	b := &stepBackend{t: t, pause: 20 * time.Millisecond}
	out := &syncBuffer{}
	const n = 4
	var wg sync.WaitGroup
	errs := make([]error, n)
	for i := range n {
		wg.Go(func() {
			// Each its own Installer, as separate processes would have.
			in := lockTestInstaller(home, out)
			spec := Spec{Instance: "box", Exe: filepath.Join(home, fmt.Sprintf("syred-%d", i)), Config: []byte(fmt.Sprintf("n = %d\n", i))}
			errs[i] = in.install(context.Background(), b, spec)
		})
	}
	wg.Wait()
	for i, err := range errs {
		if err != nil {
			t.Fatalf("install %d: %v", i, err)
		}
	}
	if len(b.steps) != 3*n {
		t.Fatalf("steps: %v", b.steps)
	}
	// Each install's end, register and start are adjacent.
	for i := 0; i < len(b.steps); i += 3 {
		who := b.steps[i][:strings.LastIndex(b.steps[i], ":")]
		for j, s := range []string{"end", "register", "start"} {
			if b.steps[i+j] != who+":"+s {
				t.Fatalf("interleaved steps: %v", b.steps)
			}
		}
	}
	if !strings.Contains(out.String(), "Waiting for another syred install") {
		t.Errorf("no wait was logged:\n%s", out)
	}
}

func TestAnIdenticalInstallQueuedBehindAnotherDoesNothing(t *testing.T) {
	home := t.TempDir()
	b := &stepBackend{t: t, pause: 100 * time.Millisecond}
	out := &syncBuffer{}
	spec := Spec{Exe: filepath.Join(home, "syred"), Config: []byte("x = 1\n")}
	first := make(chan error, 1)
	go func() { first <- lockTestInstaller(home, out).install(context.Background(), b, spec) }()
	// The second asks while the first holds the lock.
	for !strings.Contains(filelock.Owner(InstallLockPath(home, "")), `"op":"install"`) {
		time.Sleep(5 * time.Millisecond)
	}
	if err := lockTestInstaller(home, out).install(context.Background(), b, spec); err != nil {
		t.Fatal(err)
	}
	if err := <-first; err != nil {
		t.Fatal(err)
	}
	if len(b.steps) != 3 || !strings.Contains(out.String(), "nothing left to do") {
		t.Fatalf("steps %v\n%s", b.steps, out)
	}
	// Not queued behind it: an identical install runs again (a restart on purpose).
	if err := lockTestInstaller(home, out).install(context.Background(), b, spec); err != nil || len(b.steps) != 6 {
		t.Fatalf("rerun: %v %v", err, b.steps)
	}
}

// Two Syre homes installing the same instance register the same service (\syred,
// syred.service, dev.syre.syred): they take the same per-user lock and wait for each
// other. Another instance is another service and does not wait.
func TestInstallsOfOneServiceFromTwoHomesWait(t *testing.T) {
	locks, a, other := t.TempDir(), t.TempDir(), t.TempDir()
	inHome := func(home string, out *syncBuffer) *Installer {
		return &Installer{Env: Env{ConfigDir: home, LockDir: locks}, Out: out, LockWait: 200 * time.Millisecond}
	}
	held, err := inHome(a, &syncBuffer{}).lockInstance(context.Background(), "", "install")
	if err != nil {
		t.Fatal(err)
	}
	b := &stepBackend{t: t}
	out := &syncBuffer{}
	if err := inHome(other, out).install(context.Background(), b, Spec{Exe: filepath.Join(other, "syred")}); err == nil {
		t.Fatal("another home installed the same service while the first held its lock")
	}
	if !strings.Contains(out.String(), "Waiting") {
		t.Errorf("did not wait on the other home:\n%s", out)
	}
	// Another instance does not wait.
	out = &syncBuffer{}
	if err := inHome(other, out).install(context.Background(), b, Spec{Instance: "other", Exe: filepath.Join(other, "syred")}); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(out.String(), "Waiting") {
		t.Errorf("another instance waited:\n%s", out)
	}
	held.release()
	if err := inHome(other, &syncBuffer{}).install(context.Background(), b, Spec{Exe: filepath.Join(other, "syred")}); err != nil {
		t.Fatalf("after release: %v", err)
	}
}

// Removing the lock files (the last uninstall) while operations wait never lets two of
// them hold the lock of one registration at once.
func TestRemovingLocksWhileOthersWaitKeepsThemExclusive(t *testing.T) {
	locks := t.TempDir()
	in := &Installer{Env: Env{ConfigDir: t.TempDir(), LockDir: locks}, Out: &syncBuffer{}, LockWait: 30 * time.Second}
	var mu sync.Mutex
	active := 0
	var wg sync.WaitGroup
	stop := make(chan struct{})
	wg.Go(func() {
		for {
			select {
			case <-stop:
				return
			default:
			}
			RemoveInstallLocks(locks)
		}
	})
	var users sync.WaitGroup
	for range 4 {
		users.Go(func() {
			for range 50 {
				il, err := in.lockInstance(context.Background(), "", "install")
				if err != nil {
					t.Error(err)
					return
				}
				mu.Lock()
				active++
				if active > 1 {
					t.Error("two holders of one registration lock")
				}
				mu.Unlock()
				time.Sleep(time.Millisecond)
				mu.Lock()
				active--
				mu.Unlock()
				il.release()
			}
		})
	}
	users.Wait()
	close(stop)
	wg.Wait()
}

func TestAHeldLockTimesOutNamingItsHolder(t *testing.T) {
	home := t.TempDir()
	held, err := lockTestInstaller(home, &syncBuffer{}).lockInstance(context.Background(), "", "uninstall")
	if err != nil {
		t.Fatal(err)
	}
	defer held.release()
	in := lockTestInstaller(home, &syncBuffer{})
	in.LockWait = 300 * time.Millisecond
	err = in.install(context.Background(), &stepBackend{t: t}, Spec{Exe: filepath.Join(home, "syred")})
	if err == nil {
		t.Fatal("installed while another operation held the lock")
	}
	for _, want := range []string{InstallLockPath(home, ""), "uninstall", fmt.Sprintf("pid %d", os.Getpid())} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error lacks %q: %v", want, err)
		}
	}
}

// lockHolderEnv makes the test binary a process that takes a home's install lock and
// then waits to be killed.
const lockHolderEnv = "SYRE_TEST_INSTALL_LOCK_HOLDER"

func TestMain(m *testing.M) {
	if home := os.Getenv(lockHolderEnv); home != "" {
		in := &Installer{Env: Env{ConfigDir: home, LockDir: home}}
		if _, err := in.lockInstance(context.Background(), "", "install"); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		fmt.Println("locked")
		time.Sleep(time.Minute)
		os.Exit(0)
	}
	os.Exit(m.Run())
}

func TestALockOfADeadProcessDoesNotBlock(t *testing.T) {
	home := t.TempDir()
	cmd := exec.Command(os.Args[0], "-test.run=^$")
	cmd.Env = append(os.Environ(), lockHolderEnv+"="+home)
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	buf := make([]byte, 16)
	if n, _ := stdout.Read(buf); !strings.Contains(string(buf[:n]), "locked") {
		_ = cmd.Process.Kill()
		t.Fatalf("holder: %q", buf[:n])
	}
	// Held by another process: excluded.
	if l, err := filelock.TryLock(InstallLockPath(home, "")); err == nil {
		l.Release()
		_ = cmd.Process.Kill()
		t.Fatal("the other process's lock did not exclude this one")
	}
	_ = cmd.Process.Kill()
	_ = cmd.Wait()
	// The file is still there, but its holder is dead: an install goes ahead at once.
	if _, err := os.Stat(InstallLockPath(home, "")); err != nil {
		t.Fatal(err)
	}
	out := &syncBuffer{}
	in := lockTestInstaller(home, out)
	in.LockWait = 2 * time.Second
	if err := in.install(context.Background(), &stepBackend{t: t}, Spec{Exe: filepath.Join(home, "syred")}); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(out.String(), "Waiting") {
		t.Errorf("waited on a dead holder:\n%s", out)
	}
}

func TestSyredInstanceOfServices(t *testing.T) {
	cases := []struct {
		svc  running.Service
		inst string
		ok   bool
	}{
		{running.Service{Mechanism: running.Schtasks, Name: TaskName("")}, "", true},
		{running.Service{Mechanism: running.Schtasks, Name: TaskName("box")}, "box", true},
		{running.Service{Mechanism: running.Systemd, Name: SystemdUnit("box")}, "box", true},
		{running.Service{Mechanism: running.Launchd, Name: LaunchdLabel("")}, "", true},
		{running.Service{Mechanism: running.Launchd, Name: LaunchdLabel("box")}, "box", true},
		{running.Service{Mechanism: running.WinSvc, Name: unitBase("box")}, "box", true},
		{running.Service{Mechanism: running.Schtasks, Name: ServiceNameOf(running.KindHub, running.Schtasks, "")}, "", false},
		{running.Service{Mechanism: running.Systemd, Name: ServiceNameOf(running.KindHub, running.Systemd, "")}, "", false},
		{running.Service{Mechanism: running.Launchd, Name: ServiceNameOf(running.KindHub, running.Launchd, "")}, "", false},
	}
	for _, c := range cases {
		inst, ok := syredInstanceOf(c.svc)
		if inst != c.inst || ok != c.ok {
			t.Errorf("syredInstanceOf(%+v) = %q %v, want %q %v", c.svc, inst, ok, c.inst, c.ok)
		}
	}
}

// Stopping a syred waits for an install of it; the hub's service has no such lock.
func TestServiceControlStopWaitsForAnInstall(t *testing.T) {
	home := t.TempDir()
	held, err := lockTestInstaller(home, &syncBuffer{}).lockInstance(context.Background(), "", "install")
	if err != nil {
		t.Fatal(err)
	}
	r := &fakeRunner{}
	in := &Installer{Runner: r, Env: Env{ConfigDir: home, LockDir: home}, Out: &syncBuffer{}, LockWait: 200 * time.Millisecond}
	c := ServiceControl{In: in}
	if err := c.Stop(context.Background(), running.Service{Mechanism: running.Schtasks, Name: TaskName("")}); err == nil || r.called("schtasks /End") {
		t.Fatalf("stopped during an install: %v", err)
	}
	hub := ServiceNameOf(running.KindHub, running.Schtasks, "")
	if err := c.Stop(context.Background(), running.Service{Mechanism: running.Schtasks, Name: hub}); err != nil {
		t.Fatalf("hub stop: %v", err)
	}
	held.release()
	if err := c.Stop(context.Background(), running.Service{Mechanism: running.Schtasks, Name: TaskName("")}); err != nil || !r.called("schtasks /End /TN "+TaskName("")) {
		t.Fatalf("stop after the install: %v %v", err, r)
	}
}
