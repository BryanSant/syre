package setup

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"

	"github.com/BryanSant/syre/internal/running"
)

// fakeApps are the open app windows of the fixture's home: processes in its process
// table. One that honours quit exits when asked; one that does not is ended by Kill,
// unless it cannot be (killable false).
type fakeApps struct {
	f           *fixture
	procs       []Proc
	honoursQuit bool
	unkillable  bool
	quits       int
	kills       int
}

func (a *fakeApps) open(t *testing.T) Proc {
	t.Helper()
	pid := 50000 + len(a.procs)
	p := Proc{PID: pid, Start: "start-" + strconv.Itoa(pid), What: "the Syre app window (syre.exe app)"}
	a.f.procs.alive[pid] = p.Start
	a.procs = append(a.procs, p)
	return p
}

func (a *fakeApps) Running() []Proc {
	var out []Proc
	for _, p := range a.procs {
		if a.f.procs.alive[p.PID] == p.Start {
			out = append(out, p)
		}
	}
	return out
}

func (a *fakeApps) Quit(p Proc) error {
	a.quits++
	a.f.events = append(a.f.events, "app asked to quit"+a.f.filesNote())
	if a.honoursQuit {
		delete(a.f.procs.alive, p.PID)
		a.f.events = append(a.f.events, "app quits")
	}
	return nil
}

func (a *fakeApps) Kill(p Proc) error {
	if a.unkillable {
		return errors.New("access is denied")
	}
	a.kills++
	delete(a.f.procs.alive, p.PID)
	a.f.events = append(a.f.events, "app ended"+a.f.filesNote())
	return nil
}

// filesNote says whether the binaries and the home are still there, and whether the
// hub and syred still run.
func (f *fixture) filesNote() string {
	exists := func(p string) bool { _, err := os.Stat(p); return err == nil }
	return fmt.Sprintf(" (binaries %v, home %v, hub %v, syred %v)",
		exists(f.s.Bin.Syre), exists(f.s.Layout.ConfigDir), f.hub.proc != nil, f.syred.proc != nil)
}

// hubDataNote says whether the hub's service is installed and its config still there.
func (f *fixture) hubDataNote() string {
	_, err := os.Stat(f.s.Layout.HubConfigPath())
	return fmt.Sprintf(" (hub service %v, hub config %v)", len(f.svc.installed) > 0, err == nil)
}

// fakeProcs is running.Procs over the fixture's process table: a stop request ends a
// process, unless it ignores them.
type fakeProcs struct {
	p       *procs
	ignore  map[int]bool
	events  *[]string
	stopped []int
	// note describes the machine when a process is stopped.
	note func() string
}

func (p *fakeProcs) Start(pid int) (string, error) { return p.p.processStart(pid) }

func (p *fakeProcs) Terminate(e running.Entry) error {
	if !p.ignore[e.PID] {
		delete(p.p.alive, e.PID)
		p.stopped = append(p.stopped, e.PID)
		*p.events = append(*p.events, e.Kind+" started by hand stops"+p.note())
	}
	return nil
}

func (p *fakeProcs) Kill(pid int) error {
	delete(p.p.alive, pid)
	return nil
}

// trayingFixture is a set-up machine with a tray and the given app windows.
func trayingFixture(t *testing.T, goos string) (*fixture, *fakeTray, *fakeApps) {
	f := newFixture(t, goos)
	tr := withTray(f)
	f.run(t)
	if !tr.running {
		t.Fatal("setup started no tray")
	}
	apps := &fakeApps{f: f, honoursQuit: true}
	f.s.Apps = apps
	f.s.Procs = &fakeProcs{p: f.procs, ignore: map[int]bool{}, events: &f.events, note: f.hubDataNote}
	f.events = nil
	f.out.Reset()
	return f, tr, apps
}

