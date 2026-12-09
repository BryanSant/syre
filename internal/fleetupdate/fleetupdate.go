// Package fleetupdate is Syre's mandatory self-update (SYR-6CE34). The hub finds a newer
// release on syre.dev (the signed latest-release pointer), downloads and verifies it, and
// restarts itself on it at once: a hub restart interrupts nothing, since agent sessions
// live in syred, the spool covers the link and browsers reconnect. Every syred whose
// version then differs from the hub's is closed to new work (prompts for its chats wait
// in the hub) and updated as soon as it is idle, or at the deadline: it pulls the archive
// from the hub over its link, verifies it with the release key built into it, stops its
// turns cleanly and restarts. Interrupted chats resume with a note saying what was cut
// off.
//
// Decisions (SYR-6CE34): no drain and no two daemon generations; the hub updates at once
// (the quiet window is for syreds).
//
// It is a core package (docs/design/modules.md, "Core packages"): the controller gives it
// the machines' links, the chat runtime, the hub's sessions and browsers through the
// interfaces in Deps (internal/controller/wire_fleetupdate.go).
package fleetupdate

import (
	"context"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"sync"
	"time"

	"github.com/BryanSant/syre/internal/fleet"
	"github.com/BryanSant/syre/internal/hubchat"
	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/release"
	"github.com/BryanSant/syre/internal/running"
	"github.com/BryanSant/syre/internal/selfupdate"
	"github.com/BryanSant/syre/internal/store"
	"github.com/BryanSant/syre/internal/textutil"
)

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
)

// ChunkMax is the most archive bytes one chunk of a pull over a machine's link carries.
const ChunkMax = 1 << 20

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

// Store is what the update keeps in and reads from the hub's database (store.Store
// satisfies it).
type Store interface {
	GetAllSettings(ctx context.Context) (map[string]string, error)
	GetSetting(ctx context.Context, key string) (value string, ok bool, err error)
	SetSettings(ctx context.Context, kv map[string]string) error
	GetWorker(ctx context.Context, id string) (store.Worker, error)
	ListWorkers(ctx context.Context) ([]store.Worker, error)
	GetChatSession(ctx context.Context, id string) (store.ChatSession, error)
	ListChatSessionsByWorker(ctx context.Context, workerID string) ([]store.ChatSession, error)
}

// Links is the machines' links as the update uses them.
type Links interface {
	// Linked reports whether machine has a live link.
	Linked(machine string) bool
	// Send queues a message for machine's current link without waiting (fleet.ErrNoLink,
	// fleet.ErrBusy).
	Send(machine, msgType string, payload any) error
	// SendOn queues a message on link without waiting (fleet.ErrNoLink, fleet.ErrBusy).
	SendOn(link fleet.Link, msgType string, payload any) error
	// Label names machine for people: its name, else its id.
	Label(ctx context.Context, machine string) string
}

// Chats is the agent chat runtime.
type Chats interface {
	// Send sends chat cs a turn.
	Send(ctx context.Context, cs store.ChatSession, req hubchat.SendRequest) error
	// Emit emits ev into chatID.
	Emit(ctx context.Context, chatID string, ev protocol.AgentChatEvent, o hubchat.EmitOpts) (protocol.AgentChatEvent, bool)
}

// Sessions is what runs on the machines now, as the hub sees it.
type Sessions interface {
	// ActivityList is every chat's current activity.
	ActivityList() []protocol.SessionActivity
	// PTYTaskCounts is, per connected machine, the terminal tasks it runs.
	PTYTaskCounts() map[string]int
}

// Browsers is the hub's connected browsers.
type Browsers interface {
	// BroadcastJSON sends a message to every browser.
	BroadcastJSON(msgType string, payload any)
}

// Background runs work on the hub's lifetime.
type Background interface {
	// Go runs fn on a goroutine the hub tracks; false once the hub is shutting down.
	Go(fn func(ctx context.Context)) bool
}

