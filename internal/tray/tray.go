// Package tray is Syre's system tray / menu bar icon (SYR-RREKJ): one crown icon per
// Syre home while syre or syred runs, on macOS (an NSStatusItem helper), Windows (a
// notification-area icon) and Linux (a StatusNotifierItem with a dbusmenu).
//
// The shared core here keeps the platform shells thin and auth-free:
//
//   - `syre serve` and `syred run` call Launch, which starts `<binary> tray` detached
//     when there is a desktop session and no tray runs for the home yet;
//   - the tray process holds <home>/run/tray.lock (one icon per home), and exits once
//     neither the hub nor syred of the home runs;
//   - the menu's content comes from `syre tray-status --json` (a hub machine: the
//     fleet, each machine's load and filled slots) or `syred tray-status --json` (a
//     spoke: this machine and its hub link), run each time the menu opens;
//   - its actions run `syre open [--path …]`, and Quit runs `syre stop --all` or
//     `syred stop` (after a confirmation) so the service managers don't restart them.
package tray

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"time"

	"github.com/BryanSant/syre/internal/executil"
	"github.com/BryanSant/syre/internal/filelock"
	"github.com/BryanSant/syre/internal/running"
	"github.com/BryanSant/syre/internal/syrehome"
)

// Modes of a snapshot.
const (
	ModeHub   = "hub"
	ModeSpoke = "spoke"
)

// Machine is one machine row of the menu.
type Machine struct {
	Name      string  `json:"name"`
	SID       string  `json:"sid,omitempty"`
	Status    string  `json:"status"`
	LoadScore float64 `json:"load_score"`
	LoadLevel string  `json:"load_level,omitempty"` // light | medium | heavy
	LoadCause string  `json:"load_cause,omitempty"`
	Active    int     `json:"active"`
}

// Snapshot is what the menu shows: `syre tray-status --json` / `syred tray-status
// --json` print it.
type Snapshot struct {
	Mode string `json:"mode"`
	// HubConnected and HubHost: a spoke's link to its hub.
	HubConnected bool   `json:"hub_connected"`
	HubHost      string `json:"hub_host,omitempty"`
	// Machines: the fleet (hub), or this machine (spoke).
	Machines []Machine `json:"machines"`
	// ActiveTotal sums the machines' active sessions.
	ActiveTotal int `json:"active_total"`
	// UpdateAvailable names a newer release the hub found ("" when none; hub only).
	UpdateAvailable string `json:"update_available,omitempty"`
	Error           string `json:"error,omitempty"`
}

// Sort orders machines by name and fills ActiveTotal.
func (s *Snapshot) Sort() {
	sort.Slice(s.Machines, func(i, j int) bool { return strings.ToLower(s.Machines[i].Name) < strings.ToLower(s.Machines[j].Name) })
	s.ActiveTotal = 0
	for _, m := range s.Machines {
		s.ActiveTotal += m.Active
	}
}

// LoadDotKind classifies a machine's load/status dot: "light", "medium", "heavy" or "offline".
func LoadDotKind(level, status string) string {
	if status != "" && status != "online" {
		return "offline"
	}
	switch level {
	case "heavy":
		return "heavy"
	case "medium":
		return "medium"
	}
	return "light"
}

// LoadDot is the coloured status dot of a load level (blue → orange → red, white when offline).
func LoadDot(level, status string) string {
	switch LoadDotKind(level, status) {
	case "offline":
		return "⚪"
	case "heavy":
		return "🔴"
	case "medium":
		return "🟠"
	default:
		return "🔵"
	}
}

// MachineLabel is a machine row without its leading dot: "name — 3 active · 42% load"
// (or "name — offline"). It shows no slot fraction: a machine admits work by its load,
// not a fixed count.
func MachineLabel(m Machine) string {
	if m.Status != "" && m.Status != "online" {
		return fmt.Sprintf("%s — %s", m.Name, m.Status)
	}
	return fmt.Sprintf("%s — %d active · %d%% load", m.Name, m.Active, int(m.LoadScore*100+0.5))
}

// MachineLine is a machine row with its leading load dot: "🔵 name — 3 active · 42% load".
func MachineLine(m Machine) string {
	return LoadDot(m.LoadLevel, m.Status) + " " + MachineLabel(m)
}

// LinkLine is a spoke's hub link row.
func LinkLine(s Snapshot) string {
	host := s.HubHost
	if host == "" {
		host = "the hub"
	}
	if s.HubConnected {
		return "Connected to " + host
	}
	return "Not connected to " + host
}