// Uninstall closes the app windows and stops the tray, and a hub started by hand,
// after the services and before the binaries and the home go; it says what it ended.
func TestUninstallStopsTrayAndAppBeforeRemovingFiles(t *testing.T) {
	for _, goos := range []string{"linux", "darwin", "windows"} {
		t.Run(goos, func(t *testing.T) {
			f, tr, apps := trayingFixture(t, goos)
			apps.open(t)
			byHand := f.procs.start(f.s.Layout.ConfigDir, running.KindHub)
			f.s.Tray = trayRecorder{fakeTray: tr, f: f}

			f.s.Opts = Options{Purge: true}
			if err := f.s.Uninstall(context.Background()); err != nil {
				t.Fatalf("uninstall: %v\n%s", err, f.out)
			}
			got := strings.Join(f.events, "\n")
			// The hub started by hand stops after the hub's service and before its
			// data goes; the hub and syred are stopped (their services) before the
			// windows and the tray are asked, and the binaries and the home are all
			// still there then.
			want := []string{
				"hub started by hand stops (hub service false, hub config true)",
				"app asked to quit (binaries true, home true, hub false, syred false)",
				"app quits",
				"tray asked to stop (binaries true, home true, hub false, syred false)",
				"tray 1.2.3 exits",
			}
			if !strings.HasSuffix(got, strings.Join(want, "\n")) {
				t.Fatalf("events:\n%s\nwant them to end with:\n%s\n%s", got, strings.Join(want, "\n"), f.out)
			}
			if f.procs.alive[byHand.PID] != "" {
				t.Error("the hub started by hand still runs")
			}
			if tr.running {
				t.Error("the tray still runs")
			}
			if left := f.files(t); len(left) != 0 {
				t.Errorf("purge left %v\n%s", left, f.out)
			}
			out := f.out.String()
			contains(t, out,
				fmt.Sprintf("close    app       process  the Syre app window (syre.exe app) (pid %d)", apps.procs[0].PID),
				fmt.Sprintf("stop     tray      process  the tray icon (pid %d)", tr.pid),
				fmt.Sprintf("stop     hub       process  the hub (pid %d) (stopped the hub (pid %d), started by hand: ", byHand.PID, byHand.PID))
			if strings.Contains(out, "ended") {
				t.Errorf("ended a process that quit when asked:\n%s", out)
			}
			// The plan's order: services, then processes, then the binaries, then the home.
			order := []string{"remove   hub       service", "stop     hub       process", "remove   hub       file", "close    app", "stop     tray", "remove   binaries", "remove   data"}
			last := -1
			for _, w := range order {
				i := strings.Index(out, w)
				if i < 0 || i < last {
					t.Fatalf("%q is not in order %v:\n%s", w, order, out)
				}
				last = i
			}
		})
	}
}

// trayRecorder records the state of the machine when the tray is asked to stop.
type trayRecorder struct {
	*fakeTray
	f *fixture
}

func (r trayRecorder) RequestStop() error {
	r.f.events = append(r.f.events, "tray asked to stop"+r.f.filesNote())
	return r.fakeTray.RequestStop()
}

// A window that does not quit when asked, and a tray that does not exit, are ended after
// procQuitWait, and the output says so.
func TestUninstallEndsWhatDoesNotQuit(t *testing.T) {
	f, tr, apps := trayingFixture(t, "windows")
	apps.honoursQuit = false
	app := apps.open(t)
	tr.honoursStop = false
	if err := f.s.Uninstall(context.Background()); err != nil {
		t.Fatalf("uninstall: %v\n%s", err, f.out)
	}
	if apps.kills != 1 || tr.kills != 1 {
		t.Fatalf("kills: app %d, tray %d", apps.kills, tr.kills)
	}
	contains(t, f.out.String(),
		fmt.Sprintf("ended    app       process  the Syre app window (syre.exe app) (pid %d) (it did not quit within 10s)", app.PID),
		fmt.Sprintf("ended    tray      process  the tray icon (pid %d) (it did not exit within 10s)", tr.pid))
	if _, err := os.Stat(f.s.Bin.Syre); err == nil {
		t.Error("binaries kept")
	}
}

