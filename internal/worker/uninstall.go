package worker

import (
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"os"

	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/BryanSant/syre/internal/atomicfile"
	"github.com/BryanSant/syre/internal/config"
	"github.com/BryanSant/syre/internal/executil"
	"github.com/BryanSant/syre/internal/hubkey"
	"github.com/BryanSant/syre/internal/ids"
	"github.com/BryanSant/syre/internal/install"
	"github.com/BryanSant/syre/internal/pathutil"
	"github.com/BryanSant/syre/internal/transferkey"
	"github.com/BryanSant/syre/internal/worker/chat"
	wdeploy "github.com/BryanSant/syre/internal/worker/deploy"
)

// Removing a machine uninstalls syred from it (SYR-AV0YT, SYR-RVNBH). Both the hub
// (running `syred uninstall --worker <id>` over the user's SSH, or locally for its own
// machine) and the daemon itself (on close code 4001, or at start when a removal was
// interrupted) end up in Uninstaller.RemoveIdentity, which removes everything syred
// created for one identity and nothing of any other identity on the same account.
//
// Several hosts can share one home directory (a container, its siblings and its host),
// so ~/.syre, the syred config directory, the managed binary and
// ~/.claude/settings.json are shared. What belongs to an identity is found by worker id,
// never by "the default instance": each installed config (syred*.toml in the config
// directory, and the nohup configs in the state directory) names the worker it runs,
// whose id is in worker-id-<name>-<isolation>. Shared files (hooks, hook-events.jsonl,
// orphaned spools, managed binary, and empty syre directories) go only when no other
// syred identity remains on the account. Foreign files and ~/.syre/machine-id are
// never deleted.

// Uninstaller removes what syred installed for one identity.
type Uninstaller struct {
	Installer *install.Installer
	// StateDir is syred's state directory ("" = ~/.syre or $SYRE_STATE_DIR).
	StateDir string
	// Self is set when the daemon being removed runs the removal: services are removed
	// with the self-safe sequence, and its own nohup process is not signalled.
	Self bool
	// KeepHooks keeps the agent hooks even when no other identity needs them.
	KeepHooks bool
	// KeepDeploys leaves the services syred deployed on this account running when the
	// last identity goes (they are no longer managed by anything; the report says so).
	// Without it they are stopped, disabled and removed with their releases
	// (wdeploy.Decommission).
	KeepDeploys bool
	// LockWait bounds the wait for another removal on this account (default 30 s).
	LockWait time.Duration

	// Test seams; nil uses the real implementation.
	RemoveHooks  func() ([]string, error)
	DropHubGrant func(hubID, workerID string) (path string, changed bool, err error)
	ProcArgs     func(pid int) (string, error)
	Kill         func(pid int) error
	// ServiceConfigs lists this account's native Windows services (--service);
	// RemoveService removes one (self: from inside the daemon it runs).
	ServiceConfigs func() ([]install.InstalledConfig, error)
	RemoveService  func(ctx context.Context, instance string, self bool) error
	// Executable returns the running syred binary path (default os.Executable).
	Executable func() (string, error)
	// OtherRunning reports whether another syred daemon process is running.
	OtherRunning func(binPath string) (bool, error)
	// ScheduleDelete schedules deletion of a locked executable (and optional empty parent
	// dir) after exit on Windows.
	ScheduleDelete func(exePath, emptyDir string) error
	// Decommission stops and removes the deployed services under root (default
	// wdeploy.Decommission with this machine's user manager).
	Decommission func(ctx context.Context, root string) ([]string, error)
}

// UninstallReport says what a removal did.
type UninstallReport struct {
	WorkerID string
	// Found is set when something was installed for the identity.
	Found bool
	// Services counts the service registrations removed (not nohup daemons).
	Services int
	Removed  []string
	Kept     []string
}

// Lines renders the report for a terminal or the hub's audit log.
func (r UninstallReport) Lines() []string {
	var out []string
	for _, s := range r.Removed {
		out = append(out, "Removed "+s)
	}
	for _, s := range r.Kept {
		out = append(out, "Kept "+s)
	}
	switch {
	case r.Found:
	case r.WorkerID == "":
		out = append(out, "Nothing of syred is installed on this account (already removed)")
	default:
		out = append(out, "Nothing installed for syred identity "+r.WorkerID+" (already removed)")
	}
	return out
}