// --- the per-home lock and liveness ------------------------------------------------

// LockPath is the tray lock of home.
func LockPath(home string) string { return filepath.Join(running.RunDir(home), "tray.lock") }

// ErrLocked: another tray holds the home's lock.
var ErrLocked = errors.New("a tray already runs for this Syre home")

// Lock takes home's tray lock; release frees it. ErrLocked when another tray holds it.
func Lock(home string) (release func(), err error) {
	l, err := lock(home)
	if err != nil {
		return nil, err
	}
	return l.Release, nil
}

func lock(home string) (*filelock.Lock, error) {
	if err := os.MkdirAll(running.RunDir(home), 0o700); err != nil {
		return nil, err
	}
	l, err := filelock.TryLock(LockPath(home))
	if errors.Is(err, filelock.ErrLocked) {
		return nil, ErrLocked
	}
	return l, err
}

// Owner is the tray that holds a home's lock, as it records itself there: which
// process, and which build. `syre setup` reads it to replace a tray of an earlier build.
type Owner struct {
	PID int `json:"pid"`
	// Start is the process's start time (running.ProcessStart).
	Start   string `json:"start"`
	Version string `json:"version"`
	Exe     string `json:"exe,omitempty"`
}

// Current is the tray that runs for home: ok when a tray holds the lock. Its Owner is
// zero when it does not say (a build before trays recorded themselves) or its record
// is not this process's any more.
func Current(home string) (Owner, bool) {
	// The record first: probing the lock (Locked takes it for an instant) could make a
	// tray that starts at that instant find it held and exit.
	var o Owner
	if json.Unmarshal([]byte(filelock.Owner(LockPath(home))), &o) == nil && o.PID > 0 {
		if start, err := running.ProcessStart(o.PID); err == nil && start == o.Start {
			return o, true
		}
	}
	return Owner{}, Locked(home)
}

// StopPath is the file whose appearance asks home's tray to exit (without handing
// over to another).
func StopPath(home string) string { return filepath.Join(running.RunDir(home), "tray.stop") }

// RequestStop asks home's tray to exit.
func RequestStop(home string) error {
	if err := os.MkdirAll(running.RunDir(home), 0o700); err != nil {
		return err
	}
	return os.WriteFile(StopPath(home), []byte(time.Now().UTC().Format(time.RFC3339)+"\n"), 0o600)
}

// Locked reports whether a tray holds home's lock now. Without a lock file no tray
// holds it: the probe creates nothing (`syre uninstall --purge` asks while it removes
// the home).
func Locked(home string) bool {
	if _, err := os.Stat(LockPath(home)); err != nil {
		return false
	}
	release, err := Lock(home)
	if err != nil {
		return errors.Is(err, ErrLocked)
	}
	release()
	return false
}

// Alive reports whether the hub or syred of home runs.
func Alive(home string) (hub, syred bool) {
	return len(running.Running(running.OSProcs{}, home, running.KindHub)) > 0,
		len(running.Running(running.OSProcs{}, home, running.KindSyred)) > 0
}

// --- launching ------------------------------------------------------------------------

// DisableEnv=1 keeps syre serve and syred run from starting a tray.
const DisableEnv = "SYRE_NO_TRAY"

// WantsTray reports whether a process of this home may start a tray: the default home
// (a development or test home never gets one), not disabled, and a desktop session.
func WantsTray(svc *running.Service) bool {
	if syrehome.Overridden() || os.Getenv(DisableEnv) == "1" || underTest() {
		return false
	}
	if svc != nil && svc.Mechanism == running.WinSvc {
		return false // session 0 has no desktop
	}
	return desktopSession()
}

// underTest reports whether this is a `go test` binary (which must never start a tray:
// `<test binary> tray` would run the tests again).
func underTest() bool {
	b := strings.TrimSuffix(filepath.Base(os.Args[0]), ".exe")
	return strings.HasSuffix(b, ".test")
}

// Launch starts `<exe> tray` detached for home when WantsTray and no tray runs yet.
// The tray process itself takes the lock, so two launches at once still make one icon.
func Launch(home, exe string, svc *running.Service) {
	if home == "" || !WantsTray(svc) || Locked(home) {
		return
	}
	spawn(exe, svc)
}

