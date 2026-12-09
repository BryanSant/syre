package controller

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/BryanSant/syre/internal/atomicfile"
	"github.com/BryanSant/syre/internal/cause"
	"github.com/BryanSant/syre/internal/fleet"
	"github.com/BryanSant/syre/internal/hubchat"
	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/release"
	"github.com/BryanSant/syre/internal/running"
	"github.com/BryanSant/syre/internal/selfupdate"
	"github.com/BryanSant/syre/internal/store"
	"github.com/BryanSant/syre/internal/textutil"
)

// updatePart is the Hub state of self-update.
type updatePart struct {
	// version is reported by per-chat MCP servers (and is what machines update to).
	version string
	// updates is the self-update state.
	updates *updateMgr
}

// init creates the self-update state and registers its machine messages and link
// hooks: a (re)connected syred's version, and the queued sends of a machine that is
// current.
func (p *updatePart) init(h *Hub) {
	p.updates = newUpdateMgr(h)
	h.dispatch.Handle(protocol.MsgWorkerUpdateStatus, h.onConn(func(ctx context.Context, wc *workerConn, env protocol.Envelope) {
		h.updates.onStatus(ctx, wc, env)
	}))
	h.dispatch.Handle(protocol.MsgWorkerUpdateChunkRequest, h.onConn(func(_ context.Context, wc *workerConn, env protocol.Envelope) {
		h.updates.onChunkRequest(wc, env)
	}))
	h.dispatch.watchAs(partUpdate, "", fleet.Watcher{
		Linked:  h.onLinked(func(ctx context.Context, wc *workerConn) { h.updates.onWorkerHello(ctx, wc, wc.version) }),
		Current: h.onCurrent(func(ctx context.Context, wc *workerConn) { h.updates.onWorkerCurrent(ctx, wc) }),
	})
}

// Mandatory self-update (SYR-6CE34). The hub finds a newer release on syre.dev (the
// signed latest-release pointer), downloads and verifies it, and restarts itself on it at
// once: a hub restart interrupts nothing, since agent sessions live in syred, the spool
// covers the link and browsers reconnect. Every syred whose version then differs from
// the hub's is closed to new work (prompts for its chats wait in the hub) and updated as
// soon as it is idle, or at the deadline: it pulls the archive from the hub over its link,
// verifies it with the release key built into it, stops its turns cleanly and restarts.
// Interrupted chats resume with a note saying what was cut off.
//
// Decisions (SYR-6CE34): no drain and no two daemon generations; the hub updates at once
// (the quiet window is for syreds).

// MsgUpdateStatus (hub → browser) carries UpdateStatus whenever it changes.
const MsgUpdateStatus = "update.status"

// UpdatePhase is where the hub is in its own update (UpdateStatus.Phase).
type UpdatePhase string

const (
	UpdatePhaseIdle        UpdatePhase = "idle"
	UpdatePhaseChecking    UpdatePhase = "checking"
	UpdatePhaseUpToDate    UpdatePhase = "up_to_date"
	UpdatePhaseNoRelease   UpdatePhase = "no_release"
	UpdatePhaseDownloading UpdatePhase = "downloading"
	UpdatePhaseRestarting  UpdatePhase = "restarting"
	UpdatePhaseFailed      UpdatePhase = "failed"
	// UpdatePhaseUnsupported: a newer release exists but this hub cannot install it
	// itself (a development build, a system package); Detail says how.
	UpdatePhaseUnsupported UpdatePhase = "unsupported"
)

// MachineUpdateState is where one machine is in a fleet update (UpdateMachine.State).
type MachineUpdateState string

const (
	MachineUpdateCurrent     MachineUpdateState = "current"
	MachineUpdateWaiting     MachineUpdateState = "waiting"
	MachineUpdateUpdating    MachineUpdateState = "updating"
	MachineUpdateRestarting  MachineUpdateState = "restarting"
	MachineUpdateFailed      MachineUpdateState = "failed"
	MachineUpdateUnsupported MachineUpdateState = "unsupported"
	MachineUpdateOffline     MachineUpdateState = "offline"
)

// Update settings (settings table).
const (
	updateDeadlineSetting   = "update.deadline_minutes"
	updateAutoResumeSetting = "update.auto_resume"
	updateWindowSetting     = "update.window" // "<version> <RFC3339>": when machines became outdated
	updateNotesSetting      = "update.notes"  // JSON chat id → note (interrupted chats)
	updateSkipSetting       = "update.skip"   // a version that rolled back: not applied again automatically
	updateIssuedSetting     = "update.issued" // the newest pointer issue time seen (rollback protection)
)

// Defaults and bounds.
const (
	defaultUpdateDeadline = 10 * time.Minute
	maxUpdateDeadline     = 24 * time.Hour
	updateCheckEvery      = 6 * time.Hour
	updateFirstCheck      = 30 * time.Second
	updateTick            = 3 * time.Second
	updateRetryAfter      = 15 * time.Minute
	// updateRestartWait: how long a machine that restarted for an update may take to come
	// back before it counts as failed.
	updateRestartWait = 4 * time.Minute
	maxQueuedPerChat  = 20
	updateChunkMax    = 1 << 20
)

// UpdateHost is what the hub needs to know about its own process to update it.
type UpdateHost struct {
	// Home is the Syre home (its run/ directory holds the confirm and rollback markers).
	Home string
	// DataDir holds staged releases (<DataDir>/updates/).
	DataDir string
	// Service runs the hub (nil: started by hand).
	Service *running.Service
	// SchemaChecksum is the database schema this hub's build uses (sqlite.SchemaChecksum).
	// A release reporting another one cannot open this database and is not installed.
	SchemaChecksum string
}