func (u *Uninstaller) stateDir() string {
	if u.StateDir != "" {
		return u.StateDir
	}
	return defaultStateDir()
}

// installedIdentity is one installed daemon found on this account.
type installedIdentity struct {
	workerID string // "" when its identity file is missing
	name     string
	// instance and nohup locate it: a service instance, or a nohup config path.
	instance string
	config   string
	nohup    bool
	// service is a native Windows service (`install --service`), whose config is in
	// %ProgramData%\syre. Install granted the account stop and delete on it, so
	// removing it needs no elevation (SYR-28HHD).
	service bool
}

func (i installedIdentity) label() string {
	if i.name != "" {
		return i.name
	}
	return filepath.Base(i.config)
}

// installed lists every daemon installed on this account (all hosts sharing it).
func (u *Uninstaller) installed() ([]installedIdentity, error) {
	var out []installedIdentity
	dir := u.stateDir()
	configs, err := u.Installer.InstalledConfigs()
	if err != nil {
		return nil, err
	}
	for _, c := range configs {
		cfg, _ := readWorkerConfig(c.Path)
		id, _ := lookupWorkerIDIn(dir, cfg)
		out = append(out, installedIdentity{workerID: id, name: cfg.Name, instance: c.Instance, config: c.Path})
	}
	listServices := u.ServiceConfigs
	if listServices == nil {
		listServices = u.Installer.ServiceConfigs
	}
	services, err := listServices()
	if err != nil {
		return nil, err
	}
	for _, c := range services {
		cfg, _ := readWorkerConfig(c.Path)
		id, _ := lookupWorkerIDIn(dir, cfg)
		out = append(out, installedIdentity{workerID: id, name: cfg.Name, instance: c.Instance, config: c.Path, service: true})
	}
	if dir != "" {
		matches, _ := filepath.Glob(filepath.Join(dir, "syred-nohup-*.toml"))
		for _, p := range matches {
			cfg, _ := readWorkerConfig(p)
			id, _ := lookupWorkerIDIn(dir, cfg)
			out = append(out, installedIdentity{workerID: id, name: cfg.Name, config: p, nohup: true})
		}
	}
	return out, nil
}

// readWorkerConfig reads an installed config the way `syred run` does: over the
// defaults, so an unset isolation is the detected one (a container's identity file is
// worker-id-<name>-container).
func readWorkerConfig(path string) (config.WorkerConfig, error) {
	cfg := config.DefaultWorkerConfig()
	data, err := os.ReadFile(path)
	if err != nil {
		return cfg, err
	}
	err = config.Decode(data, &cfg)
	return cfg, err
}

// RemoveIdentity removes everything syred created for workerID: its service or nohup
// daemon, config and logs, its hub key grant (hubID given), its identity file, credential
// and per-identity state, and shared files (agent hooks, hook-events.jsonl, orphaned
// spools, managed binary, empty syre directories) when no other identity on the
// account remains.
func (u *Uninstaller) RemoveIdentity(ctx context.Context, workerID, hubID string) (UninstallReport, error) {
	rep := UninstallReport{WorkerID: workerID}
	if err := CheckWorkerID(u.StateDir, workerID); err != nil {
		return rep, err
	}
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

	var errs []error
	if hubID != "" && hubkey.ValidHubID(hubID) {
		drop := u.DropHubGrant
		if drop == nil {
			drop = hubkey.Uninstall
		}
		path, changed, err := drop(hubID, workerID)
		switch {
		case err != nil:
			errs = append(errs, fmt.Errorf("remove the hub key: %w", err))
		case changed:
			rep.Found = true
			rep.Removed = append(rep.Removed, "the hub key grant from "+path)
		}
	}

	all, err := u.installed()
	if err != nil {
		return rep, err
	}
	daemonFound := false
	for _, it := range all {
		if it.workerID != workerID {
			continue
		}
		rep.Found, daemonFound = true, true
		u.removeInstalled(ctx, it, &rep, &errs)
	}

	// Per-identity state files (credential, link status, local socket, spool, scrollback).
	for _, p := range u.identityState(workerID) {
		u.removePerIdentityPath(&rep, p, &errs)
	}
	// The transfer grant keys of hubs no identity that remains here is linked to.
	if dir := u.stateDir(); dir != "" {
		removed, err := KeepHubKeys(dir, workerID, "")
		if err != nil {
			errs = append(errs, fmt.Errorf("remove the hub transfer keys: %w", err))
		}
		if len(removed) > 0 {
			rep.Found = true
			rep.Removed = append(rep.Removed, removed...)
		}
	}

	// Per-machine identity file(s) matching workerID (worker-id-<name>-<isolation>).
	// Never touch machine-id or files belonging to other identities.
	identityFileRemoved := false
	for _, p := range u.identityFilesFor(workerID) {
		if removed, err := removeIfExists(p); err != nil {
			errs = append(errs, err)
		} else if removed {
			rep.Found = true
			identityFileRemoved = true
			rep.Removed = append(rep.Removed, p)
		}
	}

	if len(errs) == 0 {
		if p := RemovedMarkerPath(u.stateDir(), workerID); p != "" {
			_ = os.Remove(p)
		}
	}

	// Clean up empty per-identity subdirectories inside stateDir.
	u.removeEmptyStateSubdirs(&rep)

	if (daemonFound || identityFileRemoved) && len(errs) == 0 {
		u.removeSharedIfLast(ctx, &rep, workerID, releaseLock, &errs)
	}
	return rep, errors.Join(errs...)
}

