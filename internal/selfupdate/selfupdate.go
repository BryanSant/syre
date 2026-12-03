// Package selfupdate replaces a running syre or syred binary with a verified new one and
// restarts the process on it (SYR-6CE34).
//
// The swap is in place: the new binary is written next to the running one and renamed
// over it (on Windows the running .exe is first renamed aside, since it cannot be
// replaced while it runs). Nothing is drained and no two versions run at once; the
// process then restarts on the new binary:
//
//   - under launchd (KeepAlive) or a systemd user unit (Restart=always) it just exits,
//     and the service manager starts it again on the new binary;
//   - under a Scheduled Task or a Windows service, whose keep-alive can take a minute,
//     a detached helper (`<binary> restart-after`) waits for this process to exit and
//     starts the service at once;
//   - started by hand on Linux or macOS it execs itself (same pid, same arguments);
//   - started by hand on Windows the helper starts the new binary with the same
//     arguments once this process is gone.
package selfupdate

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"time"

	"github.com/BryanSant/syre/internal/executil"
	"github.com/BryanSant/syre/internal/running"
)

// Executable is the running binary's real path (symlinks resolved).
func Executable() (string, error) {
	exe, err := os.Executable()
	if err != nil {
		return "", err
	}
	if r, err := filepath.EvalSymlinks(exe); err == nil {
		exe = r
	}
	return exe, nil
}

// ReplaceExecutable copies from over to (mode 0755) through a temp file and a rename,
// so a running copy keeps running. On Windows a running .exe cannot be replaced but can
// be renamed: the old one is moved aside to <to>.old first and removed when possible
// (the next replace retries while it still runs).
func ReplaceExecutable(from, to string) error {
	if err := os.MkdirAll(filepath.Dir(to), 0o755); err != nil {
		return err
	}
	src, err := os.Open(from)
	if err != nil {
		return err
	}
	defer src.Close()
	tmp := to + ".setup-tmp"
	dst, err := os.OpenFile(tmp, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o755)
	if err != nil {
		return err
	}
	if _, err := io.Copy(dst, src); err != nil {
		_ = dst.Close()
		_ = os.Remove(tmp)
		return err
	}
	if err := dst.Close(); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	_ = os.Chmod(tmp, 0o755)
	if err := os.Rename(tmp, to); err != nil {
		if runtime.GOOS != "windows" {
			_ = os.Remove(tmp)
			return err
		}
		old := to + ".old"
		_ = os.Remove(old)
		if rerr := os.Rename(to, old); rerr != nil {
			_ = os.Remove(tmp)
			return err
		}
		if err := os.Rename(tmp, to); err != nil {
			_ = os.Rename(old, to)
			_ = os.Remove(tmp)
			return err
		}
		_ = os.Remove(old) // fails while the old one still runs
	}
	return nil
}

// CleanupOld removes a <exe>.old an earlier Windows swap left behind (best effort).
func CleanupOld(exe string) { _ = os.Remove(exe + ".old") }

// Plan is how the running process restarts after its binary was swapped.
type Plan int

const (
	// PlanExit: exit; the service manager starts the new binary (launchd, systemd).
	PlanExit Plan = iota
	// PlanHelperService: a detached helper starts the service once this process exits.
	PlanHelperService
	// PlanExec: exec the new binary in place (Unix, started by hand).
	PlanExec
	// PlanHelperSpawn: a detached helper starts the new binary with the same arguments
	// once this process exits (Windows, started by hand).
	PlanHelperSpawn
)

// PlanFor decides how a process run by svc (nil: by hand) restarts on goos.
func PlanFor(svc *running.Service, goos string) Plan {
	if svc != nil {
		switch svc.Mechanism {
		case running.Launchd, running.Systemd:
			return PlanExit
		}
		return PlanHelperService
	}
	if goos == "windows" {
		return PlanHelperSpawn
	}
	return PlanExec
}

// Restarter restarts this process on its (already swapped) binary.
type Restarter struct {
	Exe     string
	Args    []string // os.Args[1:]
	Service *running.Service
	// Home is the Syre home whose services the helper starts.
	Home string
	// Watch, when set, makes the helper roll the swap back if the new binary does not
	// confirm it started (SYR-Y59BQ, SYR-8S8HF).
	Watch *Watch
	// Spawn starts the helper detached (tests replace it).
	Spawn func(name string, args ...string) error
	// Exec replaces the process (tests replace it).
	Exec func(exe string, argv, env []string) error
}