// UpdateMachine is one machine's update state in UpdateStatus.
type UpdateMachine struct {
	WorkerID string             `json:"worker_id"`
	SID      string             `json:"sid,omitempty"`
	Name     string             `json:"name"`
	Version  string             `json:"version"`
	State    MachineUpdateState `json:"state"`
	Detail   string             `json:"detail,omitempty"`
	// Busy summarises what an update would interrupt now.
	Chats int `json:"chats"`
	Tasks int `json:"tasks"`
	Jobs  int `json:"jobs"`
	// Done/Total: download progress.
	Done  int64 `json:"done,omitzero"`
	Total int64 `json:"total,omitzero"`
	// Queued counts prompts waiting for the machine to come back.
	Queued int `json:"queued,omitzero"`
}

// UpdateSettings are the user's update settings.
type UpdateSettings struct {
	DeadlineMinutes int  `json:"deadline_minutes"`
	AutoResume      bool `json:"auto_resume"`
}

// UpdateStatus is GET /api/update and the update.status message.
type UpdateStatus struct {
	// Rev grows with every change: a client keeps the newest it saw (a request's answer
	// can arrive after a newer pushed status).
	Rev       uint64      `json:"rev"`
	Current   string      `json:"current"`
	Latest    string      `json:"latest,omitempty"`
	Available bool        `json:"available"`
	Phase     UpdatePhase `json:"phase"`
	Detail    string      `json:"detail,omitempty"`
	Error     string      `json:"error,omitempty"`
	CheckedAt *time.Time  `json:"checked_at,omitempty"`
	NotesURL  string      `json:"notes_url,omitempty"`
	Done      int64       `json:"done,omitzero"`
	Total     int64       `json:"total,omitzero"`
	// Updatable: this hub can update itself.
	Updatable bool `json:"updatable"`
	// Deadline is when busy machines are updated anyway.
	Deadline *time.Time      `json:"deadline,omitempty"`
	Machines []UpdateMachine `json:"machines"`
	Settings UpdateSettings  `json:"settings"`
}

type stagedRelease struct {
	version string
	sums    release.Signed
	dir     string
	// hub: the staged combined archive (syre and syred) for the hub's own platform; ""
	// until the hub's update stages it.
	hub string
	// archives: platform ("linux_amd64") → staged daemon-only (syred) archive path.
	archives map[string]string
}

type machineUpdate struct {
	state       MachineUpdateState
	detail      string
	done, total int64
	since       time.Time
	retryAt     time.Time
	version     string // the version this state is about
	// forced: Update now asked for this machine; it starts without waiting for idle
	// (once: cleared when it starts).
	forced bool
}

type queuedSend struct {
	chatID string
	req    hubchat.SendRequest
	cause  store.Cause
}

// updateMgr is the hub's self-update state.
type updateMgr struct {
	h *Hub

	mu       sync.Mutex
	host     UpdateHost
	client   *release.Client
	phase    UpdatePhase
	detail   string
	errText  string
	latest   string
	checked  *time.Time
	done     int64
	total    int64
	staged   *stagedRelease
	staging  bool
	machines map[string]*machineUpdate
	queued   map[string][]queuedSend // worker id → prompts waiting for it
	stopped  map[string]bool         // task ids an update stopped
	// notesPending: some interrupted chat may wait to resume (update.notes is set).
	notesPending bool
	kick         chan struct{}
	// now and checkEvery are replaced by tests.
	now        func() time.Time
	checkEvery time.Duration
	// restart receives the restart of the hub process (runServe acts on it).
	restart chan *selfupdate.Restarter
	// applyHub replaces the hub's own update in tests.
	applyHub func(ctx context.Context, s *stagedRelease) error
	// exe is the running hub binary (tests replace it).
	exe func() (string, error)
	// lastBroadcast throttles progress broadcasts; rev numbers the statuses.
	lastBroadcast time.Time
	rev           uint64
	// freshVersion is a release found to use another database schema, and freshDetail
	// what the update status says about it. Both checksums are fixed for this process's
	// lifetime, so the answer cannot change: no check stages or tests it again.
	freshVersion string
	freshDetail  string
}

func newUpdateMgr(h *Hub) *updateMgr {
	return &updateMgr{
		h:          h,
		phase:      UpdatePhaseIdle,
		machines:   map[string]*machineUpdate{},
		queued:     map[string][]queuedSend{},
		stopped:    map[string]bool{},
		kick:       make(chan struct{}, 1),
		now:        time.Now,
		checkEvery: updateCheckEvery,
		restart:    make(chan *selfupdate.Restarter, 1),
		exe:        selfupdate.Executable,
	}
}

// ConfigureUpdates tells the hub how it runs, so it can update itself (the serve command
// calls it before serving).
func (s *Server) ConfigureUpdates(host UpdateHost) {
	u := s.hub.updates
	u.mu.Lock()
	u.host = host
	u.mu.Unlock()
}

// RestartRequested delivers the restart an update asked for: the caller shuts the hub
// down and runs it.
func (s *Server) RestartRequested() <-chan *selfupdate.Restarter { return s.hub.updates.restart }

// UpdateStarted runs once the hub listens: it confirms the version to a rollback watch
// and reports a rollback an earlier update ended in.
func (s *Server) UpdateStarted() { s.hub.updates.started() }

func (u *updateMgr) version() string { return release.Normalize(u.h.version) }