// removeInstalled stops and removes one installed daemon: its nohup process and files,
// or its service registration and logs.
func (u *Uninstaller) removeInstalled(ctx context.Context, it installedIdentity, rep *UninstallReport, errs *[]error) {
	if it.nohup {
		removedLogs, err := u.removeNohup(it)
		if err != nil {
			*errs = append(*errs, err)
			return
		}
		rep.Removed = append(rep.Removed, "the nohup daemon "+it.label()+" ("+it.config+")")
		rep.Removed = append(rep.Removed, removedLogs...)
		return
	}
	var err error
	kind := serviceKind()
	switch {
	case it.service:
		kind = "Windows service"
		err = u.removeService(ctx, it.instance)
	case u.Self:
		err = u.Installer.UninstallSelf(ctx, it.instance)
	default:
		err = u.Installer.Uninstall(ctx, it.instance)
	}
	if err != nil {
		*errs = append(*errs, fmt.Errorf("uninstall %s: %w", it.label(), err))
		return
	}
	rep.Services++
	rep.Removed = append(rep.Removed, "the "+kind+" for "+it.label())
	if !it.service {
		u.removeInstanceLogs(rep, it.instance, errs)
	}
}

func (u *Uninstaller) removePerIdentityPath(rep *UninstallReport, p string, errs *[]error) {
	removed, err := removeIfExists(p)
	if err == nil {
		if removed {
			rep.Found = true
			rep.Removed = append(rep.Removed, p)
		}
		return
	}
	// On Windows, a daemon removing itself may still hold its own socket open until exit.
	if u.Self && runtime.GOOS == "windows" {
		rep.Found = true
		rep.Kept = append(rep.Kept, p+": in use while exiting")
		return
	}
	*errs = append(*errs, err)
}

func (u *Uninstaller) removeInstanceLogs(rep *UninstallReport, instance string, errs *[]error) {
	if u.Installer == nil || u.Installer.Env.LogDir == "" {
		return
	}
	logPath := u.Installer.LogPath(instance)
	for _, p := range []string{logPath, logPath + ".1"} {
		removed, err := removeIfExists(p)
		if err == nil {
			if removed {
				rep.Removed = append(rep.Removed, p)
			}
			continue
		}
		if u.Self && runtime.GOOS == "windows" {
			rep.Kept = append(rep.Kept, p+": in use while exiting")
			continue
		}
		*errs = append(*errs, fmt.Errorf("remove log %s: %w", p, err))
	}
}

func (u *Uninstaller) removeService(ctx context.Context, instance string) error {
	if u.RemoveService != nil {
		return u.RemoveService(ctx, instance, u.Self)
	}
	if u.Self {
		return u.Installer.UninstallServiceSelf(ctx, instance)
	}
	return u.Installer.UninstallService(ctx, instance)
}

// RemoveSharedIfLast removes the agent hooks and shared files/directories unless another
// identity on the account remains (`syred uninstall --name` or `--service`, which
// removes one instance without a worker id).
func (u *Uninstaller) RemoveSharedIfLast(ctx context.Context, rep *UninstallReport) error {
	var errs []error
	u.removeSharedIfLast(ctx, rep, "", nil, &errs)
	return errors.Join(errs...)
}

