package fleetupdate

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"time"

	"github.com/BryanSant/syre/internal/atomicfile"
	"github.com/BryanSant/syre/internal/release"
	"github.com/BryanSant/syre/internal/running"
	"github.com/BryanSant/syre/internal/selfupdate"
	"github.com/BryanSant/syre/internal/textutil"
)

// --- checking and staging ---------------------------------------------------------

// releaseClient is the client of the release site, made on first use.
func (u *Service) releaseClient() *release.Client {
	u.mu.Lock()
	defer u.mu.Unlock()
	if u.client == nil {
		u.client = release.NewClient("syre-hub/" + textutil.FirstNonBlank(u.hubVersion(), "dev"))
	}
	return u.client
}

// CheckNow asks the loop to check at once.
func (u *Service) CheckNow() {
	select {
	case u.kick <- struct{}{}:
	default:
	}
}

// Run checks for releases and moves machine updates along until ctx ends.
func (u *Service) Run(ctx context.Context) {
	u.mu.Lock()
	u.notesPending = len(u.loadNotes(ctx)) > 0 // notes from before a hub restart
	u.mu.Unlock()
	first := time.NewTimer(updateFirstCheck)
	defer first.Stop()
	tick := time.NewTicker(updateTick)
	defer tick.Stop()
	var next <-chan time.Time
	for {
		select {
		case <-ctx.Done():
			return
		case <-first.C:
			u.check(ctx, false)
			next = time.After(u.checkEvery)
		case <-next:
			u.check(ctx, false)
			next = time.After(u.checkEvery)
		case <-u.kick:
			u.check(ctx, true)
		case <-tick.C:
			u.advanceMachines(ctx)
		}
	}
}

// check reads the latest-release pointer; a newer release is downloaded and the hub
// restarts on it (manual: the user asked, so a skipped version is applied too).
func (u *Service) check(ctx context.Context, manual bool) {
	u.mu.Lock()
	if u.phase == UpdatePhaseRestarting || u.phase == UpdatePhaseDownloading {
		u.mu.Unlock()
		return
	}
	u.phase, u.errText, u.detail = UpdatePhaseChecking, "", ""
	u.mu.Unlock()
	u.Broadcast()

	p, err := u.releaseClient().Latest(ctx)
	now := u.now().UTC()
	u.mu.Lock()
	u.checked = &now
	u.mu.Unlock()
	switch {
	case errors.Is(err, release.ErrNoRelease):
		u.setPhase(UpdatePhaseNoRelease, "", "")
		return
	case err != nil:
		u.setPhase(UpdatePhaseFailed, "", "Could not check for updates: "+err.Error())
		return
	}
	issued, _, _ := u.store.GetSetting(ctx, updateIssuedSetting)
	if prev, perr := strconv.ParseInt(issued, 10, 64); perr == nil && p.Issued.Unix() < prev {
		u.setPhase(UpdatePhaseFailed, "", "The latest-release pointer is older than one seen before; refusing a rolled-back release.")
		return
	}
	_ = u.store.SetSettings(ctx, map[string]string{updateIssuedSetting: strconv.FormatInt(p.Issued.Unix(), 10)})
	u.mu.Lock()
	u.latest = p.Version
	u.mu.Unlock()
	if !release.Newer(p.Version, u.version()) {
		u.setPhase(UpdatePhaseUpToDate, "", "")
		return
	}
	if why := u.hubUnsupported(); why != "" {
		u.setPhase(UpdatePhaseUnsupported, why, "")
		return
	}
	u.mu.Lock()
	freshVersion, freshDetail := u.freshVersion, u.freshDetail
	u.mu.Unlock()
	if freshVersion == p.Version {
		// Already found to need a fresh Syre home: say so again, without staging it.
		u.setPhase(UpdatePhaseUnsupported, freshDetail, "")
		return
	}
	if skip, _, _ := u.store.GetSetting(ctx, updateSkipSetting); !manual && skip == p.Version {
		u.setPhase(UpdatePhaseFailed, "", "Syre "+p.Version+" did not start on the hub before and was rolled back. Use Update now to try again.")
		return
	}
	u.applyRelease(ctx, p.Version)
}