func (u *updateMgr) runDir() string {
	u.mu.Lock()
	defer u.mu.Unlock()
	if u.host.Home == "" {
		return ""
	}
	return running.RunDir(u.host.Home)
}

func (u *updateMgr) started() {
	dir := u.runDir()
	if dir == "" {
		return
	}
	if rb, ok := selfupdate.TakeRollBack(filepath.Join(dir, "update-rolledback-hub")); ok {
		u.h.logger.Warn("an update of the hub did not start and was rolled back", "version", rb.Version, "reason", rb.Reason)
		_ = u.h.store.SetSettings(u.h.ctx, map[string]string{updateSkipSetting: rb.Version})
		u.mu.Lock()
		u.phase, u.errText = UpdatePhaseFailed, "Syre "+rb.Version+" did not start on the hub ("+rb.Reason+"); it was rolled back. Use Update now to try again."
		u.mu.Unlock()
	}
	_ = selfupdate.Confirm(filepath.Join(dir, "update-ok-hub"), u.version())
}

// settings reads the update settings.
func (u *updateMgr) settings(ctx context.Context) UpdateSettings {
	saved, _ := u.h.store.GetAllSettings(ctx)
	st := UpdateSettings{DeadlineMinutes: int(defaultUpdateDeadline / time.Minute), AutoResume: true}
	if n, err := strconv.Atoi(saved[updateDeadlineSetting]); err == nil && n >= 0 {
		st.DeadlineMinutes = n
	}
	if saved[updateAutoResumeSetting] == "false" {
		st.AutoResume = false
	}
	return st
}

func (u *updateMgr) setSettings(ctx context.Context, st UpdateSettings) error {
	if st.DeadlineMinutes < 0 || time.Duration(st.DeadlineMinutes)*time.Minute > maxUpdateDeadline {
		return fmt.Errorf("deadline_minutes must be between 0 and %d", int(maxUpdateDeadline/time.Minute))
	}
	return u.h.store.SetSettings(ctx, map[string]string{
		updateDeadlineSetting:   strconv.Itoa(st.DeadlineMinutes),
		updateAutoResumeSetting: strconv.FormatBool(st.AutoResume),
	})
}

// --- status ------------------------------------------------------------------------

// hubUpdatable says whether this hub can install a release itself ("" when it can).
func (u *updateMgr) hubUnsupported() string {
	if !release.Updatable(u.h.version) {
		return "This hub is a development build (" + textutil.FirstNonBlank(u.h.version, "dev") + "); update it from source."
	}
	exe, err := u.exe()
	if err != nil {
		return err.Error()
	}
	if pkg, ok := selfupdate.DetectPackage(exe); ok && !pkg.CanUpgrade() {
		return pkg.Manager + " installed Syre; update it with " + pkg.Hint() + "."
	}
	return ""
}

// Status returns the current update status.
func (u *updateMgr) Status(ctx context.Context) UpdateStatus {
	st := u.settings(ctx)
	workers, _ := u.h.store.ListWorkers(ctx)
	busy := u.busyByWorker(ctx)
	u.mu.Lock()
	defer u.mu.Unlock()
	out := UpdateStatus{
		Rev:       u.rev,
		Current:   u.version(),
		Latest:    u.latest,
		Phase:     u.phase,
		Detail:    u.detail,
		Error:     u.errText,
		CheckedAt: u.checked,
		Done:      u.done,
		Total:     u.total,
		Settings:  st,
		Machines:  []UpdateMachine{},
	}
	out.Available = u.latest != "" && release.Newer(u.latest, out.Current)
	out.Updatable = release.Updatable(u.h.version)
	if v := u.latest; v != "" {
		out.NotesURL = "https://github.com/BryanSant/syre/releases/tag/v" + v
	}
	if dl := u.deadlineLocked(ctx, st); dl != nil {
		out.Deadline = dl
	}
	for _, w := range workers {
		m := UpdateMachine{WorkerID: w.ID, SID: w.SID, Name: w.Name, Version: release.Normalize(w.Version), State: MachineUpdateCurrent}
		b := busy[w.ID]
		m.Chats, m.Tasks, m.Jobs = b.chats, b.tasks, b.jobs
		if mu := u.machines[w.ID]; mu != nil {
			m.State, m.Detail, m.Done, m.Total = mu.state, mu.detail, mu.done, mu.total
		} else if !u.h.IsWorkerConnected(w.ID) {
			m.State = MachineUpdateOffline
		}
		m.Queued = len(u.queued[w.ID])
		out.Machines = append(out.Machines, m)
	}
	sort.Slice(out.Machines, func(i, j int) bool { return out.Machines[i].Name < out.Machines[j].Name })
	return out
}

func (u *updateMgr) broadcast() {
	u.mu.Lock()
	u.lastBroadcast = u.now()
	u.rev++
	u.mu.Unlock()
	ctx, cancel := context.WithTimeout(u.h.ctx, 5*time.Second)
	defer cancel()
	u.h.broadcastJSON(MsgUpdateStatus, u.Status(ctx))
}

// broadcastProgress broadcasts at most twice a second.
func (u *updateMgr) broadcastProgress() {
	u.mu.Lock()
	recent := u.now().Sub(u.lastBroadcast) < 500*time.Millisecond
	u.mu.Unlock()
	if !recent {
		u.broadcast()
	}
}

// --- checking and staging ---------------------------------------------------------