// otherIdentities returns the sorted, deduplicated labels of all syred identities
// other than workerID still present on this account (installed configs, Windows services,
// nohup configs, or worker-id-* files in stateDir).
func (u *Uninstaller) otherIdentities(workerID string) ([]string, error) {
	all, err := u.installed()
	if err != nil {
		return nil, err
	}
	var others []string
	seenIDs := map[string]bool{}
	for _, it := range all {
		if workerID != "" && it.workerID == workerID {
			continue
		}
		if it.workerID != "" {
			seenIDs[it.workerID] = true
		}
		others = append(others, it.label())
	}
	if dir := u.stateDir(); dir != "" {
		if entries, err := os.ReadDir(dir); err == nil {
			for _, e := range entries {
				if e.IsDir() || !strings.HasPrefix(e.Name(), "worker-id-") {
					continue
				}
				raw, err := os.ReadFile(filepath.Join(dir, e.Name()))
				if err != nil {
					continue
				}
				var rec identityRecord
				if json.Unmarshal(raw, &rec) != nil || !ids.IsUUIDv7(rec.ID) {
					continue
				}
				if (workerID != "" && rec.ID == workerID) || seenIDs[rec.ID] {
					continue
				}
				seenIDs[rec.ID] = true
				others = append(others, strings.TrimPrefix(e.Name(), "worker-id-"))
			}
		}
	}
	slices.Sort(others)
	return slices.Compact(others), nil
}

func (u *Uninstaller) removeSharedIfLast(ctx context.Context, rep *UninstallReport, workerID string, releaseLock func(), errs *[]error) {
	others, err := u.otherIdentities(workerID)
	if err != nil {
		*errs = append(*errs, err)
		return
	}
	deploysRoot := ""
	if dir := u.stateDir(); dir != "" {
		deploysRoot = filepath.Join(dir, "deploys")
	}
	if len(others) > 0 {
		u.keepShared(rep, others, deploysRoot)
		return
	}

	// 0. What syred deployed here: no syred is left to apply, check or roll it back, so
	// it stops unless the person asked to keep it running.
	u.removeDeploys(ctx, rep, deploysRoot, errs)

	// 1. Agent hooks.
	u.removeSharedHooks(rep, errs)

	// 2. Shared syred state files (never machine-id or foreign files).
	dir := u.stateDir()
	u.removeSharedState(rep, dir, errs)

	// 3. Managed syred binary (only if syred installed it and no other syred is running).
	u.removeManagedBinary(rep, errs)

	// 4. Empty syred directories.
	u.removeEmptySyreDirs(rep, dir, releaseLock)
}

// keepShared reports what stays because other identities (others) on this account
// still use it: the deployed services under deploysRoot, the agent hooks, the shared
// files and the syred binary.
func (u *Uninstaller) keepShared(rep *UninstallReport, others []string, deploysRoot string) {
	otherList := strings.Join(others, ", ")
	if units := wdeploy.Deployments(deploysRoot); len(units) > 0 {
		rep.Kept = append(rep.Kept, fmt.Sprintf("the deployed services (%s): still managed by %s on this account", strings.Join(units, ", "), otherList))
	}
	if u.KeepHooks {
		rep.Kept = append(rep.Kept, "the agent hooks (--keep-hooks)")
	} else {
		rep.Kept = append(rep.Kept, "the agent hooks: still used by "+otherList+" on this account")
	}
	rep.Kept = append(rep.Kept, "shared files and syred binary: still used by "+otherList+" on this account")
}

// removeSharedHooks removes the agent hooks, the last syred on this account being
// gone, unless KeepHooks keeps them.
func (u *Uninstaller) removeSharedHooks(rep *UninstallReport, errs *[]error) {
	if u.KeepHooks {
		rep.Kept = append(rep.Kept, "the agent hooks (--keep-hooks)")
		return
	}
	remove := u.RemoveHooks
	if remove == nil {
		home := ""
		if u.Installer != nil {
			home = u.Installer.Env.Home
		}
		remove = func() ([]string, error) {
			r, err := RemoveAgentHooks(home)
			return r.Notes, err
		}
	}
	notes, err := remove()
	if err != nil {
		*errs = append(*errs, fmt.Errorf("remove the agent hooks: %w", err))
	} else if len(notes) > 0 {
		rep.Removed = append(rep.Removed, "the agent hooks, no other syred on this account ("+strings.Join(notes, "; ")+")")
	}
}