// Watch is the rollback watch over a swap: the new binary must write Version to Confirm
// (Confirm) within Timeout, or the helper copies Previous back over Target, records the
// rollback in RolledBack, and restarts the process again.
type Watch struct {
	Version    string
	Confirm    string
	Previous   string
	Target     string
	RolledBack string
	Kind       string // running.KindHub or running.KindSyred
	Timeout    time.Duration
	// DBBackup and DB: the hub's database copy taken before the swap and the database
	// it restores on a rollback (the new hub may have migrated it).
	DBBackup, DB string
}

func (w *Watch) args() []string {
	if w == nil {
		return nil
	}
	return []string{
		"--confirm", w.Confirm, "--new-version", w.Version, "--previous", w.Previous,
		"--target", w.Target, "--rolled-back", w.RolledBack, "--kind", w.Kind,
		"--timeout", w.Timeout.String(), "--db-backup", w.DBBackup, "--db", w.DB,
	}
}

// Prepare does what must happen before the process exits and returns true when the
// caller should now exit (with status 0). With PlanExec it does not return on success.
func (r Restarter) Prepare() (exit bool, err error) {
	plan := PlanFor(r.Service, runtime.GOOS)
	sp := r.Spawn
	if sp == nil {
		sp = spawnDetached
	}
	if r.Watch != nil && (plan == PlanExit || plan == PlanExec) {
		// Nothing else starts a helper on these paths: start one that only watches.
		args := append([]string{"restart-after", "--pid", strconv.Itoa(os.Getpid()), "--watch-only", "--run-home", r.Home}, r.Watch.args()...)
		if r.Service != nil {
			args = append(args, "--service", r.Service.Mechanism+":"+r.Service.Name)
		}
		if plan == PlanExec {
			args = append(args, "--exec-pid", strconv.Itoa(os.Getpid()))
			args = append(args, "--")
			args = append(args, r.Args...)
		}
		if err := sp(r.Previous(), args...); err != nil {
			return false, fmt.Errorf("start the update watch: %w", err)
		}
	}
	switch plan {
	case PlanExit:
		return true, nil
	case PlanExec:
		ex := r.Exec
		if ex == nil {
			ex = execSelf
		}
		argv := append([]string{r.Exe}, r.Args...)
		if err := ex(r.Exe, argv, os.Environ()); err != nil {
			return false, fmt.Errorf("restart on the new binary: %w", err)
		}
		return false, nil // tests only: a real exec does not return
	}
	args := []string{"restart-after", "--pid", strconv.Itoa(os.Getpid()), "--run-home", r.Home}
	args = append(args, r.Watch.args()...)
	if r.Service != nil {
		args = append(args, "--service", r.Service.Mechanism+":"+r.Service.Name)
	} else {
		args = append(args, "--")
		args = append(args, r.Args...)
	}
	if err := sp(r.Previous(), args...); err != nil {
		return false, fmt.Errorf("start the restart helper: %w", err)
	}
	return true, nil
}

// Previous is the binary the helper runs from: the saved copy of the old binary when a
// watch keeps one (so the helper can still roll back if the new binary is broken), else
// Exe.
func (r Restarter) Previous() string {
	if r.Watch != nil && r.Watch.Previous != "" {
		return r.Watch.Previous
	}
	return r.Exe
}

// Helper is `restart-after`: wait for PID to exit, then start Service or Exe with Args,
// then (with a Watch) wait for the new binary to confirm and roll back when it does not.
type Helper struct {
	PID     int
	Service *running.Service
	Exe     string
	Args    []string
	Home    string
	Watch   *Watch
	// WatchOnly: the process restarts by itself (service keep-alive, exec); only watch.
	WatchOnly bool
	// ExecPID is the pid an exec'd process keeps (PlanExec): the helper waits for the new
	// binary under the same pid instead of the old process to exit.
	ExecPID int
	// Services starts a service (install.ServiceControl).
	Services running.Services
	// Alive reports whether pid still runs (tests replace it).
	Alive func(pid int) bool
	Wait  time.Duration
}

// ParseService parses "<mechanism>:<name>".
func ParseService(s string) (*running.Service, error) {
	m, n, ok := strings.Cut(s, ":")
	if !ok || m == "" || n == "" {
		return nil, fmt.Errorf("invalid --service %q (want <mechanism>:<name>)", s)
	}
	return &running.Service{Mechanism: m, Name: n}, nil
}