// spawn starts `<exe> tray` detached. Under a systemd user unit it starts in its own
// scope: the unit's cgroup is killed when the unit stops, and the tray must outlive the
// process that started it (the hub stopping must not take the icon while syred runs).
func spawn(exe string, svc *running.Service) {
	name, args := exe, []string{"tray"}
	if svc != nil && svc.Mechanism == running.Systemd {
		if sr, err := exec.LookPath("systemd-run"); err == nil {
			name, args = sr, []string{"--user", "--scope", "--collect", "--quiet", exe, "tray"}
		}
	}
	startDetached(func() *exec.Cmd {
		cmd := executil.Command(name, args...)
		cmd.Stdin, cmd.Stdout, cmd.Stderr = nil, nil, nil
		// Not the starting hub's or syred's working directory: never the Syre home.
		cmd.Dir = syrehome.StartDir()
		return cmd
	})
}

// exeStamp identifies the binary on disk (an update replaces it).
func exeStamp(exe string) string {
	fi, err := os.Stat(exe)
	if err != nil {
		return ""
	}
	return fmt.Sprintf("%d-%d", fi.Size(), fi.ModTime().UnixNano())
}

// --- the status provider -------------------------------------------------------------

// Binaries are the syre and syred next to the tray's binary ("" when absent).
type Binaries struct{ Syre, Syred string }

// FindBinaries looks for syre and syred beside exe.
func FindBinaries(exe string) Binaries {
	dir := filepath.Dir(exe)
	ext := ""
	if runtime.GOOS == "windows" {
		ext = ".exe"
	}
	var b Binaries
	for _, n := range []string{"syre", "syred"} {
		p := filepath.Join(dir, n+ext)
		if fi, err := os.Stat(p); err == nil && !fi.IsDir() {
			if n == "syre" {
				b.Syre = p
			} else {
				b.Syred = p
			}
		}
	}
	return b
}

// Provider reads snapshots and runs the menu's actions.
type Provider struct {
	Home string
	Bin  Binaries
	// run runs a command and returns its stdout (tests replace it).
	run func(ctx context.Context, name string, args ...string) ([]byte, error)
}

// NewProvider returns the provider for home and the binaries beside exe.
func NewProvider(home, exe string) *Provider {
	return &Provider{Home: home, Bin: FindBinaries(exe)}
}

func (p *Provider) exec(ctx context.Context, name string, args ...string) ([]byte, error) {
	return p.execIn(ctx, false, name, args...)
}

// execIn is exec; own runs the command in its own session (process group), so stopping
// the service that runs the tray does not kill it part way.
func (p *Provider) execIn(ctx context.Context, own bool, name string, args ...string) ([]byte, error) {
	if p.run != nil {
		return p.run(ctx, name, args...)
	}
	cmd := executil.CommandContext(ctx, name, args...)
	hideWindow(cmd)
	if own {
		detach(cmd)
	}
	return cmd.Output()
}

// HubMode reports whether the menu is the hub's: this home runs a hub and syre is here.
func (p *Provider) HubMode() bool {
	hub, _ := Alive(p.Home)
	return hub && p.Bin.Syre != ""
}

// Snapshot reads the current snapshot (hub or spoke).
func (p *Provider) Snapshot(ctx context.Context) Snapshot {
	ctx, cancel := context.WithTimeout(ctx, 8*time.Second)
	defer cancel()
	bin, mode := p.Bin.Syred, ModeSpoke
	if p.HubMode() {
		bin, mode = p.Bin.Syre, ModeHub
	}
	if bin == "" {
		return Snapshot{Mode: mode, Error: "syre and syred are not next to the tray"}
	}
	out, err := p.exec(ctx, bin, "tray-status", "--json")
	var s Snapshot
	if jerr := json.Unmarshal(out, &s); jerr != nil {
		msg := "could not read the status"
		if err != nil {
			msg += ": " + err.Error()
		}
		return Snapshot{Mode: mode, Error: msg}
	}
	if s.Mode == "" {
		s.Mode = mode
	}
	return s
}

// CanOpen reports whether the menu offers Open Syre, Settings and Check for Updates…
// (a hub machine: spokes are managed by their hub).
func (p *Provider) CanOpen(s Snapshot) bool { return s.Mode == ModeHub && p.Bin.Syre != "" }

// Open runs `syre open [--path path]`.
func (p *Provider) Open(path string) error {
	if p.Bin.Syre == "" {
		return errors.New("no syre beside the tray")
	}
	args := []string{"open"}
	if path != "" {
		args = append(args, "--path", path)
	}
	cmd := executil.Command(p.Bin.Syre, args...)
	hideWindow(cmd)
	detach(cmd)
	if err := cmd.Start(); err != nil {
		return err
	}
	return cmd.Process.Release()
}