// removeSharedState removes the shared syred state files in dir (and the home's hook
// events), the per-identity state left by identities that are gone, and the agent chat
// skills syred installed.
func (u *Uninstaller) removeSharedState(rep *UninstallReport, dir string, errs *[]error) {
	for _, p := range u.sharedStateFiles(dir) {
		if removed, err := removeIfExists(p); err != nil {
			*errs = append(*errs, err)
		} else if removed {
			rep.Removed = append(rep.Removed, p)
		}
	}
	// No identity remains: per-identity state still here is an identity's that is gone
	// (its spool, scrollback, credential, keys), and every hub's transfer key.
	for _, p := range leftoverIdentityState(dir) {
		u.removePerIdentityPath(rep, p, errs)
	}
	// The agent chat skills syred installed (its plugin folder, and the copies in the
	// agy and muse user skill folders; SYR-BPFVN).
	if dir != "" && u.Installer != nil && u.Installer.Env.Home != "" {
		removed, err := chat.RemoveSkillCopies(chat.SkillPluginDir(dir), u.Installer.Env.Home)
		if err != nil {
			*errs = append(*errs, fmt.Errorf("remove the agent chat skills: %w", err))
		}
		rep.Removed = append(rep.Removed, removed...)
	}
}

// sharedStateFiles are the shared syred state files in dir and the home's hook events.
func (u *Uninstaller) sharedStateFiles(dir string) []string {
	var out []string
	if dir != "" {
		out = append(out,
			filepath.Join(dir, "hook-events.jsonl"),
			filepath.Join(dir, "usage-cache.json"),
			filepath.Join(dir, "shell-integration"),
		)
	}
	if u.Installer != nil && u.Installer.Env.Home != "" {
		homeEvents := HookEventsPath(u.Installer.Env.Home)
		if dir == "" || !pathutil.Equal(homeEvents, filepath.Join(dir, "hook-events.jsonl")) {
			out = append(out, homeEvents)
		}
	}
	return out
}

// removeEmptySyreDirs removes syred's directories that are now empty (state subdirs,
// install locks, run, log and config dirs) and finally the state dir itself, calling
// releaseLock first so uninstall.lock doesn't keep it; a state dir that isn't empty is
// reported as kept.
func (u *Uninstaller) removeEmptySyreDirs(rep *UninstallReport, dir string, releaseLock func()) {
	u.removeEmptyStateSubdirs(rep)
	if u.Installer != nil {
		// The registration locks nobody holds (install.InstallLockPath; they are per
		// user, and another home's install takes a new one when it needs it).
		rep.Removed = append(rep.Removed, install.RemoveInstallLocks(u.Installer.Env.LockDir)...)
	}
	if u.Installer != nil && u.Installer.Env.ConfigDir != "" {
		u.removeEmptyStateSubdirs(rep)
		if d := filepath.Join(u.Installer.Env.ConfigDir, "run"); removeEmptyDir(d) {
			rep.Removed = append(rep.Removed, d)
		}
	}
	if u.Installer != nil {
		for _, d := range []string{u.Installer.Env.LogDir, u.Installer.Env.ConfigDir} {
			if d != "" && removeEmptyDir(d) {
				rep.Removed = append(rep.Removed, d)
			}
		}
	}
	if dir != "" {
		// Release uninstall.lock before checking whether stateDir itself is empty.
		if releaseLock != nil {
			releaseLock()
		}
		if removeEmptyDir(dir) {
			rep.Removed = append(rep.Removed, dir)
		} else if dirExists(dir) {
			if fileExistsPath(filepath.Join(dir, "machine-id")) {
				rep.Kept = append(rep.Kept, filepath.Join(dir, "machine-id")+": preserved")
			}
			rep.Kept = append(rep.Kept, dir+": not empty (other files present)")
		}
	}
}