// Run waits for the old process, then starts the new one.
func (h Helper) Run(ctx context.Context) error {
	alive := h.Alive
	if alive == nil {
		alive = processAlive
	}
	wait := h.Wait
	if wait <= 0 {
		wait = 2 * time.Minute
	}
	deadline := time.Now().Add(wait)
	for h.PID > 0 && h.ExecPID == 0 && alive(h.PID) {
		if time.Now().After(deadline) {
			return fmt.Errorf("process %d did not exit within %s", h.PID, wait)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(200 * time.Millisecond):
		}
	}
	if !h.WatchOnly {
		if err := h.start(ctx); err != nil {
			return err
		}
	}
	if h.Watch == nil {
		return nil
	}
	return h.watch(ctx, alive)
}

func (h Helper) start(ctx context.Context) error {
	if h.Service != nil {
		if h.Services == nil {
			return errors.New("no service control")
		}
		// A Scheduled Task may still report Running for a moment after its process
		// exited: retry briefly.
		var err error
		for range 10 {
			if err = h.Services.Start(ctx, *h.Service); err == nil {
				return nil
			}
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(time.Second):
			}
		}
		return err
	}
	exe := h.Exe
	if h.Watch != nil && h.Watch.Target != "" {
		exe = h.Watch.Target
	}
	return spawnDetached(exe, h.Args...)
}

// watch waits for the new binary to confirm; otherwise it rolls the swap back.
func (h Helper) watch(ctx context.Context, alive func(int) bool) error {
	w := h.Watch
	timeout := w.Timeout
	if timeout <= 0 {
		timeout = 2 * time.Minute
	}
	deadline := time.Now().Add(timeout)
	// The binary this watch is about: a later update that replaces it owns the target
	// from then on (its own watch), so this one stands down.
	watched, _ := FileSHA256(w.Target)
	for time.Now().Before(deadline) {
		if cur, err := FileSHA256(w.Target); err == nil && watched != "" && cur != watched {
			return nil // superseded by a newer update
		}
		if Confirmed(w.Confirm, w.Version) {
			removeSelfCopy(w.Previous)
			if w.DBBackup != "" {
				_ = os.Remove(w.DBBackup)
			}
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(500 * time.Millisecond):
		}
	}
	if cur, err := FileSHA256(w.Target); err == nil && watched != "" && cur != watched {
		return nil // superseded at the last moment
	}
	// The new binary did not come up: stop it, put the old binary (and the database the
	// new one may have migrated) back, and start the old one.
	if h.Service != nil && h.Services != nil {
		_ = h.Services.Stop(ctx, *h.Service)
	} else {
		// Started by hand: stop a hung new process (same pid after an exec).
		for _, e := range running.List(h.Home, w.Kind) {
			if e.PID != os.Getpid() && (h.ExecPID == 0 || e.PID == h.ExecPID) {
				_ = running.OSProcs{}.Terminate(e)
			}
		}
		if h.ExecPID > 0 {
			for i := 0; i < 50 && alive(h.ExecPID); i++ {
				time.Sleep(200 * time.Millisecond)
			}
		}
	}
	if err := ReplaceExecutable(w.Previous, w.Target); err != nil {
		return fmt.Errorf("roll back %s: %w", w.Target, err)
	}
	if err := restoreDB(w.DBBackup, w.DB); err != nil {
		return err
	}
	_ = writeMarker(w.RolledBack, RollBack{Version: w.Version, At: time.Now().UTC(),
		Reason: fmt.Sprintf("the new version did not start within %s", timeout)})
	if h.Service != nil && h.Services != nil {
		return h.start(ctx)
	}
	return spawnDetached(w.Target, h.Args...)
}

// restoreDB puts a database backup back (with no stale write-ahead log beside it).
func restoreDB(backup, db string) error {
	if backup == "" || db == "" {
		return nil
	}
	if _, err := os.Stat(backup); err != nil {
		return nil
	}
	for _, suffix := range []string{"-wal", "-shm"} {
		_ = os.Remove(db + suffix)
	}
	if err := ReplaceExecutable(backup, db); err != nil {
		return fmt.Errorf("restore the database from %s: %w", backup, err)
	}
	_ = os.Chmod(db, 0o600)
	return nil
}

func spawnPlain(name string, args ...string) *exec.Cmd {
	cmd := executil.Command(name, args...)
	cmd.Stdin, cmd.Stdout, cmd.Stderr = nil, nil, nil
	return cmd
}