// setPhase moves the hub's own update to phase (progress reset) and broadcasts it.
func (u *Service) setPhase(phase UpdatePhase, detail, errText string) {
	u.mu.Lock()
	u.phase, u.detail, u.errText = phase, detail, errText
	u.done, u.total = 0, 0
	u.mu.Unlock()
	u.Broadcast()
}

// applyRelease stages version and restarts the hub on it.
// A hub a package manager installed is updated through it, but only after the staged
// release has shown it can open this hub's database.
func (u *Service) applyRelease(ctx context.Context, version string) {
	apply := u.applyHub
	if apply == nil {
		apply = u.applyHubBinary
		if exe, err := u.exe(); err == nil {
			if pkg, ok := selfupdate.DetectPackage(exe); ok {
				if !pkg.CanUpgrade() {
					u.setPhase(UpdatePhaseUnsupported, pkg.Manager+" installed Syre; update it with "+pkg.Hint()+".", "")
					return
				}
				apply = func(ctx context.Context, s *stagedRelease) error { return u.applyPackage(ctx, s, pkg) }
			}
		}
	}
	s, err := u.stage(ctx, version, true)
	if err != nil {
		u.setPhase(UpdatePhaseFailed, "", "Could not download Syre "+version+": "+err.Error())
		return
	}
	if err := apply(ctx, s); err != nil {
		if u.needsFreshHome(version, err) {
			return
		}
		u.setPhase(UpdatePhaseFailed, "", "Could not install Syre "+version+": "+err.Error())
	}
}

// needsFreshHome reports whether err says version uses another database schema. If so,
// it remembers the version (later checks do not stage it again) and shows it as
// available but not installable here.
func (u *Service) needsFreshHome(version string, err error) bool {
	var sc *schemaChangeError
	if !errors.As(err, &sc) {
		return false
	}
	u.logger.Warn("not installing Syre "+version+": it needs a fresh Syre home", "reason", sc.Error())
	u.mu.Lock()
	u.freshVersion, u.freshDetail = version, sc.detail()
	u.mu.Unlock()
	u.setPhase(UpdatePhaseUnsupported, sc.detail(), "")
	return true
}

// machinePlatforms returns every machine's platform, to stage its syred archive for.
func (u *Service) machinePlatforms(ctx context.Context) []release.Platform {
	seen := map[string]bool{}
	var out []release.Platform
	if ws, err := u.store.ListWorkers(ctx); err == nil {
		for _, w := range ws {
			p := release.Platform{OS: w.OS, Arch: w.Arch}
			if p.Supported() && !seen[p.String()] {
				seen[p.String()] = true
				out = append(out, p)
			}
		}
	}
	return out
}

// stage downloads and verifies version's SHA256SUMS, the combined archive for the hub's
// platform (withHub) and the syred archive for every machine's platform (only the missing
// ones when the release is already staged), keeping the current and previous version on
// disk.
func (u *Service) stage(ctx context.Context, version string, withHub bool) (*stagedRelease, error) {
	u.mu.Lock()
	if u.staging {
		u.mu.Unlock()
		return nil, errors.New("a download is already running")
	}
	u.staging = true
	s := u.staged
	u.mu.Unlock()
	defer func() {
		u.mu.Lock()
		u.staging = false
		u.mu.Unlock()
	}()
	c := u.releaseClient()
	if s == nil || s.version != version {
		sums, err := c.Sums(ctx, version)
		if err != nil {
			return nil, err
		}
		s = &stagedRelease{version: version, sums: sums, dir: filepath.Join(u.dataDir(), "updates", version), archives: map[string]string{}}
	}
	if err := os.MkdirAll(s.dir, 0o700); err != nil {
		return nil, err
	}
	// One archive to fetch: the hub's combined one (required) or a machine's syred one.
	type fetch struct {
		plat release.Platform
		name string
		hub  bool
	}
	var todo []fetch
	if withHub && s.hub == "" {
		p := release.Platform{OS: runtime.GOOS, Arch: runtime.GOARCH}
		todo = append(todo, fetch{plat: p, name: release.ArchiveName(version, p), hub: true})
	}
	for _, p := range u.machinePlatforms(ctx) {
		if _, ok := s.archives[p.String()]; !ok {
			todo = append(todo, fetch{plat: p, name: release.SyredArchiveName(version, p)})
		}
	}
	var total int64
	if len(todo) > 0 && withHub {
		u.mu.Lock()
		u.phase, u.errText, u.detail = UpdatePhaseDownloading, "", "Downloading Syre "+version
		u.done, u.total = 0, 0
		u.mu.Unlock()
		u.Broadcast()
	}
	var base int64
	for _, f := range todo {
		name := f.name
		hash, ok := s.sums.Sums[name]
		if !ok {
			if f.hub {
				return nil, fmt.Errorf("the release has no %s", name)
			}
			continue // a machine on a platform the release does not ship
		}
		dst := filepath.Join(s.dir, name)
		if have, err := release.FileSHA256(dst); err != nil || have != hash {
			err := c.Download(ctx, version, name, hash, dst, func(done, t int64) {
				if !withHub {
					return
				}
				u.mu.Lock()
				u.done = base + done
				if t > 0 {
					total = max(total, base+t)
					u.total = total
				}
				u.mu.Unlock()
				u.broadcastProgress()
			})
			if err != nil {
				return nil, err
			}
		}
		if fi, err := os.Stat(dst); err == nil {
			base += fi.Size()
		}
		if f.hub {
			s.hub = dst
		} else {
			s.archives[f.plat.String()] = dst
		}
	}
	u.mu.Lock()
	u.staged = s
	u.mu.Unlock()
	u.pruneStaged(version)
	return s, nil
}