// removeDeploys stops and removes the services syred deployed under root, or with
// KeepDeploys says plainly that they keep running unmanaged.
func (u *Uninstaller) removeDeploys(ctx context.Context, rep *UninstallReport, root string, errs *[]error) {
	if root == "" {
		return
	}
	if u.KeepDeploys {
		if units := wdeploy.Deployments(root); len(units) > 0 {
			rep.Kept = append(rep.Kept, fmt.Sprintf("the deployed services (--keep-deploys): %s keep running, managed by nothing (no health gate, checks or rollback); their releases stay in %s",
				strings.Join(units, ", "), root))
		}
		return
	}
	decommission := u.Decommission
	if decommission == nil {
		decommission = func(ctx context.Context, root string) ([]string, error) {
			return wdeploy.Decommission(ctx, root, "", nil)
		}
	}
	removed, err := decommission(ctx, root)
	rep.Removed = append(rep.Removed, removed...)
	if err != nil {
		*errs = append(*errs, fmt.Errorf("stop the deployed services: %w", err))
	}
}

func (u *Uninstaller) removeManagedBinary(rep *UninstallReport, errs *[]error) {
	if u.Installer == nil {
		return
	}
	managedBin := u.Installer.ManagedBinPath()
	exe := u.currentExecutable()

	if managedBin != "" {
		// Clean up any leftover staged/previous update files alongside managedBin.
		for _, side := range append(atomicfile.AsideFiles(managedBin), managedBin+".new") {
			if removed, err := removeIfExists(side); err == nil && removed {
				rep.Removed = append(rep.Removed, side)
			}
		}
		if fileExistsPath(managedBin) {
			otherRunning := u.OtherRunning
			if otherRunning == nil {
				otherRunning = otherSyredRunning
			}
			running, rerr := otherRunning(managedBin)
			if rerr == nil && running {
				rep.Kept = append(rep.Kept, "the syred binary "+managedBin+": another syred process is still running")
			} else {
				emptyDir := ""
				if strings.EqualFold(filepath.Base(filepath.Dir(managedBin)), "syred") {
					emptyDir = filepath.Dir(managedBin)
				}
				if err := os.Remove(managedBin); err == nil {
					rep.Removed = append(rep.Removed, "the syred binary "+managedBin)
					if emptyDir != "" && removeEmptyDir(emptyDir) {
						rep.Removed = append(rep.Removed, emptyDir)
					}
				} else if !errors.Is(err, os.ErrNotExist) {
					if runtime.GOOS == "windows" || u.ScheduleDelete != nil {
						sched := u.ScheduleDelete
						if sched == nil {
							sched = install.ScheduleDeleteOnExit
						}
						if serr := sched(managedBin, emptyDir); serr == nil {
							rep.Removed = append(rep.Removed, "the syred binary "+managedBin+" (scheduled for deletion on exit)")
						} else {
							rep.Kept = append(rep.Kept, "the syred binary "+managedBin+": in use (delete it manually after exit)")
						}
					} else {
						*errs = append(*errs, fmt.Errorf("remove %s: %w", managedBin, err))
					}
				}
			}
		}
	}

	if exe != "" && (managedBin == "" || !pathutil.Equal(exe, managedBin)) && fileExistsPath(exe) && looksLikeSyredBin(exe) {
		rep.Kept = append(rep.Kept, "the syred binary "+exe+": not installed by syred")
	}
}

func (u *Uninstaller) currentExecutable() string {
	fn := u.Executable
	if fn == nil {
		fn = os.Executable
	}
	exe, err := fn()
	if err != nil || exe == "" {
		return ""
	}
	if r, err := filepath.EvalSymlinks(exe); err == nil {
		exe = r
	}
	return filepath.Clean(exe)
}

func looksLikeSyredBin(path string) bool {
	base := strings.ToLower(filepath.Base(path))
	return base == "syred" || base == "syred.exe" || strings.HasPrefix(base, "syred-")
}

func (u *Uninstaller) removeEmptyStateSubdirs(rep *UninstallReport) {
	dir := u.stateDir()
	if dir == "" {
		return
	}
	for _, sub := range []string{"credentials", "run", "spool", "scrollback", "removed", "hooks", "logs"} {
		p := filepath.Join(dir, sub)
		if removeEmptyDir(p) {
			rep.Removed = append(rep.Removed, p)
		}
	}
}

