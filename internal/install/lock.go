package install

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/BryanSant/syre/internal/filelock"
	"github.com/BryanSant/syre/internal/running"
)

// Installing, reinstalling, removing, stopping and starting one syred registration are
// serialized by one lock per registration: <LockDir>/install-<service>.lock, an OS file
// lock (filelock) that dies with its holder. A registration is a service name (the task
// \syred-box, the unit syred-box.service, the label dev.syre.syred.box), and service
// names are per user, not per Syre home: two homes installing the same instance replace
// one registration, so they take the same lock, in a per-user directory (Env.LockDir)
// they share. Every caller goes through the
// Installer methods that take it (Install, InstallService, Uninstall, UninstallSelf,
// UninstallService, ServiceControl.Stop/Start for a syred, StartAndWait's start), so the
// hub's `syred install`, setup's, a user's and an SSH bootstrap's never interleave.
// Interleaved, each one's "end the old daemon, register, start the new one" ends the
// daemon the other just started while that one still holds the local socket the new
// one needs: both exit, and the machine stays offline until the keep-alive restarts it.

// DefaultLockWait bounds how long an operation waits for another one on the same
// registration (an install that stops a Windows service waits up to 30 s for it).
const DefaultLockWait = 2 * time.Minute

// lockPoll is how often a waiting operation tries the lock again.
const lockPoll = 100 * time.Millisecond

// lockOwner is what the holder writes into the lock file: who holds it, and (once an
// install finished) what it installed, so an identical install queued behind it can
// tell its work is done.
type lockOwner struct {
	PID     int       `json:"pid"`
	Command string    `json:"command"`
	Op      string    `json:"op"`
	Since   time.Time `json:"since"`
	// Done is set when the holder's install finished: the spec it installed (specKey)
	// and when.
	DoneKey string    `json:"done_key,omitempty"`
	DoneAt  time.Time `json:"done_at,omitzero"`
}

func (o lockOwner) String() string {
	return fmt.Sprintf("%s (pid %d: %s, since %s)", o.Op, o.PID, o.Command, o.Since.Local().Format(time.RFC3339))
}

// InstallLockPath is the lock of instance's registration in the per-user lock directory
// lockDir (Env.LockDir): it is named after the registration's service name.
func InstallLockPath(lockDir, instance string) string {
	return filepath.Join(lockDir, "install-"+unitBase(instance)+ServiceSuffix()+".lock")
}

// instanceLock is a held registration lock.
type instanceLock struct {
	l     *filelock.Lock
	owner lockOwner
	// waited: another operation held the lock when this one asked; prev is what the
	// last holder wrote.
	waited bool
	prev   lockOwner
}

func (il *instanceLock) release() { il.l.Release() }

// done records that this holder installed key, then releases the lock.
func (il *instanceLock) done(key string) {
	il.owner.DoneKey, il.owner.DoneAt = key, time.Now().UTC()
	if b, err := json.Marshal(il.owner); err == nil {
		_ = il.l.SetOwner(string(b) + "\n")
	}
	il.release()
}

// lockInstance takes instance's registration lock for op, waiting (bounded by
// in.LockWait, and ctx) for another holder, and saying so on in.Out.
func (in *Installer) lockInstance(ctx context.Context, instance, op string) (*instanceLock, error) {
	return in.lockRegistration(ctx, unitBase(instance)+ServiceSuffix(), op)
}

// lockRegistration takes the lock of the registration name (a service name, or a nohup
// daemon's NohupBase) for op.
func (in *Installer) lockRegistration(ctx context.Context, name, op string) (*instanceLock, error) {
	if in.Env.LockDir == "" {
		return nil, errors.New("no per-user directory to lock the syred registration in")
	}
	path := filepath.Join(in.Env.LockDir, "install-"+name+".lock")
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return nil, err
	}
	wait := in.LockWait
	if wait <= 0 {
		wait = DefaultLockWait
	}
	start := time.Now()
	waited := false
	for {
		l, err := filelock.TryLock(path)
		if err == nil {
			il := &instanceLock{l: l, waited: waited}
			_ = json.Unmarshal([]byte(l.Previous()), &il.prev)
			exe, _ := os.Executable()
			il.owner = lockOwner{PID: os.Getpid(), Command: filepath.Base(exe), Op: op, Since: time.Now().UTC()}
			if b, merr := json.Marshal(il.owner); merr == nil {
				_ = l.SetOwner(string(b) + "\n")
			}
			if waited {
				in.printf("The other syred operation finished after %s; going on.\n", time.Since(start).Round(100*time.Millisecond))
			}
			return il, nil
		}
		if !errors.Is(err, filelock.ErrLocked) {
			return nil, fmt.Errorf("lock %s: %w", path, err)
		}
		holder := holderOf(path)
		if !waited {
			waited = true
			in.printf("Waiting for %s to finish before the %s of %s (lock %s)\n", holder, op, name, path)
		}
		if time.Since(start) >= wait {
			return nil, fmt.Errorf("%s of %s: %s still holds %s after %s; let it finish (or end that process) and try again",
				op, name, holder, path, wait)
		}
		t := time.NewTimer(lockPoll)
		select {
		case <-ctx.Done():
			t.Stop()
			return nil, fmt.Errorf("%s of %s: waiting for %s (lock %s): %w", op, name, holder, path, ctx.Err())
		case <-t.C:
		}
	}
}