// pruneStaged keeps only the staged version and the running one.
func (u *Service) pruneStaged(keep string) {
	dir := filepath.Join(u.dataDir(), "updates")
	entries, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	for _, e := range entries {
		if !e.IsDir() || e.Name() == keep || e.Name() == u.version() || e.Name() == "previous" {
			continue
		}
		_ = os.RemoveAll(filepath.Join(dir, e.Name()))
	}
}

// stagedHubBinary extracts the staged release's syre and checks that it runs here and
// can open this hub's database (its schema is the hub's).
func (u *Service) stagedHubBinary(ctx context.Context, s *stagedRelease) (string, error) {
	plat := release.Platform{OS: runtime.GOOS, Arch: runtime.GOARCH}
	if s.hub == "" {
		return "", fmt.Errorf("no archive staged for %s", plat)
	}
	bin := filepath.Join(s.dir, "hub")
	name := release.ExeName("syre", plat)
	if err := release.ExtractBinaries(s.hub, bin, name); err != nil {
		return "", err
	}
	newBin := filepath.Join(bin, name)
	switch out, err := selfupdate.BinaryVersion(ctx, newBin); {
	case err != nil:
		return "", fmt.Errorf("the new syre does not run here (%w): %s", err, out)
	case !strings.Contains(out, s.version):
		return "", fmt.Errorf("the new syre reports the wrong version (want %s): %s", s.version, out)
	}
	if err := u.sameSchema(ctx, newBin, s.version); err != nil {
		return "", err
	}
	return newBin, nil
}

// applyHubBinary swaps the hub's binary for the staged one and asks runServe to restart.
func (u *Service) applyHubBinary(ctx context.Context, s *stagedRelease) error {
	exe, err := u.exe()
	if err != nil {
		return err
	}
	newBin, err := u.stagedHubBinary(ctx, s)
	if err != nil {
		return err
	}
	name := filepath.Base(newBin)
	prev := filepath.Join(u.dataDir(), "updates", "previous", name)
	if err := selfupdate.SavePrevious(exe, prev); err != nil {
		return fmt.Errorf("keep a copy of the running syre: %w", err)
	}
	if err := atomicfile.ReplaceExecutable(newBin, exe); err != nil {
		return fmt.Errorf("replace %s: %w", exe, err)
	}
	u.mu.Lock()
	host := u.host
	u.mu.Unlock()
	r := &selfupdate.Restarter{Exe: exe, Args: os.Args[1:], Service: host.Service, Home: host.Home}
	if host.Home != "" {
		dir := running.RunDir(host.Home)
		r.Watch = &selfupdate.Watch{
			Version: s.version, Confirm: filepath.Join(dir, "update-ok-hub"), Previous: prev, Target: exe,
			RolledBack: filepath.Join(dir, "update-rolledback-hub"), Kind: running.KindHub, Timeout: selfupdate.WatchTimeout(),
		}
		_ = os.Remove(r.Watch.Confirm)
		// The new hub refreshes what `syre setup` installed besides the binaries (Syre.app's
		// launcher, the desktop entries) once it runs: SetupPendingFile.
		_ = os.WriteFile(SetupPendingFile(host.Home), []byte(s.version+"\n"), 0o600)
	}
	u.requestRestart(r, s.version)
	return nil
}