// A process that keeps running (it ignores the quit and cannot be ended) keeps the
// binaries and the home: uninstall fails naming it, and a later run finishes.
func TestUninstallPurgeRefusedWhileAProcessRuns(t *testing.T) {
	for _, goos := range []string{"linux", "darwin", "windows"} {
		t.Run(goos, func(t *testing.T) {
			f, _, apps := trayingFixture(t, goos)
			apps.honoursQuit, apps.unkillable = false, true
			app := apps.open(t)
			f.s.Opts = Options{Purge: true}
			err := f.s.Uninstall(context.Background())
			if err == nil {
				t.Fatalf("uninstall succeeded with a window running\n%s", f.out)
			}
			name := fmt.Sprintf("the Syre app window (syre.exe app) (pid %d)", app.PID)
			contains(t, err.Error(), "still running: "+name, "Kept the binaries and "+f.s.Layout.ConfigDir,
				"run `syre uninstall --purge` again")
			contains(t, f.out.String(), "running  app       process  "+name+" (it did not quit within 10s and could not be ended: access is denied)",
				"keep     binaries  dir      "+f.s.Layout.BinDir)
			if strings.Contains(f.out.String(), "remove   data") {
				t.Errorf("purged the home while the window runs:\n%s", f.out)
			}
			for _, p := range []string{f.s.Bin.Syre, f.s.Bin.Syred, f.s.Layout.ConfigDir} {
				if _, err := os.Stat(p); err != nil {
					t.Errorf("%s removed while the window runs", p)
				}
			}
			// The window goes; uninstall again finishes.
			delete(f.procs.alive, app.PID)
			f.out.Reset()
			if err := f.s.Uninstall(context.Background()); err != nil {
				t.Fatalf("second uninstall: %v\n%s", err, f.out)
			}
			if left := f.files(t); len(left) != 0 {
				t.Errorf("purge left %v", left)
			}
		})
	}
}

// A file the home cannot lose (held open) fails the purge after a bounded retry, with a
// message that names the file, what holds it, and what is left; the exit is an error.
func TestUninstallPurgeSaysWhatHoldsTheHome(t *testing.T) {
	f, _, _ := trayingFixture(t, "windows")
	held := filepath.Join(f.s.Layout.ConfigDir, "app", "WebView2", "EBWebView", "journal.baj")
	if err := os.MkdirAll(filepath.Dir(held), 0o700); err != nil {
		t.Fatal(err)
	}
	tries := 0
	f.s.removeAllFn = func(dir string) error {
		if dir != f.s.Layout.ConfigDir {
			return os.RemoveAll(dir)
		}
		tries++
		return &fs.PathError{Op: "unlinkat", Path: held, Err: syscall.Errno(32)}
	}
	f.s.Holders = func(p string) []Holder {
		if p == held {
			return []Holder{{PID: 777, Name: "Microsoft Edge WebView2"}}
		}
		return nil
	}
	f.s.Opts = Options{Purge: true}
	err := f.s.Uninstall(context.Background())
	if err == nil {
		t.Fatal("purge reported success")
	}
	if tries != 20 {
		t.Errorf("tried %d times, want a bounded 20", tries)
	}
	contains(t, err.Error(),
		"--purge did not finish: "+f.s.Layout.ConfigDir+" is still there: could not remove "+held,
		"(open in Microsoft Edge WebView2 (pid 777))",
		"left in it: app"+string(os.PathSeparator)+", ",
		"Run `syre uninstall --purge` again once nothing uses it")
}