// RemoveInstallLocks removes the registration lock files in lockDir that nobody holds
// (the last syred of a home is being uninstalled) and returns them. A held one stays:
// its operation is still running. lockDir itself stays: another home's operation may be
// creating a lock in it this instant (macOS fails that open with EINVAL while the
// directory is being removed, Linux with ENOENT). Each
// file is removed while this holds its lock (filelock.Lock.Remove), and a waiter that
// then gets the lock of the removed file notices and locks the path's new file instead
// (filelock.TryLock), so a removal never lets two operations hold "the" lock at once.
func RemoveInstallLocks(lockDir string) []string {
	if lockDir == "" {
		return nil
	}
	paths, _ := filepath.Glob(filepath.Join(lockDir, "install-*.lock"))
	var removed []string
	for _, p := range paths {
		l, err := filelock.TryLock(p)
		if err != nil {
			continue
		}
		if l.Remove() == nil {
			removed = append(removed, p)
		}
	}
	return removed
}

// holderOf describes the holder of the lock at path, from what it wrote.
func holderOf(path string) string {
	var o lockOwner
	if s := filelock.Owner(path); s != "" && json.Unmarshal([]byte(s), &o) == nil && o.PID > 0 {
		return "another syred " + o.String()
	}
	return "another syred install or uninstall"
}

// specKey identifies what an install registers: the same key means the same
// definition and config (the binary, its arguments, the config, whether it starts now,
// and the task's logon type).
func (in *Installer) specKey(kind string, spec Spec) string {
	h := sha256.New()
	for _, s := range []string{kind, spec.Instance, spec.Exe, string(spec.Config), strings.Join(spec.ExtraArgs, "\x00"),
		fmt.Sprint(spec.NoStart, spec.NoLinger, in.Env.Elevated)} {
		h.Write([]byte(s))
		h.Write([]byte{0})
	}
	return hex.EncodeToString(h.Sum(nil))
}

// alreadyDone reports whether an identical install (key) finished while this one
// waited for the lock: then its work is done, and running it again would only end the
// daemon that one just started.
func (il *instanceLock) alreadyDone(key string, askedAt time.Time) bool {
	return il.waited && il.prev.DoneKey == key && !il.prev.DoneAt.Before(askedAt)
}

// syredInstanceOf is the syred instance svc runs, false for a service that is not a
// syred's (the hub's).
func syredInstanceOf(svc running.Service) (string, bool) {
	name := svc.Name
	sfx := ServiceSuffix()
	switch svc.Mechanism {
	case running.Schtasks:
		name = strings.TrimSuffix(strings.TrimPrefix(name, `\`), sfx)
	case running.Systemd:
		name = strings.TrimSuffix(strings.TrimSuffix(name, ".service"), sfx)
	case running.Launchd:
		name = strings.TrimSuffix(name, strings.Replace(sfx, "-", ".", 1))
		rest, ok := strings.CutPrefix(name, LaunchdLabelPrefix)
		if !ok {
			return "", false
		}
		if rest == "" {
			return "", true
		}
		if inst, ok := strings.CutPrefix(rest, "."); ok && inst != "" {
			return inst, true
		}
		return "", false
	case running.WinSvc:
	default:
		return "", false
	}
	if name == BaseName {
		return "", true
	}
	if inst, ok := strings.CutPrefix(name, BaseName+"-"); ok && inst != "" {
		return inst, true
	}
	return "", false
}
