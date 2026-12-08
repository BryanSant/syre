package setup

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"sort"
	"strings"
	"time"

	"github.com/BryanSant/syre/internal/running"
)

// Uninstall removes the binaries, and with --purge the home, only once nothing of this
// install runs any more. The hub and syred stop with their logon services; three kinds
// of process do not, and each holds what uninstall removes:
//
//   - Syre's app window (PartApp): `syre app` on Windows, whose WebView2 profile is in
//     <home>\app; <home>/app/syre-app on Linux; Syre.app on macOS. It runs the
//     installed binary (or one in the home).
//   - the tray icon (PartTray), which runs the installed binary and holds
//     <home>/run/tray.lock.
//   - a hub or syred of the home started by hand (`syre open` without the services,
//     `syre serve`, `syred run`).
//
// Each is asked to quit the way the product asks it (the window's quit, as the tray's
// Quit Syre does; the tray's stop request; `syre stop`), and ended when it has not
// exited within procQuitWait. Uninstall says which it ended. Only this home's
// processes are touched: the app window and the tray are found by the home (its
// window class, the tray lock, the app's path), and the hub and syred by the process
// records in the home, each checked against the pid's start time.

// PartApp is Syre's app window.
const PartApp = "app"

// partProcesses is uninstall's step that ends the processes above.
const partProcesses = "processes"

// Proc is a process of this install.
type Proc struct {
	PID int
	// Start is its start time (running.ProcessStart): with PID, it is this process and
	// not a later one that got the pid.
	Start string
	// What names it, e.g. "the Syre app window (syre.exe app)".
	What string
}

func (p Proc) String() string { return fmt.Sprintf("%s (pid %d)", p.What, p.PID) }

// Apps are this install's open app windows.
type Apps interface {
	// Running lists them.
	Running() []Proc
	// Quit asks p to quit: the window's quit message on Windows (what the tray's Quit
	// Syre sends), SIGTERM on Linux and macOS.
	Quit(p Proc) error
	// Kill ends p.
	Kill(p Proc) error
}

var (
	// procQuitWait bounds the wait for a process asked to quit; then it is ended.
	procQuitWait = 10 * time.Second
	// procKillWait bounds the wait for an ended process to be gone.
	procKillWait = 3 * time.Second
)

const procPoll = 250 * time.Millisecond

// waitUntil polls done every procPoll for at most d, and reports whether it held.
func (s *Setup) waitUntil(ctx context.Context, d time.Duration, done func() bool) bool {
	for waited := time.Duration(0); ; waited += procPoll {
		if done() {
			return true
		}
		if waited >= d || ctx.Err() != nil {
			return false
		}
		s.sleep(procPoll)
	}
}

func (s *Setup) procAlive(p Proc) bool {
	start, err := s.processStart(p.PID)
	return err == nil && (p.Start == "" || start == p.Start)
}

func (s *Setup) procLine(verb, part string, what any, note string) {
	line := fmt.Sprintf("  %-8s %-9s %-8s %v", verb, part, "process", what)
	if note != "" {
		line += " (" + note + ")"
	}
	s.printf("%s\n", line)
}

// stopProcesses ends this install's processes that no service stops (see above), and
// returns what still runs (nothing in a dry run).
func (s *Setup) stopProcesses(ctx context.Context) []string {
	s.tracked = nil
	s.closeApps(ctx)
	s.stopTray(ctx)
	s.stopDaemons(ctx, running.KindSyred)
	if s.Opts.DryRun {
		return nil
	}
	return s.stillRunning()
}

func (s *Setup) closeApps(ctx context.Context) {
	if s.Apps == nil {
		return
	}
	apps := s.Apps.Running()
	if s.Opts.DryRun {
		if len(apps) == 0 {
			s.procLine("close", PartApp, "Syre's app window", "none open")
		}
		for _, p := range apps {
			s.procLine("close", PartApp, p, "")
		}
		return
	}
	s.tracked = append(s.tracked, apps...)
	for _, p := range apps {
		s.procLine("close", PartApp, p, "")
		if err := s.Apps.Quit(p); err != nil {
			s.printf("    could not ask it to quit: %v\n", err)
		}
	}
	s.endUnlessGone(ctx, PartApp, apps, s.Apps.Kill)
}

// endUnlessGone waits for procs, which were asked to quit, and ends those that are
// still there after procQuitWait.
func (s *Setup) endUnlessGone(ctx context.Context, part string, procs []Proc, kill func(Proc) error) {
	alive := func() []Proc {
		var out []Proc
		for _, p := range procs {
			if s.procAlive(p) {
				out = append(out, p)
			}
		}
		return out
	}
	if s.waitUntil(ctx, procQuitWait, func() bool { return len(alive()) == 0 }) {
		return
	}
	for _, p := range alive() {
		if err := kill(p); err != nil {
			s.procLine("running", part, p, fmt.Sprintf("it did not quit within %s and could not be ended: %v", procQuitWait, err))
			continue
		}
		s.procLine("ended", part, p, fmt.Sprintf("it did not quit within %s", procQuitWait))
	}
	s.waitUntil(ctx, procKillWait, func() bool { return len(alive()) == 0 })
}