// identityFilesFor returns all worker-id-* files in stateDir whose persisted ID matches workerID.
func (u *Uninstaller) identityFilesFor(workerID string) []string {
	dir := u.stateDir()
	if dir == "" || workerID == "" {
		return nil
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil
	}
	var out []string
	for _, e := range entries {
		if e.IsDir() || !strings.HasPrefix(e.Name(), "worker-id-") {
			continue
		}
		p := filepath.Join(dir, e.Name())
		raw, err := os.ReadFile(p)
		if err != nil {
			continue
		}
		var rec identityRecord
		if json.Unmarshal(raw, &rec) == nil && rec.ID == workerID {
			out = append(out, p)
		}
	}
	return out
}

// identityState is the per-identity state removal deletes: the credential, link status,
// local socket, outbound spool and terminal scrollback.
func (u *Uninstaller) identityState(workerID string) []string {
	dir := u.stateDir()
	var out []string
	for _, p := range []string{
		CredentialPath(dir, workerID),
		LinkStatusPath(dir, workerID),
		LocalSocketPath(dir, workerID),
		spoolDir(dir, workerID),
		scrollbackDir(dir, workerID),
	} {
		if p != "" {
			out = append(out, p)
		}
	}
	// The transfer channel key pair (SYR-DRQAZ).
	if dir != "" && hubkey.ValidWorkerID(workerID) {
		k := transferkey.DaemonKeyPath(dir, workerID)
		out = append(out, k, k+".pub")
	}
	return out
}

// leftoverIdentityState is the per-identity state in stateDir of any identity: every
// spool, scrollback, credential, link status (and the local socket of its identity),
// removal marker and transfer key pair, and every hub's transfer grant key. Removing the last identity on
// the account removes it all, so an identity that went away without its state (an
// earlier removal that could not delete it) leaves nothing behind.
func leftoverIdentityState(stateDir string) []string {
	if stateDir == "" {
		return nil
	}
	var out []string
	for _, sub := range []string{"spool", "scrollback", "credentials", "removed"} {
		ents, _ := os.ReadDir(filepath.Join(stateDir, sub))
		for _, e := range ents {
			out = append(out, filepath.Join(stateDir, sub, e.Name()))
		}
	}
	runEnts, _ := os.ReadDir(filepath.Join(stateDir, "run"))
	for _, e := range runEnts {
		if id, ok := strings.CutSuffix(e.Name(), ".link.json"); ok && hubkey.ValidWorkerID(id) {
			out = append(out, filepath.Join(stateDir, "run", e.Name()))
			// The socket a daemon of that identity left (it unlinks it when it exits).
			if sock := LocalSocketPath(stateDir, id); sock != "" && fileExistsPath(sock) {
				out = append(out, sock)
			}
		}
	}
	keys, _ := filepath.Glob(filepath.Join(stateDir, "transfer-key-*"))
	out = append(out, keys...)
	for _, id := range transferkey.HubKeyIDs(stateDir) {
		out = append(out, transferkey.HubKeyPath(stateDir, id))
	}
	return out
}

// removeNohup stops a nohup daemon (unless it is this process) and removes its config,
// pid, and log files.
func (u *Uninstaller) removeNohup(it installedIdentity) ([]string, error) {
	stem := strings.TrimSuffix(it.config, filepath.Ext(it.config))
	pidPath := stem + ".pid"
	if !u.Self {
		if raw, err := os.ReadFile(pidPath); err == nil {
			if pid, err := strconv.Atoi(strings.TrimSpace(string(raw))); err == nil && pid > 0 {
				procArgs := u.ProcArgs
				if procArgs == nil {
					procArgs = psArgs
				}
				// Only a syred run from this very config: the pid may have been reused.
				if args, err := procArgs(pid); err == nil && strings.Contains(args, "syred") && strings.Contains(args, stem+".toml") {
					kill := u.Kill
					if kill == nil {
						kill = terminate
					}
					if err := kill(pid); err != nil {
						return nil, fmt.Errorf("stop the nohup daemon %s (pid %d): %w", it.label(), pid, err)
					}
				}
			}
		}
	}
	for _, p := range []string{stem + ".toml", pidPath} {
		if _, err := removeIfExists(p); err != nil {
			return nil, err
		}
	}
	var removedLogs []string
	for _, p := range []string{stem + ".log", stem + ".log.1"} {
		if removed, err := removeIfExists(p); err != nil {
			return removedLogs, err
		} else if removed {
			removedLogs = append(removedLogs, p)
		}
	}
	return removedLogs, nil
}