// A process that holds a file in the home (the app window's WebView2 browser outlives
// its window) is ended and the purge finishes; one whose working directory the home is
// only (a terminal left in it) is not ended.
func TestUninstallPurgeEndsWhatHoldsTheHome(t *testing.T) {
	f, _, _ := trayingFixture(t, "windows")
	home := f.s.Layout.ConfigDir
	held := filepath.Join(home, "app", "WebView2", "EBWebView", "journal.baj")
	if err := os.MkdirAll(filepath.Dir(held), 0o700); err != nil {
		t.Fatal(err)
	}
	alive := map[int]bool{777: true, 778: true, 4242: true}
	f.s.removeAllFn = func(dir string) error {
		if dir == home && (alive[777] || alive[778]) {
			return &fs.PathError{Op: "unlinkat", Path: held, Err: syscall.Errno(32)}
		}
		return os.RemoveAll(dir)
	}
	f.s.Holders = func(p string) []Holder {
		var hs []Holder
		if p == held && alive[777] {
			hs = append(hs, Holder{PID: 777, Name: "msedgewebview2.exe"})
		}
		if p == held && !alive[777] && alive[778] {
			hs = append(hs, Holder{PID: 778, Name: "msedgewebview2.exe"}) // the next one
		}
		return append(hs, Holder{PID: 4242, Name: "pwsh.exe", Cwd: true})
	}
	var endedPIDs []int
	f.s.EndHolder = func(pid int) error {
		endedPIDs = append(endedPIDs, pid)
		alive[pid] = false
		return nil
	}
	f.s.Opts = Options{Purge: true}
	if err := f.s.Uninstall(context.Background()); err != nil {
		t.Fatalf("purge failed: %v\n%s", err, f.out)
	}
	if fmt.Sprint(endedPIDs) != "[777 778]" {
		t.Fatalf("ended %v, want the two WebView2 processes and not the terminal", endedPIDs)
	}
	contains(t, f.out.String(), "end      data      process  msedgewebview2.exe (pid 777) (it holds "+held+")")
	if _, err := os.Stat(home); !os.IsNotExist(err) {
		t.Fatalf("home still there: %v", err)
	}
}

// A holder that cannot be ended (another user's, or protected) still fails the purge,
// boundedly, naming it.
func TestUninstallPurgeFailsWhenAHolderCannotBeEnded(t *testing.T) {
	f, _, _ := trayingFixture(t, "windows")
	home := f.s.Layout.ConfigDir
	held := filepath.Join(home, "app", "x.baj")
	if err := os.MkdirAll(filepath.Dir(held), 0o700); err != nil {
		t.Fatal(err)
	}
	f.s.removeAllFn = func(dir string) error {
		if dir == home {
			return &fs.PathError{Op: "unlinkat", Path: held, Err: syscall.Errno(32)}
		}
		return os.RemoveAll(dir)
	}
	f.s.Holders = func(string) []Holder { return []Holder{{PID: 777, Name: "guarded.exe"}} }
	f.s.EndHolder = func(int) error { return errors.New("access is denied") }
	f.s.Opts = Options{Purge: true}
	err := f.s.Uninstall(context.Background())
	if err == nil {
		t.Fatal("purge reported success")
	}
	contains(t, f.out.String(), "could not end pid 777: access is denied")
	contains(t, err.Error(), "could not remove "+held, "(open in guarded.exe (pid 777))")
}

// purgeKeepsTheEmptyHome makes the purge of f's home remove everything in it but not
// the directory itself, as Windows does while another process has it as its working
// directory.
func purgeKeepsTheEmptyHome(f *fixture) {
	home := f.s.Layout.ConfigDir
	f.s.removeAllFn = func(dir string) error {
		if dir != home {
			return os.RemoveAll(dir)
		}
		ents, _ := os.ReadDir(dir)
		for _, e := range ents {
			if err := os.RemoveAll(filepath.Join(dir, e.Name())); err != nil {
				return err
			}
		}
		return &fs.PathError{Op: "remove", Path: dir, Err: syscall.Errno(32)}
	}
}

