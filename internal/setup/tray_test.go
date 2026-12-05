package setup

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"
)

// fakeTray is the home's tray icon process. A tray of a build that honours stop
// requests exits when asked; an older one (honoursStop false) only when killed, and the
// oldest (pid 0) says neither its pid nor its build and cannot be killed.
type fakeTray struct {
	running     bool
	pid         int
	version     string
	honoursStop bool
	stops       int
	kills       int
	starts      int
	nextPID     int
	// version is the installed binary's build.
	installed func() string
	events    *[]string
}

func (f *fakeTray) Wanted() bool { return true }

func (f *fakeTray) Current() (TrayState, bool) {
	return TrayState{PID: f.pid, Version: f.version}, f.running
}

func (f *fakeTray) RequestStop() error {
	f.stops++
	if f.honoursStop {
		f.running = false
		*f.events = append(*f.events, "tray "+f.version+" exits")
	}
	return nil
}

func (f *fakeTray) Kill(pid int) error {
	if pid != f.pid || pid == 0 {
		return fmt.Errorf("no process %d", pid)
	}
	f.kills++
	f.running = false
	*f.events = append(*f.events, "tray "+f.version+" killed")
	return nil
}

func (f *fakeTray) Start() error {
	f.starts++
	f.nextPID++
	f.running, f.pid, f.version, f.honoursStop = true, 7000+f.nextPID, f.installed(), true
	*f.events = append(*f.events, "tray "+f.version+" starts")
	return nil
}

func withTray(f *fixture) *fakeTray {
	tr := &fakeTray{installed: func() string { return f.s.Version }, events: &f.events}
	f.s.Tray = tr
	return tr
}

// An upgrade replaces the tray too, after the hub and syred: a tray that honours stop
// requests is asked to exit, one that does not is ended, and the installed binary's
// tray is started and verified. Setup says it runs this build.
func TestSetupUpgradeReplacesTheTray(t *testing.T) {
	defer func(d time.Duration) { trayStopWait = d }(trayStopWait)
	trayStopWait = 10 * time.Millisecond
	for _, honours := range []bool{true, false} {
		t.Run(fmt.Sprintf("honours stop %v", honours), func(t *testing.T) {
			f := newFixture(t, "windows")
			tr := withTray(f)
			upgrade(t, f)
			tr.honoursStop = honours
			if err := f.s.Run(context.Background()); err != nil {
				t.Fatalf("setup: %v\n%s", err, f.out)
			}
			ended := "tray 1.2.3 exits"
			if !honours {
				ended = "tray 1.2.3 killed"
			}
			got := strings.Join(f.events, "\n")
			want := "syred 1.2.4 starts\n" + ended + "\ntray 1.2.4 starts"
			if !strings.HasSuffix(got, want) {
				t.Fatalf("events:\n%s\nwant to end with:\n%s", got, want)
			}
			out := f.out.String()
			contains(t, out, "update   tray      process  tray (runs 1.2.3, not this build's 1.2.4)",
				fmt.Sprintf("running  tray      process  pid %d, 1.2.4", tr.pid), "Syre is set up.")
			if strings.Contains(out, "Still on a previous build") {
				t.Errorf("reported a previous build:\n%s", out)
			}
			// The next run finds it on this build.
			before := tr.starts
			f.run(t)
			if tr.starts != before {
				t.Error("restarted a current tray")
			}
		})
	}
}

// A tray that cannot be replaced (an early build: it says neither its pid nor its build,
// and ignores stop requests) does not fail setup, which says plainly that it still runs
// a previous build, along with every other process that does.
func TestSetupSaysWhatStillRunsAPreviousBuild(t *testing.T) {
	f := newFixture(t, "windows")
	tr := withTray(f)
	upgrade(t, f)
	tr.pid, tr.version, tr.honoursStop = 0, "", false
	starts := tr.starts
	f.s.PreviousBuild = func() []string {
		return []string{`Syre (pid 4242) runs syre.exe.old-0a1b2c, a previous syre.exe`}
	}
	if err := f.s.Run(context.Background()); err != nil {
		t.Fatalf("setup: %v\n%s", err, f.out)
	}
	out := f.out.String()
	contains(t, out, "Syre is set up.",
		"Still on a previous build (until they end; for Syre's window: close it and open Syre again):\n"+
			"  the tray icon runs an earlier build that does not say which (it holds the tray lock); quit it from its menu, and it comes back on this build with the hub\n"+
			"  Syre (pid 4242) runs syre.exe.old-0a1b2c, a previous syre.exe\n")
	if tr.starts != starts {
		t.Errorf("started a second tray beside the old one")
	}
}