func trayProc(t TrayState) Proc { return Proc{PID: t.PID, What: "the tray icon"} }

func (s *Setup) stopTray(ctx context.Context) {
	if s.Tray == nil {
		return
	}
	cur, ok := s.Tray.Current()
	if s.Opts.DryRun {
		if ok {
			s.procLine("stop", PartTray, trayProc(cur), "")
		} else {
			s.procLine("stop", PartTray, "the tray icon", "not running")
		}
		return
	}
	if !ok {
		return
	}
	s.procLine("stop", PartTray, trayProc(cur), "")
	_ = s.Tray.RequestStop()
	gone := func() bool { _, ok := s.Tray.Current(); return !ok }
	if s.waitUntil(ctx, procQuitWait, gone) {
		return
	}
	cur, ok = s.Tray.Current()
	switch {
	case !ok:
		return
	case cur.PID <= 0:
		// A tray of an early build does not say its pid: nothing to end it by.
		return
	}
	if err := s.Tray.Kill(cur.PID); err != nil {
		s.procLine("running", PartTray, trayProc(cur), fmt.Sprintf("it did not exit within %s and could not be ended: %v", procQuitWait, err))
		return
	}
	s.procLine("ended", PartTray, trayProc(cur), fmt.Sprintf("it did not exit within %s", procQuitWait))
	s.waitUntil(ctx, procKillWait, gone)
}

// daemons are the running processes of kind (running.KindHub or KindSyred) of this
// home: every hub, and the syred setup installs (with --purge every syred of the home,
// whose state goes too). In a dry run the ones a logon service runs are left out:
// removing the service stops them.
func (s *Setup) daemons(kind string) []running.Entry {
	home, all := s.Layout.ConfigDir, true
	if kind == running.KindSyred {
		home, all = s.syredHome(), s.Opts.Purge
	}
	var out []running.Entry
	for _, e := range running.List(home, kind) {
		if (all || e.Instance == "") && s.alive(e) && !(s.Opts.DryRun && e.Service != nil) {
			out = append(out, e)
		}
	}
	return out
}

func daemonLabel(e running.Entry) string {
	what := "the hub"
	if e.Kind == running.KindSyred {
		what = "syred"
		if e.Instance != "" {
			what += " " + e.Instance
		}
	}
	return fmt.Sprintf("%s (pid %d)", what, e.PID)
}

// stopDaemons stops the daemons of kind that still run once their service is gone:
// started by hand, as `syre stop` stops them. The hub's go before its data is removed.
func (s *Setup) stopDaemons(ctx context.Context, kind string) {
	if s.Procs == nil {
		return
	}
	st := &running.Stopper{Procs: s.Procs, Wait: procQuitWait, Poll: procPoll, Sleep: s.sleep}
	part, home := PartHub, s.Layout.ConfigDir
	if kind == running.KindSyred {
		part, home = PartMachine, s.syredHome()
	}
	for _, e := range s.daemons(kind) {
		if s.Opts.DryRun {
			s.procLine("stop", part, daemonLabel(e), "started by hand")
			continue
		}
		o := st.StopEntry(ctx, home, e)
		s.procLine("stop", part, daemonLabel(e), o.Line())
	}
}

// stillRunning names the processes of this install that run now.
func (s *Setup) stillRunning() []string {
	var out []string
	seen := map[int]bool{}
	add := func(p Proc) {
		if !seen[p.PID] && s.procAlive(p) {
			seen[p.PID] = true
			out = append(out, p.String())
		}
	}
	for _, p := range s.tracked {
		add(p)
	}
	if s.Apps != nil {
		for _, p := range s.Apps.Running() {
			add(p)
		}
	}
	if s.Tray != nil {
		if cur, ok := s.Tray.Current(); ok {
			if cur.PID > 0 {
				add(trayProc(cur))
			} else {
				out = append(out, "the tray icon (an early build that does not say its pid; it holds the tray lock)")
			}
		}
	}
	for _, e := range append(s.daemons(running.KindHub), s.daemons(running.KindSyred)...) {
		if !seen[e.PID] {
			seen[e.PID] = true
			out = append(out, daemonLabel(e))
		}
	}
	return out
}

// purgeDir removes dir, a home --purge removes. No running program keeps it: a process
// that holds a file in it is ended and the removal tried again (the app window's
// WebView2 browser, which outlives its window and keeps its cache open, is the usual
// one; anything else with Syre's data open is in the way just the same). A process
// whose working directory it is (a terminal left in it) is not ended: only the empty
// directory stays then (heldEmpty).
func (s *Setup) purgeDir(dir string) error {
	if s.Holders == nil || s.EndHolder == nil {
		return s.removeAll(dir)
	}
	remove := s.removeAllFn
	if remove == nil {
		remove = os.RemoveAll
	}
	err := remove(dir)
	ended := map[int]bool{}
	for round := 0; err != nil && round < purgeEndRounds; round++ {
		var pe *fs.PathError
		if !errors.As(err, &pe) {
			break
		}
		endedNow := false
		for _, h := range s.Holders(pe.Path) {
			if h.Cwd || h.PID == os.Getpid() || ended[h.PID] {
				continue
			}
			ended[h.PID] = true
			endedNow = true
			s.printf("  %-8s %-9s %-8s %s (it holds %s)\n", "end", "data", "process", h, pe.Path)
			if kerr := s.EndHolder(h.PID); kerr != nil {
				s.printf("      | could not end pid %d: %v\n", h.PID, kerr)
			}
		}
		if !endedNow {
			break
		}
		// Windows lets go of an ended process's handles a moment after it is gone.
		err = s.removeAll(dir)
	}
	if err != nil && len(ended) == 0 {
		err = s.removeAll(dir) // a process that just exited still lets go of its files
	}
	return err
}