// sameSchema asks the new binary bin for its database schema checksum. Syre never
// upgrades a database, so a release with another schema cannot open this hub's: it is
// not installed, and the error says what the user does instead.
func (u *Service) sameSchema(ctx context.Context, bin, version string) error {
	got, err := selfupdate.BinarySchema(ctx, bin)
	u.mu.Lock()
	host := u.host
	u.mu.Unlock()
	return schemaChangeErr(version, host.Home, host.SchemaChecksum, got, err)
}

// schemaChangeErr is nil when the new release (its schema checksum got, or the error
// reading it) uses the hub's schema (have); otherwise it says the release needs a fresh
// Syre home.
func schemaChangeErr(version, home, have, got string, err error) error {
	if err != nil {
		return fmt.Errorf("could not read the database schema of Syre %s: %w", version, err)
	}
	if got == have {
		return nil
	}
	if home == "" {
		home = "~/.syre"
	}
	return &schemaChangeError{version: version, home: home}
}

// schemaChangeError: release version uses another database schema than the hub, whose
// Syre home is home.
type schemaChangeError struct {
	version, home string
}

func (e *schemaChangeError) Error() string {
	return fmt.Sprintf("the database schema of Syre %s differs from this hub's, so it cannot open this hub's database; %s",
		e.version, e.remedy())
}

// detail is what the update dialog shows under "Syre <version> is available.".
func (e *schemaChangeError) detail() string {
	why := "It uses a different database schema and cannot open this hub's database, so it is not installed automatically. "
	r := e.remedy()
	return why + strings.ToUpper(r[:1]) + r[1:] + "."
}

// remedy says how the user moves to the release: install it on a fresh Syre home.
func (e *schemaChangeError) remedy() string {
	return fmt.Sprintf("to move to it, install Syre %s, delete your Syre home (%s) and re-run `syre setup`", e.version, e.home)
}

// SetupPendingFile is the marker an update leaves for the new hub: run `syre setup
// --no-open --no-service` once, so the launcher and desktop integration match the new
// binary (the installers always run setup on an upgrade).
func SetupPendingFile(home string) string {
	return filepath.Join(running.RunDir(home), "update-setup-pending")
}

// applyPackage updates a hub a package manager installed through that package manager,
// once the staged release has passed stagedHubBinary: a release with another schema is
// never handed to the package manager (which would leave a binary that refuses the
// hub's database on its next start).
func (u *Service) applyPackage(ctx context.Context, s *stagedRelease, pkg selfupdate.Package) error {
	if _, err := u.stagedHubBinary(ctx, s); err != nil {
		return err
	}
	u.setPhase(UpdatePhaseDownloading, "Updating Syre with "+pkg.Manager, "")
	if _, err := pkg.RunUpgrade(ctx); err != nil {
		return err
	}
	out, err := selfupdate.BinaryVersion(ctx, pkg.Syre)
	if err != nil || !strings.Contains(out, s.version) {
		return fmt.Errorf("%s does not have Syre %s yet (%s); it is tried again later", pkg.Manager, s.version, out)
	}
	u.mu.Lock()
	host := u.host
	u.mu.Unlock()
	u.requestRestart(&selfupdate.Restarter{Exe: pkg.Syre, Args: os.Args[1:], Service: host.Service, Home: host.Home}, s.version)
	return nil
}

// requestRestart shows the hub restarting on version and hands r to runServe.
func (u *Service) requestRestart(r *selfupdate.Restarter, version string) {
	u.logger.Info("restarting the hub on Syre " + version)
	u.setPhase(UpdatePhaseRestarting, "Restarting Syre on "+version, "")
	select {
	case u.restart <- r:
	default:
	}
}