func psArgs(pid int) (string, error) {
	out, err := executil.Command("ps", "-p", strconv.Itoa(pid), "-o", "args=").Output()
	return strings.TrimSpace(string(out)), err
}

func terminate(pid int) error {
	p, err := os.FindProcess(pid)
	if err != nil {
		return err
	}
	return p.Signal(syscall.SIGTERM)
}

func serviceKind() string {
	switch runtime.GOOS {
	case "darwin":
		return "LaunchAgent"
	case "windows":
		return "scheduled task"
	}
	return "systemd user unit"
}

func removeIfExists(p string) (bool, error) {
	if st, err := os.Lstat(p); err == nil && st.IsDir() {
		return true, os.RemoveAll(p)
	}
	err := os.Remove(p)
	if err == nil {
		return true, nil
	}
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	return false, err
}

// removeEmptyDir removes dir only if it exists and is empty.
func removeEmptyDir(dir string) bool {
	if !dirExists(dir) {
		return false
	}
	return os.Remove(dir) == nil
}

func dirExists(p string) bool {
	st, err := os.Stat(p)
	return err == nil && st.IsDir()
}

func fileExistsPath(p string) bool {
	_, err := os.Lstat(p)
	return err == nil
}

// lockStale is when a leftover lock (a removal that crashed) is ignored.
const lockStale = 2 * time.Minute

// lock serializes removals on this account: the hub's `syred uninstall` and the
// daemon's own removal on 4001 can run at the same moment.
func (u *Uninstaller) lock(ctx context.Context) (func(), error) {
	dir := u.stateDir()
	if dir == "" {
		return func() {}, nil
	}
	createdDir := !dirExists(dir)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	path := filepath.Join(dir, "uninstall.lock")
	wait := u.LockWait
	if wait <= 0 {
		wait = 30 * time.Second
	}
	deadline := time.Now().Add(wait)
	for {
		f, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
		if err == nil {
			fmt.Fprintf(f, "%d\n", os.Getpid())
			_ = f.Close()
			return func() {
				_ = os.Remove(path)
				if createdDir {
					_ = os.Remove(dir) // only if still empty
				}
			}, nil
		}
		if !errors.Is(err, os.ErrExist) {
			return nil, err
		}
		if fi, err := os.Stat(path); err == nil && time.Since(fi.ModTime()) > lockStale {
			_ = os.Remove(path)
			continue
		}
		if time.Now().After(deadline) {
			return nil, fmt.Errorf("another syred removal is running (%s)", path)
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(100 * time.Millisecond):
		}
	}
}

// RemovedMarkerPath is the marker a daemon writes when the hub removes it, before it
// uninstalls itself: if that removal is interrupted, the daemon finishes it when it
// next starts. `syred install` and `syred hub-key add` (adding the machine
// again) clear it.
func RemovedMarkerPath(stateDir, workerID string) string {
	if stateDir == "" {
		stateDir = defaultStateDir()
	}
	if stateDir == "" || !hubkey.ValidWorkerID(workerID) {
		return ""
	}
	return filepath.Join(stateDir, "removed", workerID)
}

// WriteRemovedMarker records that the hub removed workerID (hubID, if attached over the
// local socket, so the restarted daemon can also drop that hub's key grant).
func WriteRemovedMarker(stateDir, workerID, hubID string) error {
	p := RemovedMarkerPath(stateDir, workerID)
	if p == "" {
		return nil
	}
	if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
		return err
	}
	return os.WriteFile(p, []byte(hubID+"\n"), 0o600)
}

// ReadRemovedMarker reports whether workerID was removed, and by which hub.
func ReadRemovedMarker(stateDir, workerID string) (hubID string, removed bool) {
	p := RemovedMarkerPath(stateDir, workerID)
	if p == "" {
		return "", false
	}
	raw, err := os.ReadFile(p)
	if err != nil {
		return "", false
	}
	return strings.TrimSpace(string(raw)), true
}

// ClearRemovedMarker forgets a removal (the machine is being added again).
func ClearRemovedMarker(stateDir, workerID string) {
	if p := RemovedMarkerPath(stateDir, workerID); p != "" {
		_ = os.Remove(p)
	}
}
