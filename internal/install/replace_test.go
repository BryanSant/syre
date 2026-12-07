package install

import (
	"context"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/BryanSant/syre/internal/running"
)

// hookRunner is a fakeRunner that also calls a hook after a command that starts with
// one of its prefixes, as the real command would change the world.
type hookRunner struct {
	*fakeRunner
	on map[string]func()
}

func (h *hookRunner) Run(ctx context.Context, dir, name string, args ...string) (string, error) {
	out, err := h.fakeRunner.Run(ctx, dir, name, args...)
	line := strings.Join(append([]string{name}, args...), " ")
	for p, f := range h.on {
		if strings.HasPrefix(line, p) {
			f()
		}
	}
	return out, err
}

// callIndex is the index of the first call that starts with prefix, -1 when none does.
func (f *fakeRunner) callIndex(prefix string) int {
	for i, c := range f.calls {
		if strings.HasPrefix(c, prefix) {
			return i
		}
	}
	return -1
}

// inOrder fails t unless every prefix was called, each after the one before.
func inOrder(t *testing.T, r *fakeRunner, prefixes ...string) {
	t.Helper()
	last := -1
	for _, p := range prefixes {
		i := r.callIndex(p)
		if i < 0 || i < last {
			t.Fatalf("calls out of order: want %q in this order, got %v", prefixes, r.calls)
		}
		last = i
	}
}

func withConhost(t *testing.T, in *Installer) {
	t.Helper()
	if err := writeFile(in.Env.SystemRoot+`\System32\conhost.exe`, nil, 0o644); err != nil {
		t.Fatal(err)
	}
}

// Reinstalling a syred logon task disables the task before it ends the old daemon, so
// the every-minute keep-alive trigger cannot start one while the old one shuts down (it
// would fail on the socket the old one still holds) or before the new definition is
// registered; the new definition is registered (which enables the task) and started
// only once the old daemon has exited.
func TestSchtasksReinstallHoldsTheTaskUntilTheOldDaemonIsGone(t *testing.T) {
	in, r := testInstaller(t)
	withConhost(t, in)
	name := TaskName("install-test")
	svc := running.Service{Mechanism: running.Schtasks, Name: name}
	old := startHolder(t, in.Env.ConfigDir, running.KindSyred, "install-test", &svc)
	aliveAtCreate, ended := true, false
	in.Runner = &hookRunner{fakeRunner: r, on: map[string]func(){
		// /End ends the conhost; syred notices and shuts down a moment later.
		"schtasks /End": func() {
			ended = true
			go func() { time.Sleep(300 * time.Millisecond); old.end() }()
		},
		"schtasks /Create": func() { aliveAtCreate = old.alive() },
	}}
	shortWaits(t, 20*time.Second)
	if err := in.install(context.Background(), schtasksBackend{}, testSpec("install-test")); err != nil {
		t.Fatalf("install: %v\n%s", err, in.Out)
	}
	if !ended || aliveAtCreate {
		t.Fatalf("the new definition was registered while the old daemon ran (ended=%v alive=%v): %v", ended, aliveAtCreate, r.calls)
	}
	inOrder(t, r,
		"schtasks /Change /TN "+name+" /DISABLE",
		"schtasks /End /TN "+name,
		"schtasks /Create /TN "+name,
		"schtasks /Run /TN "+name)
	if r.called("schtasks /Change /TN " + name + " /ENABLE") {
		t.Errorf("enabled with /Change although /Create enabled it: %v", r.calls)
	}
	if !strings.Contains(in.Out.(interface{ String() string }).String(), "The previous syred has exited.") {
		t.Errorf("output:\n%s", in.Out)
	}
}

// A replacement that fails (the old daemon does not exit) registers nothing and enables
// the task again, so the service is left as it was rather than disabled.
func TestSchtasksFailedReinstallEnablesTheTaskAgain(t *testing.T) {
	in, r := testInstaller(t)
	withConhost(t, in)
	name := TaskName("install-test")
	svc := running.Service{Mechanism: running.Schtasks, Name: name}
	old := startHolder(t, in.Env.ConfigDir, running.KindSyred, "install-test", &svc)
	shortWaits(t, 300*time.Millisecond)
	err := in.install(context.Background(), schtasksBackend{}, testSpec("install-test"))
	if err == nil || !strings.Contains(err.Error(), "pid "+strconv.Itoa(old.cmd.Process.Pid)) {
		t.Fatalf("a daemon that does not exit: %v", err)
	}
	if r.called("schtasks /Create") || r.called("schtasks /Run") {
		t.Errorf("registered or started a new one: %v", r.calls)
	}
	inOrder(t, r, "schtasks /Change /TN "+name+" /DISABLE", "schtasks /End /TN "+name, "schtasks /Change /TN "+name+" /ENABLE")
}