// Deps is what New needs from the hub.
type Deps struct {
	Store      Store
	Links      Links
	Chats      Chats
	Sessions   Sessions
	Browsers   Browsers
	Background Background
	Logger     *slog.Logger
	// Context is the hub's lifetime (broadcasts and prompt flushes outside a request).
	Context context.Context
	// Version is the hub's own version as built ("dev" for a development build).
	Version func() string
	// NotePrefix marks Syre's notes in prompts ("[Syre]").
	NotePrefix string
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

// Service is the hub's self-update state.
type Service struct {
	store      Store
	links      Links
	chats      Chats
	sessions   Sessions
	browsers   Browsers
	bg         Background
	logger     *slog.Logger
	hubCtx     context.Context
	hubVersion func() string
	notePrefix string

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

// New returns the self-update state of a hub.
func New(d Deps) *Service {
	return &Service{
		store:      d.Store,
		links:      d.Links,
		chats:      d.Chats,
		sessions:   d.Sessions,
		browsers:   d.Browsers,
		bg:         d.Background,
		logger:     d.Logger,
		hubCtx:     d.Context,
		hubVersion: d.Version,
		notePrefix: d.NotePrefix,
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

// Configure tells the update how the hub runs, so it can update itself (the serve
// command calls it before serving).
func (u *Service) Configure(host UpdateHost) {
	u.mu.Lock()
	u.host = host
	u.mu.Unlock()
}

// Restart delivers the restart an update asked for: the caller shuts the hub down and
// runs it.
func (u *Service) Restart() <-chan *selfupdate.Restarter { return u.restart }

// StagingDir is where staged releases are kept (<DataDir>/updates), or "" before
// Configure gave the update a data directory.
func (u *Service) StagingDir() string {
	u.mu.Lock()
	defer u.mu.Unlock()
	if u.host.DataDir == "" {
		return ""
	}
	return filepath.Join(u.host.DataDir, "updates")
}

// version is the hub's version without a leading "v" (what machines update to).
func (u *Service) version() string { return release.Normalize(u.hubVersion()) }

// runDir is the Syre home's run/ directory ("" when the update has no home).
func (u *Service) runDir() string {
	u.mu.Lock()
	defer u.mu.Unlock()
	if u.host.Home == "" {
		return ""
	}
	return running.RunDir(u.host.Home)
}

// Started runs once the hub listens: it confirms the version to a rollback watch and
// reports a rollback an earlier update ended in.
func (u *Service) Started() {
	dir := u.runDir()
	if dir == "" {
		return
	}
	if rb, ok := selfupdate.TakeRollBack(filepath.Join(dir, "update-rolledback-hub")); ok {
		u.logger.Warn("an update of the hub did not start and was rolled back", "version", rb.Version, "reason", rb.Reason)
		_ = u.store.SetSettings(u.hubCtx, map[string]string{updateSkipSetting: rb.Version})
		u.mu.Lock()
		u.phase, u.errText = UpdatePhaseFailed, "Syre "+rb.Version+" did not start on the hub ("+rb.Reason+"); it was rolled back. Use Update now to try again."
		u.mu.Unlock()
	}
	_ = selfupdate.Confirm(filepath.Join(dir, "update-ok-hub"), u.version())
}

// settings reads the update settings.
func (u *Service) settings(ctx context.Context) UpdateSettings {
	saved, _ := u.store.GetAllSettings(ctx)
	st := UpdateSettings{DeadlineMinutes: int(defaultUpdateDeadline / time.Minute), AutoResume: true}
	if n, err := strconv.Atoi(saved[updateDeadlineSetting]); err == nil && n >= 0 {
		st.DeadlineMinutes = n
	}
	if saved[updateAutoResumeSetting] == "false" {
		st.AutoResume = false
	}
	return st
}

// SetSettings stores the user's update settings (the deadline is bounded).
func (u *Service) SetSettings(ctx context.Context, st UpdateSettings) error {
	if st.DeadlineMinutes < 0 || time.Duration(st.DeadlineMinutes)*time.Minute > maxUpdateDeadline {
		return fmt.Errorf("deadline_minutes must be between 0 and %d", int(maxUpdateDeadline/time.Minute))
	}
	return u.store.SetSettings(ctx, map[string]string{
		updateDeadlineSetting:   strconv.Itoa(st.DeadlineMinutes),
		updateAutoResumeSetting: strconv.FormatBool(st.AutoResume),
	})
}

// --- status ------------------------------------------------------------------------

// hubUnsupported says why this hub cannot install a release itself ("" when it can).
func (u *Service) hubUnsupported() string {
	if !release.Updatable(u.hubVersion()) {
		return "This hub is a development build (" + textutil.FirstNonBlank(u.hubVersion(), "dev") + "); update it from source."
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
func (u *Service) Status(ctx context.Context) UpdateStatus {
	st := u.settings(ctx)
	workers, _ := u.store.ListWorkers(ctx)
	busy := u.busyByWorker(ctx)
	out := u.statusLocked(st, workers, busy)
	if out.waiting {
		dl := u.deadline(ctx, st)
		out.Deadline = &dl
	}
	return out.UpdateStatus
}

// statusSnapshot is the update status read under u.mu, and whether a machine waits
// (Status adds its deadline once the lock is released).
type statusSnapshot struct {
	UpdateStatus
	waiting bool
}

// statusLocked reads the update status from memory under u.mu.
func (u *Service) statusLocked(st UpdateSettings, workers []store.Worker, busy map[string]busyCount) statusSnapshot {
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
	out.Updatable = release.Updatable(u.hubVersion())
	if v := u.latest; v != "" {
		out.NotesURL = "https://github.com/BryanSant/syre/releases/tag/v" + v
	}
	for _, w := range workers {
		m := UpdateMachine{WorkerID: w.ID, SID: w.SID, Name: w.Name, Version: release.Normalize(w.Version), State: MachineUpdateCurrent}
		b := busy[w.ID]
		m.Chats, m.Tasks, m.Jobs = b.chats, b.tasks, b.jobs
		if mu := u.machines[w.ID]; mu != nil {
			m.State, m.Detail, m.Done, m.Total = mu.state, mu.detail, mu.done, mu.total
		} else if !u.links.Linked(w.ID) {
			m.State = MachineUpdateOffline
		}
		m.Queued = len(u.queued[w.ID])
		out.Machines = append(out.Machines, m)
	}
	sort.Slice(out.Machines, func(i, j int) bool { return out.Machines[i].Name < out.Machines[j].Name })
	return statusSnapshot{UpdateStatus: out, waiting: u.waitingLocked()}
}

// Broadcast sends every browser the current status (update.status).
func (u *Service) Broadcast() {
	u.mu.Lock()
	u.lastBroadcast = u.now()
	u.rev++
	u.mu.Unlock()
	ctx, cancel := context.WithTimeout(u.hubCtx, 5*time.Second)
	defer cancel()
	u.browsers.BroadcastJSON(MsgUpdateStatus, u.Status(ctx))
}

// broadcastProgress broadcasts at most twice a second.
func (u *Service) broadcastProgress() {
	u.mu.Lock()
	recent := u.now().Sub(u.lastBroadcast) < 500*time.Millisecond
	u.mu.Unlock()
	if !recent {
		u.Broadcast()
	}
}

// dataDir is where releases are staged: the configured data directory, else a
// temporary one.
func (u *Service) dataDir() string {
	u.mu.Lock()
	defer u.mu.Unlock()
	if u.host.DataDir != "" {
		return u.host.DataDir
	}
	return filepath.Join(os.TempDir(), "syre-updates")
}