// purgeEndRounds bounds the rounds of ending what holds a purged home: each round ends
// what holds the file the removal stopped at, and a later file may be another's.
const purgeEndRounds = 8

// removeAll removes dir, retrying for up to 10 s while a process that just exited still
// holds a file in it (Windows refuses to delete an open file, and lets go of a
// process's handles a moment after it ends).
func (s *Setup) removeAll(dir string) error {
	remove := s.removeAllFn
	if remove == nil {
		remove = os.RemoveAll
	}
	var err error
	for i := 0; i < 20; i++ {
		if err = remove(dir); err == nil {
			return nil
		}
		s.sleep(500 * time.Millisecond)
	}
	return err
}

// Holder is a process that has a path open, or as its working directory (FileHolders).
type Holder struct {
	PID int
	// Name is its executable's name ("" when unknown).
	Name string
	// Cwd: its working directory is the path or inside it (rather than a file it has
	// open).
	Cwd bool
}

func (h Holder) String() string {
	s := fmt.Sprintf("pid %d", h.PID)
	if h.Name != "" {
		s = fmt.Sprintf("%s (pid %d)", h.Name, h.PID)
	}
	if h.Cwd {
		s += ", its working directory"
	}
	return s
}

// Syre reports whether h runs a Syre binary (syre or syred, of any build).
func (h Holder) Syre() bool {
	n := strings.ToLower(strings.TrimSuffix(strings.ToLower(h.Name), ".exe"))
	return n == "syre" || n == "syred"
}

func holderNames(hs []Holder) string {
	names := make([]string, len(hs))
	for i, h := range hs {
		names[i] = h.String()
	}
	return strings.Join(names, ", ")
}

// heldEmpty reports whether dir, which --purge could not remove, is left only as an
// empty directory that another program holds: nothing is in it any more, nothing of
// this install runs, and no Syre process holds it. The data is gone then (see
// Uninstall). It returns the holders it could name (none: Windows cannot always say).
func (s *Setup) heldEmpty(dir string) ([]Holder, bool) {
	ents, err := os.ReadDir(dir)
	if err != nil || len(ents) > 0 || len(s.stillRunning()) > 0 {
		return nil, false
	}
	var hs []Holder
	if s.Holders != nil {
		hs = s.Holders(dir)
	}
	for _, h := range hs {
		if h.Syre() {
			return nil, false
		}
	}
	return hs, true
}

// heldEmptyNote says that dir is empty and only held open.
func heldEmptyNote(dir string, hs []Holder) string {
	who := "another program"
	if len(hs) > 0 {
		who = holderNames(hs)
	}
	return fmt.Sprintf("Everything in %s is removed; the empty directory is still open in %s and will go when it lets go, or delete it yourself.", dir, who)
}

// purgeError says what --purge could not remove from dir: the file, what holds it
// (Holders), the processes of this install still running, and what is left in dir.
func (s *Setup) purgeError(dir string, err error) error {
	var b strings.Builder
	fmt.Fprintf(&b, "--purge did not finish: %s is still there", dir)
	var pe *fs.PathError
	if errors.As(err, &pe) {
		fmt.Fprintf(&b, ": could not remove %s: %v", pe.Path, pe.Err)
		if s.Holders != nil {
			if h := s.Holders(pe.Path); len(h) > 0 {
				fmt.Fprintf(&b, " (open in %s)", holderNames(h))
			}
		}
	} else {
		fmt.Fprintf(&b, ": %v", err)
	}
	if left := s.stillRunning(); len(left) > 0 {
		fmt.Fprintf(&b, "; still running: %s", strings.Join(left, ", "))
	}
	if rest := dirEntries(dir); len(rest) > 0 {
		fmt.Fprintf(&b, "; left in it: %s", strings.Join(rest, ", "))
	}
	b.WriteString(". Run `syre uninstall --purge` again once nothing uses it")
	return errors.New(b.String())
}

// dirEntries names what is in dir (at most 10, then how many more).
func dirEntries(dir string) []string {
	ents, err := os.ReadDir(dir)
	if err != nil {
		return nil
	}
	var names []string
	for _, e := range ents {
		n := e.Name()
		if e.IsDir() {
			n += string(os.PathSeparator)
		}
		names = append(names, n)
	}
	sort.Strings(names)
	if len(names) > 10 {
		names = append(names[:10], fmt.Sprintf("and %d more", len(names)-10))
	}
	return names
}