func (u *updateMgr) releaseClient() *release.Client {
	u.mu.Lock()
	defer u.mu.Unlock()
	if u.client == nil {
		u.client = release.NewClient("syre-hub/" + textutil.FirstNonBlank(u.h.version, "dev"))
	}
	return u.client
}

// CheckNow asks the loop to check at once.
func (u *updateMgr) CheckNow() {
	select {
	case u.kick <- struct{}{}:
	default:
	}
}

// loop checks for releases and moves machine updates along until ctx ends.
func (u *updateMgr) loop(ctx context.Context) {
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
func (u *updateMgr) check(ctx context.Context, manual bool) {
	u.mu.Lock()
	if u.phase == UpdatePhaseRestarting || u.phase == UpdatePhaseDownloading {
		u.mu.Unlock()
		return
	}
	u.phase, u.errText, u.detail = UpdatePhaseChecking, "", ""
	u.mu.Unlock()
	u.broadcast()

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
	issued, _, _ := u.h.store.GetSetting(ctx, updateIssuedSetting)
	if prev, perr := strconv.ParseInt(issued, 10, 64); perr == nil && p.Issued.Unix() < prev {
		u.setPhase(UpdatePhaseFailed, "", "The latest-release pointer is older than one seen before; refusing a rolled-back release.")
		return
	}
	_ = u.h.store.SetSettings(ctx, map[string]string{updateIssuedSetting: strconv.FormatInt(p.Issued.Unix(), 10)})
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
	if skip, _, _ := u.h.store.GetSetting(ctx, updateSkipSetting); !manual && skip == p.Version {
		u.setPhase(UpdatePhaseFailed, "", "Syre "+p.Version+" did not start on the hub before and was rolled back. Use Update now to try again.")
		return
	}
	u.applyRelease(ctx, p.Version)
}

func (u *updateMgr) setPhase(phase UpdatePhase, detail, errText string) {
	u.mu.Lock()
	u.phase, u.detail, u.errText = phase, detail, errText
	u.done, u.total = 0, 0
	u.mu.Unlock()
	u.broadcast()
}

// applyRelease stages version and restarts the hub on it.
// A hub a package manager installed is updated through it, but only after the staged
// release has shown it can open this hub's database.
func (u *updateMgr) applyRelease(ctx context.Context, version string) {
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
func (u *updateMgr) needsFreshHome(version string, err error) bool {
	var sc *schemaChangeError
	if !errors.As(err, &sc) {
		return false
	}
	u.h.logger.Warn("not installing Syre "+version+": it needs a fresh Syre home", "reason", sc.Error())
	u.mu.Lock()
	u.freshVersion, u.freshDetail = version, sc.detail()
	u.mu.Unlock()
	u.setPhase(UpdatePhaseUnsupported, sc.detail(), "")
	return true
}

// machinePlatforms returns every machine's platform, to stage its syred archive for.
func (u *updateMgr) machinePlatforms(ctx context.Context) []release.Platform {
	seen := map[string]bool{}
	var out []release.Platform
	if ws, err := u.h.store.ListWorkers(ctx); err == nil {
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

func (u *updateMgr) dataDir() string {
	u.mu.Lock()
	defer u.mu.Unlock()
	if u.host.DataDir != "" {
		return u.host.DataDir
	}
	return filepath.Join(os.TempDir(), "syre-updates")
}

// stage downloads and verifies version's SHA256SUMS, the combined archive for the hub's
// platform (withHub) and the syred archive for every machine's platform (only the missing
// ones when the release is already staged), keeping the current and previous version on
// disk.
func (u *updateMgr) stage(ctx context.Context, version string, withHub bool) (*stagedRelease, error) {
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
		u.broadcast()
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
func (u *updateMgr) pruneStaged(keep string) {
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
func (u *updateMgr) stagedHubBinary(ctx context.Context, s *stagedRelease) (string, error) {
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
	if out, err := selfupdate.BinaryVersion(ctx, newBin); err != nil || !strings.Contains(out, s.version) {
		return "", fmt.Errorf("the new syre does not run here (%w): %s", err, out)
	}
	if err := u.sameSchema(ctx, newBin, s.version); err != nil {
		return "", err
	}
	return newBin, nil
}

// applyHubBinary swaps the hub's binary for the staged one and asks runServe to restart.
func (u *updateMgr) applyHubBinary(ctx context.Context, s *stagedRelease) error {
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
func (u *updateMgr) sameSchema(ctx context.Context, bin, version string) error {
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
func (u *updateMgr) applyPackage(ctx context.Context, s *stagedRelease, pkg selfupdate.Package) error {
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

func (u *updateMgr) requestRestart(r *selfupdate.Restarter, version string) {
	u.h.logger.Info("restarting the hub on Syre " + version)
	u.setPhase(UpdatePhaseRestarting, "Restarting Syre on "+version, "")
	select {
	case u.restart <- r:
	default:
	}
}

// --- machines ------------------------------------------------------------------------

type busyCount struct{ chats, tasks, jobs int }

func (b busyCount) idle() bool { return b.chats == 0 && b.tasks == 0 && b.jobs == 0 }

// busyByWorker counts, per machine, the running turns, terminal tasks and background
// jobs an update would interrupt.
func (u *updateMgr) busyByWorker(ctx context.Context) map[string]busyCount {
	out := map[string]busyCount{}
	for id, n := range u.h.ptyTaskCounts() {
		b := out[id]
		b.tasks = n
		out[id] = b
	}
	if ws, err := u.h.store.ListWorkers(ctx); err == nil {
		for _, w := range ws {
			sessions, err := u.h.store.ListChatSessionsByWorker(ctx, w.ID)
			if err != nil {
				continue
			}
			for _, cs := range sessions {
				if cs.Status == protocol.ChatStatusWorking || cs.Status == protocol.ChatStatusAwaitingDecision {
					b := out[w.ID]
					b.chats++
					out[w.ID] = b
				}
			}
		}
	}
	for _, a := range u.h.activityList() {
		if a.ChatID == "" || a.WorkerID == "" {
			continue
		}
		running := 0
		for _, j := range a.Nodes {
			if j.Kind != protocol.NodeServer && !j.Finished() && j.State != protocol.NodeIdle {
				running++
			}
		}
		if running > 0 {
			b := out[a.WorkerID]
			b.jobs += running
			out[a.WorkerID] = b
		}
	}
	return out
}

// deadlineLocked is when busy machines are updated anyway (nil when no machine waits).
func (u *updateMgr) deadlineLocked(ctx context.Context, st UpdateSettings) *time.Time {
	waiting := false
	for _, m := range u.machines {
		if m.state == MachineUpdateWaiting {
			waiting = true
			break
		}
	}
	if !waiting {
		return nil
	}
	start := u.windowStart(ctx)
	dl := start.Add(time.Duration(st.DeadlineMinutes) * time.Minute)
	return &dl
}

// windowStart is when the current update window began: persisted, so a hub restart does
// not postpone the deadline.
func (u *updateMgr) windowStart(ctx context.Context) time.Time {
	window, _, _ := u.h.store.GetSetting(ctx, updateWindowSetting)
	v, at, ok := strings.Cut(window, " ")
	if ok && v == u.version() {
		if t, err := time.Parse(time.RFC3339, at); err == nil {
			return t
		}
	}
	now := u.now().UTC()
	_ = u.h.store.SetSettings(ctx, map[string]string{updateWindowSetting: u.version() + " " + now.Format(time.RFC3339)})
	return now
}

// machineOutdated reports whether a connected syred of version must update to the hub's.
func (u *updateMgr) machineOutdated(version string) bool {
	hv := u.version()
	return release.Updatable(u.h.version) && release.Updatable(version) && release.Normalize(version) != hv
}

// onWorkerHello records a (re)connected syred's version. It runs on the hello path, so
// it only updates memory; the broadcast goes in the background.
func (u *updateMgr) onWorkerHello(_ context.Context, wc *workerConn, version string) {
	u.mu.Lock()
	m := u.machines[wc.id]
	changed := false
	if !u.machineOutdated(version) {
		if m != nil {
			delete(u.machines, wc.id)
			changed = true
			u.h.logger.Info("machine is on the hub's version", "worker_id", wc.id, "version", version)
		}
	} else if m == nil || m.version != u.version() {
		u.machines[wc.id] = &machineUpdate{state: MachineUpdateWaiting, since: u.now(), version: u.version()}
		changed = true
	} else if m.state == MachineUpdateRestarting || m.state == MachineUpdateUpdating {
		// It came back on the old version: the update did not take.
		m.state, m.detail, m.retryAt = MachineUpdateFailed, "syred came back on "+version+"; the update is retried later", u.now().Add(updateRetryAfter)
		changed = true
	}
	u.mu.Unlock()
	if changed {
		u.h.goBackground(func(context.Context) { u.broadcast() })
	}
}

// onWorkerCurrent runs once a machine's replay is done: on the hub's version it gets
// what waited for it (queued prompts, interrupted chats to resume), in the background.
func (u *updateMgr) onWorkerCurrent(_ context.Context, wc *workerConn) {
	id := wc.id
	u.mu.Lock()
	pending := len(u.queued[id]) > 0
	u.mu.Unlock()
	if !pending && !u.hasNotes() {
		return
	}
	u.h.goBackground(func(ctx context.Context) {
		w, err := u.h.store.GetWorker(ctx, id)
		if err != nil || u.machineOutdated(w.Version) {
			return
		}
		u.resumeInterrupted(ctx, id)
		u.flushQueued(ctx, id)
	})
}

// hasNotes reports whether any chat waits to resume after an update (a cheap check:
// the hello path calls it).
func (u *updateMgr) hasNotes() bool {
	u.mu.Lock()
	defer u.mu.Unlock()
	return u.notesPending
}

// closed reports whether a machine takes no new work because it is (about to be)
// updating: outdated and connected with an archive for it, updating, or restarting.
func (u *updateMgr) closed(workerID string) bool {
	u.mu.Lock()
	defer u.mu.Unlock()
	m := u.machines[workerID]
	if m == nil {
		return false
	}
	switch m.state {
	case MachineUpdateWaiting, MachineUpdateUpdating, MachineUpdateRestarting:
		return true
	case MachineUpdateCurrent, MachineUpdateFailed, MachineUpdateUnsupported, MachineUpdateOffline:
	}
	return false
}

// acceptsNewWork reports whether new work may be placed on a machine: connected, and not
// closed for an update.
func (h *Hub) acceptsNewWork(workerID string) bool {
	return h.IsWorkerConnected(workerID) && !h.updates.closed(workerID)
}

// advanceMachines starts the update of every waiting machine that is idle (or past the
// deadline), retries failed ones, and gives up on machines that did not come back.
func (u *updateMgr) advanceMachines(ctx context.Context) {
	u.mu.Lock()
	if len(u.machines) == 0 {
		u.mu.Unlock()
		return
	}
	ids := make([]string, 0, len(u.machines))
	for id := range u.machines {
		ids = append(ids, id)
	}
	u.mu.Unlock()
	st := u.settings(ctx)
	deadline := u.windowStart(ctx).Add(time.Duration(st.DeadlineMinutes) * time.Minute)
	past := !u.now().Before(deadline)
	busy := u.busyByWorker(ctx)
	changed := false
	for _, id := range ids {
		u.mu.Lock()
		m := u.machines[id]
		if m == nil {
			u.mu.Unlock()
			continue
		}
		state, since, retryAt, force := m.state, m.since, m.retryAt, m.forced
		u.mu.Unlock()
		switch state {
		case MachineUpdateFailed:
			if (force || (!retryAt.IsZero() && u.now().After(retryAt))) && u.h.IsWorkerConnected(id) {
				u.setMachine(id, MachineUpdateWaiting, "", 0, 0)
				changed = true
				if force {
					u.startMachine(ctx, id)
				}
			}
		case MachineUpdateRestarting, MachineUpdateUpdating:
			if u.now().Sub(since) > updateRestartWait && !u.h.IsWorkerConnected(id) {
				u.failMachine(id, "syred did not come back after the update", updateRetryAfter)
				changed = true
			}
		case MachineUpdateWaiting:
			if !u.h.IsWorkerConnected(id) {
				continue
			}
			if !force && !past && !busy[id].idle() {
				continue
			}
			u.startMachine(ctx, id)
			changed = true
		case MachineUpdateCurrent, MachineUpdateUnsupported, MachineUpdateOffline:
		}
	}
	if changed {
		u.broadcast()
	}
}

func (u *updateMgr) setMachine(id string, state MachineUpdateState, detail string, done, total int64) {
	u.mu.Lock()
	m := u.machines[id]
	if m == nil {
		m = &machineUpdate{version: u.version()}
		u.machines[id] = m
	}
	if m.state != state {
		m.since = u.now()
	}
	m.state, m.detail, m.done, m.total = state, detail, done, total
	u.mu.Unlock()
}

func (u *updateMgr) failMachine(id, why string, retry time.Duration) {
	u.mu.Lock()
	m := u.machines[id]
	if m != nil {
		m.state, m.detail, m.since = MachineUpdateFailed, why, u.now()
		m.retryAt = time.Time{}
		if retry > 0 {
			m.retryAt = u.now().Add(retry)
		}
	}
	u.mu.Unlock()
	u.h.logger.Warn("machine update failed", "worker_id", id, "reason", why)
	// Its prompts were waiting for an update that is not happening now.
	u.flushQueued(u.h.ctx, id)
}

// startMachine sends worker.update to a machine, staging its platform's archive first.
func (u *updateMgr) startMachine(ctx context.Context, id string) {
	u.mu.Lock()
	if m := u.machines[id]; m != nil {
		m.forced = false
	}
	u.mu.Unlock()
	w, err := u.h.store.GetWorker(ctx, id)
	if err != nil {
		return
	}
	plat := release.Platform{OS: w.OS, Arch: w.Arch}
	if !plat.Supported() {
		u.setMachine(id, MachineUpdateUnsupported, "Syre releases have no build for "+plat.String(), 0, 0)
		u.flushQueued(ctx, id)
		return
	}
	u.mu.Lock()
	s := u.staged
	u.mu.Unlock()
	if s == nil || s.version != u.version() || s.archives[plat.String()] == "" {
		u.setMachine(id, MachineUpdateUpdating, "Downloading Syre "+u.version()+" for "+plat.String(), 0, 0)
		u.broadcast()
		ns, err := u.stage(ctx, u.version(), false)
		if err == nil && ns.archives[plat.String()] == "" {
			err = fmt.Errorf("the release has no build for %s", plat)
		}
		if err != nil {
			u.failMachine(id, "Could not download the update: "+err.Error(), updateRetryAfter)
			return
		}
		s = ns
	}
	archive := s.archives[plat.String()]
	fi, err := os.Stat(archive)
	if err != nil {
		u.failMachine(id, err.Error(), updateRetryAfter)
		return
	}
	wc := u.h.workerConnFor(id)
	if wc == nil {
		return
	}
	u.setMachine(id, MachineUpdateUpdating, "Starting the update", 0, fi.Size())
	ok := u.h.sendWorkerJSON(wc, protocol.MsgWorkerUpdate, protocol.WorkerUpdate{
		Version: s.version, Archive: filepath.Base(archive), Size: fi.Size(),
		Sums: string(s.sums.Raw), SumsSig: s.sums.Sig,
	})
	if !ok {
		u.failMachine(id, "the machine's send queue is full", time.Minute)
		return
	}
	u.h.logger.Info("updating machine", "worker_id", id, "name", w.Name, "from", w.Version, "to", s.version)
}

// UpdateNow skips the wait for idle machines (the dialog's Update now) and, when the
// hub itself is behind, checks and applies at once.
func (u *updateMgr) UpdateNow(ctx context.Context) {
	u.mu.Lock()
	for _, m := range u.machines {
		if m.state == MachineUpdateWaiting || m.state == MachineUpdateFailed {
			m.forced = true
		}
	}
	u.mu.Unlock()
	u.CheckNow()
	u.advanceMachines(ctx)
}

// onChunkRequest serves archive bytes to a syred pulling its update.
func (u *updateMgr) onChunkRequest(wc *workerConn, env protocol.Envelope) {
	req, err := protocol.DecodePayload[protocol.WorkerUpdateChunkRequest](env)
	if err != nil {
		return
	}
	reply := protocol.WorkerUpdateChunk{Version: req.Version, Archive: req.Archive, Offset: req.Offset}
	u.mu.Lock()
	s := u.staged
	u.mu.Unlock()
	path := ""
	if s != nil && s.version == req.Version {
		for _, p := range s.archives {
			if filepath.Base(p) == req.Archive {
				path = p
				break
			}
		}
	}
	if path == "" {
		reply.Error = "the hub has no staged " + req.Archive
		u.h.sendWorkerJSON(wc, protocol.MsgWorkerUpdateChunk, reply)
		return
	}
	n := req.Length
	if n <= 0 || n > updateChunkMax {
		n = updateChunkMax
	}
	f, err := os.Open(path)
	if err != nil {
		reply.Error = err.Error()
		u.h.sendWorkerJSON(wc, protocol.MsgWorkerUpdateChunk, reply)
		return
	}
	defer f.Close()
	buf := make([]byte, n)
	got, rerr := f.ReadAt(buf, req.Offset)
	reply.Data = buf[:got]
	if errors.Is(rerr, io.EOF) {
		reply.EOF = true
	} else if rerr != nil {
		reply.Error = rerr.Error()
	}
	if fi, err := f.Stat(); err == nil && req.Offset+int64(got) >= fi.Size() {
		reply.EOF = true
	}
	u.h.sendWorkerJSON(wc, protocol.MsgWorkerUpdateChunk, reply)
}

// onStatus applies a syred's update report.
func (u *updateMgr) onStatus(ctx context.Context, wc *workerConn, env protocol.Envelope) {
	st, err := protocol.DecodePayload[protocol.WorkerUpdateStatus](env)
	if err != nil {
		return
	}
	switch st.State {
	case protocol.UpdateStateDownloading:
		u.setMachine(wc.id, MachineUpdateUpdating, "Downloading", st.Done, st.Total)
		u.broadcastProgress()
		return
	case protocol.UpdateStateVerifying:
		u.setMachine(wc.id, MachineUpdateUpdating, "Verifying", st.Total, st.Total)
	case protocol.UpdateStateStopping:
		u.recordInterrupted(ctx, wc.id, st)
		u.setMachine(wc.id, MachineUpdateUpdating, "Stopping its sessions", 0, 0)
	case protocol.UpdateStateRestarting:
		u.recordInterrupted(ctx, wc.id, st)
		if w, err := u.h.store.GetWorker(ctx, wc.id); err == nil && !u.machineOutdated(w.Version) {
			return // a replayed report from before the restart: already current
		}
		u.setMachine(wc.id, MachineUpdateRestarting, "Restarting on "+st.Version, 0, 0)
	case protocol.UpdateStateUnsupported:
		u.setMachine(wc.id, MachineUpdateUnsupported, st.Error, 0, 0)
		u.flushQueued(ctx, wc.id)
	case protocol.UpdateStateFailed:
		retry := updateRetryAfter
		if st.RolledBack {
			// That version does not start there: only Update now tries it again.
			retry = 0
		}
		u.failMachine(wc.id, st.Error, retry)
	}
	u.broadcast()
}

// --- interrupted sessions -----------------------------------------------------------

// recordInterrupted keeps a note for every chat the update stopped mid-work and the
// tasks it stopped.
func (u *updateMgr) recordInterrupted(ctx context.Context, workerID string, st protocol.WorkerUpdateStatus) {
	u.mu.Lock()
	for _, t := range st.InterruptedTasks {
		u.stopped[t] = true
	}
	u.mu.Unlock()
	if len(st.Interrupted) == 0 {
		return
	}
	machine := u.h.workerLabel(ctx, workerID)
	at := u.now()
	u.mu.Lock()
	defer u.mu.Unlock()
	notes := u.loadNotes(ctx)
	for _, a := range st.Interrupted {
		if a.ChatID == "" {
			continue
		}
		notes[a.ChatID] = interruptNote(a, st.Version, at, machine)
	}
	u.saveNotes(ctx, notes)
}

func (u *updateMgr) loadNotes(ctx context.Context) map[string]string {
	notes := map[string]string{}
	if raw, _, _ := u.h.store.GetSetting(ctx, updateNotesSetting); raw != "" {
		_ = json.Unmarshal([]byte(raw), &notes)
	}
	return notes
}

// saveNotes stores the notes; callers hold u.mu or call it where no other goroutine
// touches notesPending at the same time (it is a hint, re-read on the next check).
func (u *updateMgr) saveNotes(ctx context.Context, notes map[string]string) {
	raw, _ := json.Marshal(notes)
	_ = u.h.store.SetSettings(ctx, map[string]string{updateNotesSetting: string(raw)})
	u.notesPending = len(notes) > 0
}

// takeNote returns and forgets the update note of a chat ("" when none).
func (u *updateMgr) takeNote(ctx context.Context, chatID string) string {
	u.mu.Lock()
	defer u.mu.Unlock()
	if !u.notesPending {
		return ""
	}
	notes := u.loadNotes(ctx)
	n, ok := notes[chatID]
	if !ok {
		return ""
	}
	delete(notes, chatID)
	u.saveNotes(ctx, notes)
	return n
}

// interruptNote is the message an interrupted chat resumes with: what the update cut off.
func interruptNote(a protocol.SessionActivity, version string, at time.Time, machine string) string {
	var b strings.Builder
	fmt.Fprintf(&b, "%s Syre restarted %s at %s to update to %s.", eventNotePrefix, machine, at.Local().Format("15:04"), version)
	switch {
	case a.Label != "":
		fmt.Fprintf(&b, " Your previous turn was interrupted during: %s.", strings.TrimSuffix(a.Label, "."))
	case a.Tool != "":
		fmt.Fprintf(&b, " Your previous turn was interrupted while running %s.", a.Tool)
	case a.State == protocol.ActivityWorking || a.State == protocol.ActivityThinking || a.State == protocol.ActivitySpeaking:
		b.WriteString(" Your previous turn was interrupted.")
	}
	var shells, subs []string
	for _, j := range a.Nodes {
		if j.Finished() {
			continue
		}
		label := strings.TrimSpace(textutil.FirstNonBlank(j.Title, j.Command, j.ID))
		if j.Kind == protocol.NodeServer {
			continue
		}
		if j.IsAgent() {
			subs = append(subs, label)
		} else {
			shells = append(shells, label)
		}
	}
	if len(shells) > 0 {
		fmt.Fprintf(&b, " Background shells that were stopped: %s.", quoteList(shells))
	}
	if len(subs) > 0 {
		fmt.Fprintf(&b, " Sub-agents that did not finish: %s.", quoteList(dedupe(subs)))
	}
	b.WriteString(" Check the working tree and any partial results, then continue where you left off.")
	return b.String()
}

func quoteList(items []string) string {
	out := make([]string, 0, len(items))
	for _, s := range items {
		if s == "" {
			continue
		}
		out = append(out, "`"+s+"`")
	}
	if len(out) == 0 {
		return "(unnamed)"
	}
	return strings.Join(out, ", ")
}

func dedupe(in []string) []string {
	seen := map[string]bool{}
	var out []string
	for _, s := range in {
		if !seen[s] {
			seen[s] = true
			out = append(out, s)
		}
	}
	return out
}

// resumeInterrupted continues every chat on a machine that an update stopped mid-turn:
// with auto-resume on, at once with the note; otherwise the note waits for the user's
// next message (sendAgentChat prepends it).
func (u *updateMgr) resumeInterrupted(ctx context.Context, workerID string) {
	if !u.settings(ctx).AutoResume {
		return
	}
	notes := u.loadNotes(ctx)
	if len(notes) == 0 {
		return
	}
	for chatID := range notes {
		cs, err := u.h.store.GetChatSession(ctx, chatID)
		if err != nil {
			u.takeNote(ctx, chatID)
			continue
		}
		if cs.WorkerID != workerID {
			continue
		}
		if cs.Status == protocol.ChatStatusReleased || cs.Status == protocol.ChatStatusSuspended {
			continue // the note goes with the next message
		}
		note := u.takeNote(ctx, chatID)
		if note == "" {
			continue
		}
		u.h.logger.Info("resuming a chat the update interrupted", "chat_id", chatID, "worker_id", workerID)
		rctx := cause.With(ctx, store.Cause{Actor: store.ActorSystem, Source: "update", Confidence: store.ConfidenceCertain})
		if err := u.h.sendAgentChat(rctx, cs, hubchat.SendRequest{SessionID: cs.ID, Content: note}); err != nil {
			u.h.logger.Warn("could not resume a chat after the update", "chat_id", chatID, "err", err)
		}
	}
}

// taskStoppedByUpdate reports (and forgets) whether an update stopped a task.
func (u *updateMgr) taskStoppedByUpdate(taskID string) bool {
	u.mu.Lock()
	defer u.mu.Unlock()
	if u.stopped[taskID] {
		delete(u.stopped, taskID)
		return true
	}
	return false
}

// --- prompts waiting for a machine --------------------------------------------------

// hold keeps a prompt for a chat whose machine is closed for an update; it reports
// whether it did. The prompt is sent when the machine is back on the new version.
func (u *updateMgr) hold(ctx context.Context, cs store.ChatSession, req hubchat.SendRequest) bool {
	if cs.WorkerID == "" || !u.closed(cs.WorkerID) {
		return false
	}
	u.mu.Lock()
	n := 0
	for _, q := range u.queued[cs.WorkerID] {
		if q.chatID == cs.ID {
			n++
		}
	}
	if n >= maxQueuedPerChat {
		u.mu.Unlock()
		return false
	}
	u.queued[cs.WorkerID] = append(u.queued[cs.WorkerID], queuedSend{chatID: cs.ID, req: req, cause: cause.From(ctx)})
	u.mu.Unlock()
	machine := u.h.workerLabel(ctx, cs.WorkerID)
	u.h.emitChatEvent(ctx, cs.ID, protocol.AgentChatEvent{Kind: protocol.EventSyreNote,
		Text: fmt.Sprintf("Syre is updating %s. Your message is sent as soon as it is back on the new version.", machine)}, hubchat.EmitOpts{})
	u.broadcast()
	return true
}

// flushQueued sends the prompts that waited for a machine.
func (u *updateMgr) flushQueued(ctx context.Context, workerID string) {
	u.mu.Lock()
	q := u.queued[workerID]
	delete(u.queued, workerID)
	u.mu.Unlock()
	for _, s := range q {
		cs, err := u.h.store.GetChatSession(ctx, s.chatID)
		if err != nil {
			continue
		}
		sctx := ctx
		if !s.cause.IsZero() {
			sctx = cause.With(ctx, s.cause)
		}
		if err := u.h.sendAgentChat(sctx, cs, s.req); err != nil {
			u.h.logger.Warn("could not send a prompt that waited for the update", "chat_id", s.chatID, "err", err)
		}
	}
	if len(q) > 0 {
		u.broadcast()
	}
}