// A task that cannot be disabled is not replaced: its trigger could start a daemon in the
// middle of the replacement.
func TestSchtasksReinstallFailsWhenTheTaskCannotBeDisabled(t *testing.T) {
	in, r := testInstaller(t)
	withConhost(t, in)
	r.fail["schtasks /Change"] = os.ErrPermission
	err := in.install(context.Background(), schtasksBackend{}, testSpec("install-test"))
	if err == nil || !strings.Contains(err.Error(), "disable scheduled task") {
		t.Fatalf("err = %v", err)
	}
	if r.called("schtasks /End") || r.called("schtasks /Create") {
		t.Errorf("went on: %v", r.calls)
	}
}

// A first install (no task registered yet) has nothing to disable.
func TestSchtasksFirstInstallDisablesNothing(t *testing.T) {
	in, r := testInstaller(t)
	withConhost(t, in)
	r.fail["schtasks /Query"] = os.ErrNotExist
	if err := in.install(context.Background(), schtasksBackend{}, testSpec("install-test")); err != nil {
		t.Fatal(err)
	}
	if r.called("schtasks /Change") {
		t.Errorf("changed a task that is not registered: %v", r.calls)
	}
	inOrder(t, r, "schtasks /Create", "schtasks /Run")
}

// Uninstalling disables the task before it ends it: /Delete does not end an instance, so
// one the keep-alive started between /End and /Delete would run on.
func TestSchtasksUninstallDisablesBeforeEnding(t *testing.T) {
	in, r := testInstaller(t)
	name := TaskName("install-test")
	if err := in.uninstall(context.Background(), schtasksBackend{}, "install-test"); err != nil {
		t.Fatal(err)
	}
	inOrder(t, r, "schtasks /Change /TN "+name+" /DISABLE", "schtasks /End /TN "+name, "schtasks /Delete /TN "+name+" /F")
}

// A daemon of the instance that started while the old one was being replaced (not by
// the service, which cannot start one then) fails the install, naming it, rather than
// letting the new one start next to it.
func TestReplaceDaemonsFailsOnADaemonStartedMeanwhile(t *testing.T) {
	home := t.TempDir()
	in := &Installer{Env: Env{ConfigDir: home, LockDir: home}, Out: &syncBuffer{}}
	svc := running.Service{Mechanism: running.Schtasks, Name: TaskName("")}
	old := startHolder(t, home, running.KindSyred, "", &svc)
	var late *holder
	shortWaits(t, 20*time.Second)
	err := in.replaceDaemons(context.Background(), Spec{}, svc, func() {
		late = startHolder(t, home, running.KindSyred, "", nil)
		go old.end()
	})
	if err == nil || !strings.Contains(err.Error(), "started while the previous one was being replaced") ||
		!strings.Contains(err.Error(), "pid "+strconv.Itoa(late.cmd.Process.Pid)) {
		t.Fatalf("a daemon started meanwhile: %v", err)
	}
	if old.alive() {
		t.Fatal("the old daemon still runs")
	}
}

// Reinstalling the hub's logon task holds the task the same way: disabled before the
// old hub is ended, registered (and so enabled) and started once it has exited.
func TestHubTaskReinstallHoldsTheTaskUntilTheOldHubIsGone(t *testing.T) {
	in, r := testInstaller(t)
	in.GOOS = "windows"
	withConhost(t, in)
	def := hubService(in.Env.Home)
	def.Home = filepath.Join(in.Env.Home, ".syre")
	svc := running.Service{Mechanism: running.Schtasks, Name: `\syre-hub`}
	old := startHolder(t, def.Home, running.KindHub, "", &svc)
	aliveAtCreate := true
	in.Runner = &hookRunner{fakeRunner: r, on: map[string]func(){
		"schtasks /End":    func() { go func() { time.Sleep(300 * time.Millisecond); old.end() }() },
		"schtasks /Create": func() { aliveAtCreate = old.alive() },
	}}
	shortWaits(t, 20*time.Second)
	if err := in.InstallLogonService(context.Background(), def); err != nil {
		t.Fatalf("install: %v\n%s", err, in.Out)
	}
	if aliveAtCreate {
		t.Fatalf("the new definition was registered while the old hub ran: %v", r.calls)
	}
	inOrder(t, r, `schtasks /Change /TN \syre-hub /DISABLE`, `schtasks /End /TN \syre-hub`, `schtasks /Create /TN \syre-hub`, `schtasks /Run /TN \syre-hub`)

	// A hub that started while the old one was replaced fails the install.
	in2 := &Installer{Env: Env{ConfigDir: def.Home, LockDir: def.Home}, Out: &syncBuffer{}}
	second := startHolder(t, def.Home, running.KindHub, "", &svc)
	var late *holder
	err := in2.replaceHubs(context.Background(), def, svc, func() {
		late = startHolder(t, def.Home, running.KindHub, "", nil)
		go second.end()
	})
	if err == nil || !strings.Contains(err.Error(), "a hub (pid "+strconv.Itoa(late.cmd.Process.Pid)) {
		t.Fatalf("a hub started meanwhile: %v", err)
	}
}
