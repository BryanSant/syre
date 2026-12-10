package worker

import (
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/BryanSant/syre/internal/hubkey"
	"github.com/BryanSant/syre/internal/ids"
	wdeploy "github.com/BryanSant/syre/internal/worker/deploy"
)

// ErrInvalidWorkerID: what was given as a worker id is not one (CheckWorkerID says what
// one looks like and where to find it).
var ErrInvalidWorkerID = errors.New("invalid worker id")

// CheckWorkerID returns nil when id is a worker id (a lower-case UUID), else an error
// wrapping ErrInvalidWorkerID that says what a worker id looks like and where the
// identities of this account keep theirs (stateDir: "" is the default state directory).
func CheckWorkerID(stateDir, id string) error {
	if hubkey.ValidWorkerID(id) {
		return nil
	}
	if stateDir == "" {
		stateDir = defaultStateDir()
	}
	msg := fmt.Sprintf("%v %q: a worker id is a UUID such as 0193a5b2-7c4e-7d1f-9a2b-3c4d5e6f7a8b (not the hub's short m… id). "+
		"Each syred identity on this account keeps its id in the \"id\" field of %s; "+
		"pass that value, --name <name> for a named instance, or --all for every identity",
		ErrInvalidWorkerID, id, filepath.Join(stateDir, "worker-id-<name>-<isolation>"))
	// The content of an identity file (the obvious thing to copy): name the id in it.
	var rec identityRecord
	if json.Unmarshal([]byte(strings.TrimSpace(id)), &rec) == nil && hubkey.ValidWorkerID(rec.ID) {
		msg += fmt.Sprintf(" (that is an identity file's content: its worker id is %s)", rec.ID)
	}
	return &workerIDError{msg: msg}
}

// workerIDError is CheckWorkerID's error: it matches ErrInvalidWorkerID.
type workerIDError struct{ msg string }

func (e *workerIDError) Error() string { return e.msg }
func (e *workerIDError) Unwrap() error { return ErrInvalidWorkerID }

// RemoveAll removes every syred identity installed on this account, of every name and
// every host sharing the home (service registrations, Windows services and the nohup
// daemons a container started): it stops each daemon and removes its registration,
// config and logs, then the per-identity state of every identity file here (credential,
// spool, scrollback, keys, the identity file itself), then the shared files exactly as
// the removal of the last identity does (deployed services, agent hooks, shared state,
// the managed binary, empty syre directories).
func (u *Uninstaller) RemoveAll(ctx context.Context) (UninstallReport, error) {
	var rep UninstallReport
	unlock, err := u.lock(ctx)
	if err != nil {
		return rep, err
	}
	unlocked := false
	releaseLock := func() {
		if !unlocked {
			unlocked = true
			unlock()
		}
	}
	defer releaseLock()

	all, err := u.installed()
	if err != nil {
		return rep, err
	}
	var errs []error
	for _, it := range all {
		rep.Found = true
		u.removeInstalled(ctx, it, &rep, &errs)
	}
	for _, id := range u.identityIDs(all) {
		for _, p := range u.identityState(id) {
			u.removePerIdentityPath(&rep, p, &errs)
		}
		for _, p := range u.identityFilesFor(id) {
			if removed, err := removeIfExists(p); err != nil {
				errs = append(errs, err)
			} else if removed {
				rep.Found = true
				rep.Removed = append(rep.Removed, p)
			}
		}
	}
	u.removeEmptyStateSubdirs(&rep)
	if len(errs) == 0 {
		// Whatever is still here belongs to no identity: shared, and removed only once
		// nothing else remains (an identity that could not be removed keeps it).
		n := len(rep.Removed)
		u.removeSharedIfLast(ctx, &rep, "", releaseLock, &errs)
		if len(rep.Removed) > n {
			rep.Found = true
		}
	}
	return rep, errors.Join(errs...)
}

// identityIDs are the worker ids of the installed daemons in all and of every identity
// file in the state directory, sorted and without repeats.
func (u *Uninstaller) identityIDs(all []installedIdentity) []string {
	var out []string
	for _, it := range all {
		if it.workerID != "" {
			out = append(out, it.workerID)
		}
	}
	if dir := u.stateDir(); dir != "" {
		files, _ := filepath.Glob(filepath.Join(dir, "worker-id-*"))
		for _, p := range files {
			raw, err := os.ReadFile(p)
			if err != nil {
				continue
			}
			var rec identityRecord
			if json.Unmarshal(raw, &rec) == nil && ids.IsUUIDv7(rec.ID) {
				out = append(out, rec.ID)
			}
		}
	}
	slices.Sort(out)
	return slices.Compact(out)
}

// PlanAll is what RemoveAll would do, one "Would remove …" or "Would keep …" line each,
// changing nothing (`syred uninstall --all --dry-run`).
func (u *Uninstaller) PlanAll() ([]string, error) {
	all, err := u.installed()
	if err != nil {
		return nil, err
	}
	var out []string
	would := func(s string) { out = append(out, "Would remove "+s) }
	for _, it := range all {
		switch {
		case it.nohup:
			would("the nohup daemon " + it.label() + " (" + it.config + ")")
		case it.service:
			would("the Windows service for " + it.label())
		default:
			would("the " + serviceKind() + " for " + it.label())
		}
	}
	for _, id := range u.identityIDs(all) {
		for _, p := range append(u.identityState(id), u.identityFilesFor(id)...) {
			if fileExistsPath(p) {
				would(p)
			}
		}
	}
	dir := u.stateDir()
	if dir != "" {
		root := filepath.Join(dir, "deploys")
		if units := wdeploy.Deployments(root); len(units) > 0 {
			if u.KeepDeploys {
				out = append(out, "Would keep the deployed services (--keep-deploys): "+strings.Join(units, ", "))
			} else {
				would("the deployed services " + strings.Join(units, ", "))
			}
		}
	}
	if u.KeepHooks {
		out = append(out, "Would keep the agent hooks (--keep-hooks)")
	} else {
		would("the agent hooks syred added")
	}
	for _, p := range append(u.sharedStateFiles(dir), leftoverIdentityState(dir)...) {
		if fileExistsPath(p) {
			would(p)
		}
	}
	if u.Installer != nil {
		if bin := u.Installer.ManagedBinPath(); bin != "" && fileExistsPath(bin) {
			would("the syred binary " + bin)
		}
	}
	if dir != "" && dirExists(dir) {
		would(dir + " once empty (" + filepath.Join(dir, "machine-id") + " and files syred did not create stay)")
	}
	if len(out) == 0 {
		out = append(out, "Nothing of syred is installed on this account")
	}
	return slices.Compact(out), nil
}