// AppBundleID is Syre.app's macOS bundle id, which Quit Syre quits too (setup.BundleID;
// setup imports this package).
const AppBundleID = "dev.syre.app"

// QuitPrompt is the confirmation a Quit shows for s.
func QuitPrompt(s Snapshot) (title, message, confirm string) {
	if s.Mode == ModeHub {
		title, confirm = "Quit Syre?", "Quit Syre"
		message = "This stops Syre and all its background services on this machine. No new work is scheduled or run on any machine until Syre starts again."
	} else {
		title, confirm = "Quit Syred?", "Quit Syred"
		message = "This stops syred on this machine. The hub schedules no new work here until it starts again."
	}
	if s.ActiveTotal > 0 && s.Mode == ModeSpoke {
		message += fmt.Sprintf(" %d running session(s) here will stop.", s.ActiveTotal)
	} else if s.Mode == ModeHub {
		for _, m := range s.Machines {
			if m.Active > 0 {
				message += " Sessions running on this machine stop too."
				break
			}
		}
	}
	return title, message, confirm
}

// Quit stops the home's processes through their services, so nothing restarts them:
// `syre stop --all` on a hub machine, `syred stop` on a spoke. The tray is a child of the
// hub (or syred), so the stop runs in its own session: stopping the hub's launchd job
// kills its whole process group, and the stop must live on to stop syred too.
func (p *Provider) Quit(ctx context.Context, s Snapshot) error {
	ctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	if s.Mode == ModeHub && p.Bin.Syre != "" {
		_, err := p.execIn(ctx, true, p.Bin.Syre, "stop", "--all")
		return err
	}
	if p.Bin.Syred == "" {
		return errors.New("no syred beside the tray")
	}
	_, err := p.execIn(ctx, true, p.Bin.Syred, "stop")
	return err
}

// --- running the tray -----------------------------------------------------------------

// UI is a platform tray shell. Run shows the icon until ctx ends, then removes it.
type UI interface {
	Run(ctx context.Context, p *Provider) error
}

// Options run the tray.
type Options struct {
	Home string
	Exe  string
	// Version is this binary's build, recorded in the lock (Owner).
	Version string
	// Every is how often liveness is checked (default 3 s).
	Every time.Duration
}

// gone is how many liveness checks in a row must find nothing before the tray exits
// (about 30 s: long enough for an update's restart).
const gone = 10

// Run is `syre tray` / `syred tray`: take the home's lock, record itself in it (Owner),
// show the icon, and exit once neither the hub nor syred of the home runs, or a stop is
// requested (RequestStop). When its binary is replaced (an update, `syre setup`) it
// hands over to a tray on the new binary.
func Run(ctx context.Context, o Options) error {
	if o.Home == "" {
		return errors.New("no Syre home")
	}
	l, err := lock(o.Home)
	if errors.Is(err, ErrLocked) {
		return nil // one icon per home: another tray shows it
	}
	if err != nil {
		return err
	}
	release := l.Release
	defer release()
	_ = os.Remove(StopPath(o.Home)) // a request older than this tray is not for it
	start, _ := running.ProcessStart(os.Getpid())
	if b, err := json.Marshal(Owner{PID: os.Getpid(), Start: start, Version: o.Version, Exe: o.Exe}); err == nil {
		_ = l.SetOwner(string(b) + "\n")
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	every := o.Every
	if every <= 0 {
		every = 3 * time.Second
	}
	stamp := exeStamp(o.Exe)
	replaced := false
	go func() {
		misses := 0
		t := time.NewTicker(every)
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-t.C:
			}
			if _, err := os.Stat(StopPath(o.Home)); err == nil {
				_ = os.Remove(StopPath(o.Home))
				cancel()
				return
			}
			if s := exeStamp(o.Exe); stamp != "" && s != "" && s != stamp {
				// An update replaced the binary: hand over to a tray on the new one.
				replaced = true
				cancel()
				return
			}
			if hub, syred := Alive(o.Home); hub || syred {
				misses = 0
				continue
			}
			// A while in a row: a restart (an update) takes a moment.
			if misses++; misses >= gone {
				cancel()
				return
			}
		}
	}()
	err = newUI().Run(ctx, NewProvider(o.Home, o.Exe))
	if replaced {
		release()
		spawn(o.Exe, nil)
	}
	return err
}