// Everything in the home is removed and only the empty directory is left, held by a
// program that is not Syre's (a shell or a file manager whose working directory it is):
// the data is gone, so the purge succeeds, and says plainly what is left and who holds
// it rather than reading as a clean purge.
func TestUninstallPurgeLeavesAnEmptyHomeAnotherProgramHolds(t *testing.T) {
	for _, tc := range []struct {
		name    string
		holders []Holder
		who     string
	}{
		{"named", []Holder{{PID: 4242, Name: "pwsh.exe", Cwd: true}}, "pwsh.exe (pid 4242), its working directory"},
		{"unnamed", nil, "another program"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, _, _ := trayingFixture(t, "windows")
			purgeKeepsTheEmptyHome(f)
			home := f.s.Layout.ConfigDir
			f.s.Holders = func(p string) []Holder {
				if p == home {
					return tc.holders
				}
				return nil
			}
			f.s.Opts = Options{Purge: true}
			if err := f.s.Uninstall(context.Background()); err != nil {
				t.Fatalf("a purge that removed all the data failed: %v\n%s", err, f.out)
			}
			contains(t, f.out.String(),
				"left     data      dir      "+home+" (empty; still open in another program)",
				"Everything in "+home+" is removed; the empty directory is still open in "+tc.who+
					" and will go when it lets go, or delete it yourself.")
			if ents, err := os.ReadDir(home); err != nil || len(ents) != 0 {
				t.Fatalf("home: %v %v", ents, err)
			}
		})
	}
}

// A Syre process that holds the empty home is not "another program": the purge fails
// and names it.
func TestUninstallPurgeFailsWhenSyreHoldsTheEmptyHome(t *testing.T) {
	f, _, _ := trayingFixture(t, "windows")
	purgeKeepsTheEmptyHome(f)
	home := f.s.Layout.ConfigDir
	f.s.Holders = func(string) []Holder {
		return []Holder{{PID: 99, Name: "syre.exe", Cwd: true}}
	}
	f.s.Opts = Options{Purge: true}
	err := f.s.Uninstall(context.Background())
	if err == nil {
		t.Fatalf("purge succeeded with syre.exe holding the home:\n%s", f.out)
	}
	contains(t, err.Error(), "could not remove "+home, "(open in syre.exe (pid 99), its working directory)")
}

// `syre setup` on the empty home a held purge left behaves exactly as on a fresh
// machine: the same steps, the same files.
func TestSetupOnTheEmptyHomeAPurgeLeftIsAFreshSetup(t *testing.T) {
	for _, goos := range []string{"linux", "darwin", "windows"} {
		t.Run(goos, func(t *testing.T) {
			fresh := newFixture(t, goos)
			left := newFixture(t, goos)
			if err := os.MkdirAll(left.s.Layout.ConfigDir, 0o700); err != nil {
				t.Fatal(err)
			}
			norm := func(f *fixture, out string) string {
				for _, spelled := range []string{strings.ReplaceAll(f.root, `\`, `\\`), f.root, filepath.ToSlash(f.root)} {
					out = strings.ReplaceAll(out, spelled, "<root>")
				}
				return out
			}
			a, b := norm(fresh, fresh.run(t)), norm(left, left.run(t))
			if a != b {
				t.Fatalf("setup on the leftover home differs from a fresh one:\n--- fresh\n%s\n--- leftover\n%s", a, b)
			}
			if fa, fb := strings.Join(fresh.files(t), "\n"), strings.Join(left.files(t), "\n"); fa != fb {
				t.Fatalf("files differ:\n--- fresh\n%s\n--- leftover\n%s", fa, fb)
			}
		})
	}
}

// --dry-run lists the processes it would close and stop, in the order it would.
func TestUninstallDryRunShowsProcessSteps(t *testing.T) {
	f, tr, apps := trayingFixture(t, "linux")
	app := apps.open(t)
	f.s.Opts = Options{DryRun: true, Purge: true}
	if err := f.s.Uninstall(context.Background()); err != nil {
		t.Fatal(err)
	}
	out := f.out.String()
	order := []string{
		"purge    machine   service  syred uninstall --all",
		fmt.Sprintf("close    app       process  the Syre app window (syre.exe app) (pid %d)", app.PID),
		fmt.Sprintf("stop     tray      process  the tray icon (pid %d)", tr.pid),
		"remove   binaries",
		"remove   data      dir      " + f.s.Layout.ConfigDir,
	}
	last := -1
	for _, w := range order {
		i := strings.Index(out, w)
		if i < 0 || i < last {
			t.Fatalf("%q is not in order:\n%s", w, out)
		}
		last = i
	}
	if apps.quits != 0 || tr.stops != 0 || !tr.running {
		t.Error("a dry run stopped something")
	}
}
