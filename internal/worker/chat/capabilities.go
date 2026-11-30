package chat

import (
	"context"
	"encoding/json/v2"
	"log/slog"
	"os"
	"path/filepath"
	"sort"
	"sync"
	"time"

	"github.com/BryanSant/syre/internal/protocol"
)

// StatusChecker reports an account's login state with a cheap CLI status command, for
// agents without a registered engine.
type StatusChecker func(ctx context.Context, acct Account) protocol.AgentAccount

// Defaults for CapabilitiesOptions.
const (
	DefaultProbeTimeout = 30 * time.Second
	DefaultProbeTTL     = 5 * time.Minute
	// DefaultForceInterval is the minimum time between failure-triggered re-probes of
	// one account, so a failing account is never probed in a loop.
	DefaultForceInterval = 2 * time.Minute
)

// CapabilitiesOptions configures a Capabilities prober.
type CapabilitiesOptions struct {
	Accounts *AccountRegistry
	// Engine returns the registered engine for an agent (Manager.Engine).
	Engine func(agent string) (Engine, bool)
	// Status checks agents without an engine (default CLIStatus).
	Status        StatusChecker
	Timeout       time.Duration
	TTL           time.Duration
	ForceInterval time.Duration
	Logger        *slog.Logger
	Now           func() time.Time
	// PersistPath, when set, stores exhausted usage windows and every account's last
	// usage reading and poll schedule (no secrets: windows, percents, reset times), so a
	// restarted syred still knows an account is out of usage before the user sends
	// anything and doesn't poll every account again at once (SYR-3DK32).
	PersistPath string
	// Schedule decides when each account's usage is polled (SYR-1KR5E); nil: a schedule
	// with no start spread (every account due at once).
	Schedule *UsageSchedule
	// Sandboxed marks approval modes above protocol.SandboxMaxRisk as disabled (syred
	// --sandbox refuses them).
	Sandboxed bool
	// KeychainLogin reports whether an account's CLI reads its login from the macOS
	// Keychain (default AccountEntry.KeychainLogin): its failed probes back off.
	KeychainLogin func(AccountEntry) bool
}

// Capabilities probes every account concurrently (with timeouts and per-account caching)
// and assembles the AgentCapabilitiesReport. Usage seen in live chats (rate_limit events,
// usage_limit errors) is overlaid on the cached probe results.
type Capabilities struct {
	opts CapabilitiesOptions

	mu       sync.Mutex
	cache    map[string]capEntry
	forcedAt map[string]time.Time
	// overlays hold window state seen in chats, per account and window. Exhausted windows
	// stick until ResetsAt even if a probe (which may lag) says otherwise.
	overlays map[string]map[string]overlay
	probing  map[string]chan struct{}
	// backoff holds keychain logins whose probes keep failing (SYR-SXR52).
	backoff map[string]probeBackoff
	// knownEmails remembers the last non-empty Auth.Email seen for each account so
	// post-login verification can detect signing into the wrong identity.
	knownEmails map[string]string
	// runs are the recent probes, by agent: a session one leaves behind is Syre's own.
	runs []probeRun
	// sched is when each account's usage is polled; lastUsage is each account's last
	// good reading, carried between polls (persisted with the schedule).
	sched     *UsageSchedule
	lastUsage map[string]savedUsage
	// savedAt is when the usage cache was last written (riders write it at most once a
	// minute).
	savedAt time.Time
}

// savedUsage is an account's last good usage reading.
type savedUsage struct {
	Usage   []protocol.AgentRateLimit `json:"usage,omitempty"`
	Credits *protocol.AgentCredits    `json:"credits,omitempty"`
	Plan    string                    `json:"plan,omitempty"`
	Note    string                    `json:"note,omitempty"`
	// At is when it was read.
	At time.Time `json:"at"`
}

// probeRun is one probe of an agent's CLI; end is zero while it runs.
type probeRun struct {
	agent      string
	start, end time.Time
}

// Probe runs are kept this long (and at most maxProbeRuns): long enough for the observed
// sessions' registry to have seen whatever they left.
const (
	probeRunKeep = 10 * time.Minute
	maxProbeRuns = 256
	// probeRunSlack widens a run's end: a session file written just before the probe
	// exits is first seen a moment later.
	probeRunSlack = 3 * time.Second
)

type capEntry struct {
	acct protocol.AgentAccount
	at   time.Time
}

type overlay struct {
	rl    protocol.AgentRateLimit
	seen  time.Time
	until time.Time // exhausted: sticky until here
}

// NewCapabilities creates a prober.
func NewCapabilities(opts CapabilitiesOptions) *Capabilities {
	if opts.Timeout <= 0 {
		opts.Timeout = DefaultProbeTimeout
	}
	if opts.TTL <= 0 {
		opts.TTL = DefaultProbeTTL
	}
	if opts.ForceInterval <= 0 {
		opts.ForceInterval = DefaultForceInterval
	}
	if opts.Status == nil {
		opts.Status = CLIStatus
	}
	if opts.Logger == nil {
		opts.Logger = slog.Default()
	}
	if opts.Now == nil {
		opts.Now = time.Now
	}
	if opts.Engine == nil {
		opts.Engine = func(string) (Engine, bool) { return nil, false }
	}
	if opts.KeychainLogin == nil {
		opts.KeychainLogin = AccountEntry.KeychainLogin
	}
	if opts.Schedule == nil {
		opts.Schedule = NewUsageSchedule(UsageScheduleOptions{Now: opts.Now})
	}
	c := &Capabilities{
		sched:       opts.Schedule,
		lastUsage:   map[string]savedUsage{},
		opts:        opts,
		cache:       map[string]capEntry{},
		forcedAt:    map[string]time.Time{},
		overlays:    map[string]map[string]overlay{},
		probing:     map[string]chan struct{}{},
		backoff:     map[string]probeBackoff{},
		knownEmails: map[string]string{},
	}
	c.loadOverlays()
	return c
}

// persistedOverlay is one exhausted window saved across restarts.
type persistedOverlay struct {
	Account string                  `json:"account"`
	Limit   protocol.AgentRateLimit `json:"limit"`
	Until   time.Time               `json:"until"`
}

// usageCacheFile is the usage cache: exhausted windows, and every account's last reading
// and poll schedule. Older syreds wrote only the overlays, as a bare array.
type usageCacheFile struct {
	Overlays []persistedOverlay   `json:"overlays"`
	Accounts map[string]savedAcct `json:"accounts,omitempty"`
}

// savedAcct is one account's last usage reading and poll schedule.
type savedAcct struct {
	Reading  *savedUsage `json:"reading,omitempty"`
	Schedule savedSlot   `json:"schedule"`
}

// usageCarryMax is how old a saved reading may be to be shown after a restart.
const usageCarryMax = 6 * time.Hour

// loadOverlays restores exhausted windows that have not reset yet, the last readings
// and the poll schedule.
func (c *Capabilities) loadOverlays() {
	if c.opts.PersistPath == "" {
		return
	}
	raw, err := os.ReadFile(c.opts.PersistPath)
	if err != nil {
		return
	}
	var file usageCacheFile
	if err := unmarshal(raw, &file); err != nil {
		var legacy []persistedOverlay
		if lerr := unmarshal(raw, &legacy); lerr != nil {
			c.opts.Logger.Warn("ignoring unreadable usage cache", "path", c.opts.PersistPath, "err", err)
			return
		}
		file.Overlays = legacy
	}
	now := c.opts.Now()
	for _, p := range file.Overlays {
		if p.Account == "" || p.Limit.Window == "" || !now.Before(p.Until) {
			continue
		}
		m := c.overlays[p.Account]
		if m == nil {
			m = map[string]overlay{}
			c.overlays[p.Account] = m
		}
		m[p.Limit.Window] = overlay{rl: p.Limit, seen: now, until: p.Until}
	}
	for id, a := range file.Accounts {
		if id == "" {
			continue
		}
		if r := a.Reading; r != nil && len(r.Usage) > 0 && now.Sub(r.At) < usageCarryMax {
			c.lastUsage[id] = *r
		}
		if !a.Schedule.Next.IsZero() {
			c.sched.restore(id, a.Schedule)
		}
	}
}

// saveOverlaysLocked writes the usage cache (atomically, 0600). Caller holds c.mu.
func (c *Capabilities) saveOverlaysLocked() {
	if c.opts.PersistPath == "" {
		return
	}
	now := c.opts.Now()
	c.savedAt = now
	file := usageCacheFile{Overlays: []persistedOverlay{}, Accounts: map[string]savedAcct{}}
	for acct, m := range c.overlays {
		for _, o := range m {
			if o.rl.State == "exhausted" && now.Before(o.until) {
				file.Overlays = append(file.Overlays, persistedOverlay{Account: acct, Limit: o.rl, Until: o.until})
			}
		}
	}
	for id, slot := range c.sched.snapshot() {
		a := savedAcct{Schedule: slot}
		if r, ok := c.lastUsage[id]; ok {
			a.Reading = &r
		}
		file.Accounts[id] = a
	}
	b, err := json.Marshal(file)
	if err != nil {
		return
	}
	if err := os.MkdirAll(filepath.Dir(c.opts.PersistPath), 0o700); err != nil {
		return
	}
	tmp := c.opts.PersistPath + ".tmp"
	if err := os.WriteFile(tmp, b, 0o600); err != nil {
		return
	}
	_ = os.Rename(tmp, c.opts.PersistPath)
}

// saveSoonLocked writes the usage cache unless it was written within the last minute
// (riders arrive with every chat turn). Caller holds c.mu.
func (c *Capabilities) saveSoonLocked() {
	if c.opts.Now().Sub(c.savedAt) >= time.Minute {
		c.saveOverlaysLocked()
	}
}

// Invalidate marks an account (or every account when id is "") for re-probing on the next
// Report. Repeated invalidations of one account within ForceInterval are ignored, so
// failures can never cause a probe loop. It reports whether the cache was invalidated.
func (c *Capabilities) Invalidate(id string) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	now := c.opts.Now()
	if id == "" {
		c.cache = map[string]capEntry{}
		return true
	}
	if t, ok := c.forcedAt[id]; ok && now.Sub(t) < c.opts.ForceInterval {
		return false
	}
	c.forcedAt[id] = now
	delete(c.cache, id)
	return true
}

// Forget drops the cached result of one account (every account when id is ""), without
// the rate limit of Invalidate: used for explicit user refreshes. Refreshing one account
// also ends its keychain back-off; refreshing them all leaves backed-off accounts alone,
// so a general refresh never brings the Keychain prompts back (SYR-SXR52).
//
// An explicit refresh also asks for usage as soon as UsageManualFloor allows.
func (c *Capabilities) Forget(id string) {
	var all []AccountEntry
	if id == "" {
		all = c.opts.Accounts.List()
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if id == "" {
		for _, e := range all {
			c.sched.Expedite(e.ID)
		}
		c.cache = map[string]capEntry{}
		return
	}
	c.sched.Expedite(id)
	delete(c.cache, id)
	delete(c.backoff, id)
}

// ProbeAccount forgets the cached result (and keychain back-off) for accountID, runs a
// fresh login/capabilities probe immediately, caches the result, and returns it.
func (c *Capabilities) ProbeAccount(ctx context.Context, accountID string) (protocol.AgentAccount, bool) {
	e, ok := c.opts.Accounts.Entry(accountID)
	if !ok {
		return protocol.AgentAccount{}, false
	}
	c.Forget(accountID)
	return c.account(ctx, e, true), true
}

// RefreshUsage runs an engine's on-demand usage probe for accountID (see UsageRefresher)
// and reports whether one ran. The cached capabilities are left for the caller to refresh.
func (c *Capabilities) RefreshUsage(ctx context.Context, accountID string, onlyIfStale bool) (bool, error) {
	e, ok := c.opts.Accounts.Entry(accountID)
	if !ok {
		return false, ErrAccountNotFound
	}
	eng, ok := c.opts.Engine(e.Agent)
	if !ok {
		return false, nil
	}
	r, ok := eng.(UsageRefresher)
	if !ok {
		return false, nil
	}
	acct, err := c.opts.Accounts.Resolve(e.Agent, e.ID)
	if err != nil {
		return false, err
	}
	ran, err := r.RefreshUsage(ctx, acct, onlyIfStale)
	if ran {
		c.mu.Lock()
		if err != nil {
			c.sched.Retry(e.ID)
		} else {
			c.sched.Checked(e.ID)
		}
		c.saveOverlaysLocked()
		c.mu.Unlock()
	}
	return ran, err
}

// KnownEmail returns the last non-empty Auth.Email observed for accountID, if any.
func (c *Capabilities) KnownEmail(accountID string) string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.knownEmails[accountID]
}

// NoteRateLimit records subscription window state seen in a chat for an account and
// reports whether the account's reported usage changed (the caller then pushes a report).
func (c *Capabilities) NoteRateLimit(accountID string, rl protocol.AgentRateLimit) bool {
	if accountID == "" || rl.Window == "" {
		return false
	}
	now := c.opts.Now()
	c.mu.Lock()
	defer c.mu.Unlock()
	m := c.overlays[accountID]
	if m == nil {
		m = map[string]overlay{}
		c.overlays[accountID] = m
	}
	prev, had := m[rl.Window]
	seen := now
	if rl.ObservedAt != nil && rl.ObservedAt.Before(now) {
		seen = *rl.ObservedAt
	}
	if had && seen.Before(prev.seen) {
		return false // an older reading than the one held (a transcript read late)
	}
	o := overlay{rl: rl, seen: seen}
	if rl.State == "exhausted" {
		if rl.UsedPercent == 0 {
			o.rl.UsedPercent = 100
		}
		if rl.ResetsAt != nil {
			o.until = *rl.ResetsAt
		} else {
			// Unknown reset: keep showing it for a while; the next chat result updates it.
			o.until = now.Add(time.Hour)
		}
	}
	m[rl.Window] = o
	// Usage that came with the agent's own traffic: no poll needed for a while.
	c.sched.Rider(accountID, seen)
	changed := !had || !sameRateLimit(prev.rl, o.rl)
	if changed && (o.rl.State == "exhausted" || prev.rl.State == "exhausted") {
		c.saveOverlaysLocked()
	} else {
		c.saveSoonLocked()
	}
	return changed
}

// NoteActivity records that accountID's agent runs where this machine sees it (an
// outside session) without reporting usage: its next poll comes within random(10-30
// min) of the last one (SYR-MTW39). Claude setup-token accounts are left alone: their
// poll is a real (small) turn on the subscription. It reports whether the poll moved.
func (c *Capabilities) NoteActivity(accountID string) bool {
	e, ok := c.opts.Accounts.Entry(accountID)
	if !ok {
		return false
	}
	if e.Agent == "claude" {
		if acct, err := c.opts.Accounts.Resolve(e.Agent, e.ID); err == nil && claudeAuthMode("", acct) == "setup_token" {
			return false
		}
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.sched.Active(accountID)
}

// NoteUsage records windows read outside this machine's own probes and chats (an
// outside session's transcript, another machine's poll of the same subscription) as
// riders. Windows are applied one by one (NoteRateLimit); it reports whether the
// account's reported usage changed.
func (c *Capabilities) NoteUsage(accountID string, usage []protocol.AgentRateLimit) bool {
	if _, ok := c.opts.Accounts.Entry(accountID); !ok {
		return false
	}
	changed := false
	for _, rl := range usage {
		if c.NoteRateLimit(accountID, rl) {
			changed = true
		}
	}
	return changed
}

// ExpediteUsage asks for the account's usage as soon as UsageManualFloor allows (an
// outside session hit a limit the transcript doesn't name).
func (c *Capabilities) ExpediteUsage(accountID string) {
	if _, ok := c.opts.Accounts.Entry(accountID); ok {
		c.sched.Expedite(accountID)
	}
}

// UsageBlocker is implemented by engines whose usage service can ask to wait (a 429's
// Retry-After): the account's polls are held off until then.
type UsageBlocker interface {
	UsageBlockedUntil(accountID string) time.Time
}

// NextUsage returns when the next account's usage poll is due (false: no accounts).
func (c *Capabilities) NextUsage() (time.Time, bool) {
	entries := c.opts.Accounts.List()
	ids := make([]string, 0, len(entries))
	for _, e := range entries {
		ids = append(ids, e.ID)
	}
	return c.sched.Soonest(ids)
}

// PollDueUsage polls the usage of every account whose poll is due, each one on its own
// (spread by the schedule, not all at once), and reports whether any ran. An account
// whose probe already runs is left for the next call.
func (c *Capabilities) PollDueUsage(ctx context.Context) bool {
	ran := false
	for _, e := range c.opts.Accounts.List() {
		if ctx.Err() != nil {
			break
		}
		c.mu.Lock()
		_, busy := c.probing[e.ID]
		c.mu.Unlock()
		if busy || !c.sched.Due(e.ID) {
			continue
		}
		c.pollUsage(ctx, e)
		ran = true
	}
	return ran
}

// pollUsage reads one account's usage now: a setup-token Claude account through its
// usage probe turn (it has no usage endpoint), any other through a fresh probe that
// reads usage.
func (c *Capabilities) pollUsage(ctx context.Context, e AccountEntry) {
	ran, err := c.RefreshUsage(ctx, e.ID, false)
	if err != nil {
		c.opts.Logger.Info("usage probe failed", "account", e.ID, "err", err)
	}
	if ran {
		// The account's next report carries the probe's windows.
		c.account(ctx, e, true)
		return
	}
	c.account(WithUsageWanted(ctx, true), e, true)
}

func sameRateLimit(a, b protocol.AgentRateLimit) bool {
	if a.Window != b.Window || a.State != b.State || a.UsedPercent != b.UsedPercent {
		return false
	}
	if (a.ResetsAt == nil) != (b.ResetsAt == nil) {
		return false
	}
	return a.ResetsAt == nil || a.ResetsAt.Equal(*b.ResetsAt)
}

// Exhausted returns the latest reset time of an exhausted window of the account, if any.
func (c *Capabilities) Exhausted(accountID string) (time.Time, bool) {
	now := c.opts.Now()
	c.mu.Lock()
	defer c.mu.Unlock()
	var until time.Time
	for _, o := range c.overlays[accountID] {
		if o.rl.State == "exhausted" && now.Before(o.until) && o.until.After(until) {
			until = o.until
		}
	}
	return until, !until.IsZero()
}

// Probing reports whether a probe runs now (it may start an agent session of its own).
func (c *Capabilities) Probing() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.probing) > 0
}

// ProbingAgent reports whether a probe of agent's CLI runs now.
func (c *Capabilities) ProbingAgent(agent string) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, r := range c.runs {
		if r.agent == agent && r.end.IsZero() {
			return true
		}
	}
	return false
}

// ProbedAt reports whether a probe of agent's CLI ran at t.
func (c *Capabilities) ProbedAt(agent string, t time.Time) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, r := range c.runs {
		if r.agent == agent && !t.Before(r.start) && (r.end.IsZero() || !t.After(r.end.Add(probeRunSlack))) {
			return true
		}
	}
	return false
}

// beginRun records a probe of agent starting (c.mu held) and returns its start.
func (c *Capabilities) beginRun(agent string) time.Time {
	now := time.Now()
	kept := c.runs[:0]
	for _, r := range c.runs {
		if r.end.IsZero() || now.Sub(r.end) < probeRunKeep {
			kept = append(kept, r)
		}
	}
	c.runs = kept
	if len(c.runs) >= maxProbeRuns {
		c.runs = append(c.runs[:0], c.runs[len(c.runs)-maxProbeRuns+1:]...)
	}
	c.runs = append(c.runs, probeRun{agent: agent, start: now})
	return now
}

// endRun marks the run beginRun recorded for agent at start as ended (c.mu held).
func (c *Capabilities) endRun(agent string, start time.Time) {
	for i := range c.runs {
		if r := &c.runs[i]; r.agent == agent && r.start.Equal(start) && r.end.IsZero() {
			r.end = time.Now()
			return
		}
	}
}

// Cached assembles a report from cached results only (no probes); accounts never probed
// are reported with AuthUnknown.
func (c *Capabilities) Cached() protocol.AgentCapabilitiesReport {
	entries := c.opts.Accounts.List()
	out := protocol.AgentCapabilitiesReport{Accounts: make([]protocol.AgentAccount, 0, len(entries))}
	c.mu.Lock()
	for _, e := range entries {
		a, ok := c.cache[e.ID]
		acct := a.acct
		if !ok {
			acct = c.skeleton(e)
			acct.Auth = protocol.AgentAuthStatus{State: protocol.AuthUnknown, Detail: "not checked yet"}
		}
		out.Accounts = append(out.Accounts, c.applyOverlaysLocked(acct))
	}
	c.mu.Unlock()
	return out
}

// Report reloads the account list and returns every account's capabilities, probing
// accounts whose cache is stale (all of them when force is set).
func (c *Capabilities) Report(ctx context.Context, force bool) protocol.AgentCapabilitiesReport {
	return c.ReportSpread(ctx, force, 0)
}

// ReportSpread is Report with the stale accounts' probes started at random times within
// spread instead of all at once (the periodic login and model check, SYR-6RN0G).
func (c *Capabilities) ReportSpread(ctx context.Context, force bool, spread time.Duration) protocol.AgentCapabilitiesReport {
	c.opts.Accounts.Load()
	entries := c.opts.Accounts.List()
	results := make([]protocol.AgentAccount, len(entries))
	var wg sync.WaitGroup
	for i, e := range entries {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if spread > 0 && c.stale(e.ID) {
				t := time.NewTimer(randBetween(0, spread))
				select {
				case <-t.C:
				case <-ctx.Done():
					t.Stop()
				}
			}
			results[i] = c.account(ctx, e, force)
		}()
	}
	wg.Wait()
	c.mu.Lock()
	for i := range results {
		results[i] = c.applyOverlaysLocked(results[i])
		if c.opts.Sandboxed {
			results[i] = markSandboxedModes(results[i])
		}
	}
	// Forget cache entries of accounts that disappeared.
	keep := map[string]bool{}
	for _, e := range entries {
		keep[e.ID] = true
	}
	for id := range c.cache {
		if !keep[id] {
			delete(c.cache, id)
		}
	}
	for id := range c.backoff {
		if !keep[id] {
			delete(c.backoff, id)
		}
	}
	for id := range c.lastUsage {
		if !keep[id] {
			delete(c.lastUsage, id)
		}
	}
	c.sched.Forget(keep)
	c.mu.Unlock()
	return protocol.AgentCapabilitiesReport{Accounts: results}
}

func (c *Capabilities) skeleton(e AccountEntry) protocol.AgentAccount {
	_, hasEngine := c.opts.Engine(e.Agent)
	return protocol.AgentAccount{ID: e.ID, Agent: e.Agent, Label: e.Label, IsDefault: e.IsDefault, ChatSupported: hasEngine}
}

// account returns one account's capabilities from cache or a fresh probe. Concurrent
// callers share one probe per account.
func (c *Capabilities) account(ctx context.Context, e AccountEntry, force bool) protocol.AgentAccount {
	keychain := c.opts.KeychainLogin(e)
	for {
		c.mu.Lock()
		// A keychain login whose probes keep failing is not probed again until its back-off
		// ends, whatever asked (SYR-SXR52).
		if b, ok := c.backoff[e.ID]; ok && keychain && c.opts.Now().Before(b.until) {
			c.mu.Unlock()
			return b.last
		}
		if ent, ok := c.cache[e.ID]; ok && !force && c.opts.Now().Sub(ent.at) < c.opts.TTL {
			c.mu.Unlock()
			return ent.acct
		}
		if wait, busy := c.probing[e.ID]; busy {
			c.mu.Unlock()
			select {
			case <-wait:
				force = false // use the result the other caller just stored
				continue
			case <-ctx.Done():
				return c.failed(e, "capability check cancelled")
			}
		}
		done := make(chan struct{})
		c.probing[e.ID] = done
		started := c.beginRun(e.Agent)
		wanted, set := usageWantedSet(ctx)
		if !set {
			wanted = c.sched.Due(e.ID)
		}
		c.mu.Unlock()

		res := c.probe(WithUsageWanted(ctx, wanted), e)
		c.mu.Lock()
		c.endRun(e.Agent, started)
		res = c.settleUsageLocked(e, res, wanted)
		if keychain {
			res = c.noteKeychainLocked(ctx, e, res)
		}
		c.cache[e.ID] = capEntry{acct: res, at: c.opts.Now()}
		if res.Auth.Email != "" {
			c.knownEmails[e.ID] = res.Auth.Email
		}
		delete(c.probing, e.ID)
		close(done)
		c.mu.Unlock()
		return res
	}
}

// noteKeychainLocked updates a keychain login's back-off from a probe result: a signed-in
// result ends it, a failed one (not a cancelled probe) starts or lengthens it and says
// so on the account. c.mu held.
func (c *Capabilities) noteKeychainLocked(ctx context.Context, e AccountEntry, res protocol.AgentAccount) protocol.AgentAccount {
	if res.Auth.State == protocol.AuthOK {
		delete(c.backoff, e.ID)
		return res
	}
	if ctx.Err() != nil {
		return res
	}
	b := c.backoff[e.ID]
	b.fails++
	b.until = c.opts.Now().Add(keychainBackoff(b.fails))
	res = withKeychainNote(res, e, b.until)
	b.last = res
	c.backoff[e.ID] = b
	c.opts.Logger.Info("agent login in the Keychain could not be checked; backing off", "account", e.ID, "agent", e.Agent, "failures", b.fails, "until", b.until)
	return res
}

func (c *Capabilities) failed(e AccountEntry, detail string) protocol.AgentAccount {
	a := c.skeleton(e)
	a.Auth = protocol.AgentAuthStatus{State: protocol.AuthUnknown, Detail: detail}
	a.CheckedAt = c.opts.Now().UTC()
	return a
}

func (c *Capabilities) probe(ctx context.Context, e AccountEntry) protocol.AgentAccount {
	if e.Problem != "" {
		a := c.skeleton(e)
		a.Auth = protocol.AgentAuthStatus{State: protocol.AuthLoggedOut, Detail: e.Problem}
		a.CheckedAt = c.opts.Now().UTC()
		a.ChatSupported = false
		return withNote(a, e.Note)
	}
	acct, err := c.opts.Accounts.Resolve(e.Agent, e.ID)
	if err != nil {
		a := c.skeleton(e)
		a.Auth = protocol.AgentAuthStatus{State: protocol.AuthLoggedOut, Detail: err.Error()}
		a.CheckedAt = c.opts.Now().UTC()
		return withNote(a, e.Note)
	}
	eng, hasEngine := c.opts.Engine(e.Agent)
	pctx, cancel := context.WithTimeout(ctx, c.opts.Timeout)
	defer cancel()
	resCh := make(chan protocol.AgentAccount, 1)
	go func() {
		defer func() {
			if r := recover(); r != nil {
				c.opts.Logger.Error("agent capability probe panicked", "account", e.ID, "panic", r)
				resCh <- c.failed(e, "capability check failed")
			}
		}()
		if hasEngine {
			resCh <- eng.Probe(pctx, acct)
		} else {
			resCh <- c.opts.Status(pctx, acct)
		}
	}()
	var a protocol.AgentAccount
	select {
	case a = <-resCh:
	case <-pctx.Done():
		a = c.failed(e, "capability check timed out")
		c.opts.Logger.Warn("agent capability probe timed out", "account", e.ID, "agent", e.Agent)
	}
	// The registry is authoritative for identity; the engine decides the rest.
	a.ID, a.Agent, a.Label, a.IsDefault = e.ID, e.Agent, e.Label, e.IsDefault
	a.ChatSupported = hasEngine
	if a.Auth.State == "" {
		a.Auth.State = protocol.AuthUnknown
	}
	if a.CheckedAt.IsZero() {
		a.CheckedAt = c.opts.Now().UTC()
	}
	return withNote(a, e.Note)
}

// withNote adds an account caveat (keychain-bound CLIs on macOS) to Auth.Detail and
// UsageNote.
func withNote(a protocol.AgentAccount, note string) protocol.AgentAccount {
	if note == "" {
		return a
	}
	if a.Auth.Detail == "" {
		a.Auth.Detail = note
	} else {
		a.Auth.Detail += " " + note
	}
	if a.UsageNote == "" {
		a.UsageNote = note
	}
	return a
}

// applyOverlaysLocked merges window state seen in chats into a probe result. c.mu held.
func (c *Capabilities) applyOverlaysLocked(a protocol.AgentAccount) protocol.AgentAccount {
	m := c.overlays[a.ID]
	if len(m) == 0 {
		return a
	}
	now := c.opts.Now()
	usage := append([]protocol.AgentRateLimit(nil), a.Usage...)
	idx := map[string]int{}
	for i, u := range usage {
		idx[u.Window] = i
	}
	windows := make([]string, 0, len(m))
	for w := range m {
		windows = append(windows, w)
	}
	sort.Strings(windows)
	for _, w := range windows {
		o := m[w]
		if o.rl.State == "exhausted" {
			if !now.Before(o.until) {
				delete(m, w) // reset time passed: trust the probe again
				continue
			}
		} else if i, ok := idx[w]; ok && !o.seen.After(readAt(usage[i], a.CheckedAt)) {
			continue // the probe's reading is newer than this chat observation
		} else if !ok && !o.seen.After(a.CheckedAt.Add(-usageOverlayKeep)) {
			continue // an old observation of a window the probe no longer reports
		}
		rl := o.rl
		if i, ok := idx[w]; ok {
			usage[i] = rl
		} else {
			idx[w] = len(usage)
			usage = append(usage, rl)
		}
	}
	a.Usage = usage
	return a
}

// markSandboxedModes disables approval modes a --sandbox worker refuses, and moves the
// default to the highest allowed mode if needed.
func markSandboxedModes(a protocol.AgentAccount) protocol.AgentAccount {
	if len(a.Approvals) == 0 {
		return a
	}
	modes := append([]protocol.AgentApprovalMode(nil), a.Approvals...)
	best := ""
	bestRisk := -1
	for i := range modes {
		if modes[i].Risk > protocol.SandboxMaxRisk {
			modes[i].Disabled = protocol.SandboxDisabledReason
		} else if modes[i].Risk > bestRisk {
			best, bestRisk = modes[i].ID, modes[i].Risk
		}
	}
	a.Approvals = modes
	for _, m := range modes {
		if m.ID == a.DefaultApproval && m.Disabled != "" {
			a.DefaultApproval = best
		}
	}
	return a
}

// ModeRisk returns the risk of approval mode id for an account from the cached report
// (-1 when unknown).
func (c *Capabilities) ModeRisk(accountID, mode string) int {
	c.mu.Lock()
	defer c.mu.Unlock()
	if e, ok := c.cache[accountID]; ok {
		for _, m := range e.acct.Approvals {
			if m.ID == mode {
				return m.Risk
			}
		}
	}
	return -1
}

// usageOverlayKeep is how long a window seen only in chats (or shared by another
// machine) is shown beside a probe that doesn't report it.
const usageOverlayKeep = UsageIdleMax

// readAt is when a window's numbers were read: its ObservedAt, else the probe's time.
func readAt(rl protocol.AgentRateLimit, checked time.Time) time.Time {
	if rl.ObservedAt != nil {
		return *rl.ObservedAt
	}
	return checked
}

// stale reports whether the account's cached probe result is missing or older than TTL.
func (c *Capabilities) stale(id string) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	ent, ok := c.cache[id]
	return !ok || c.opts.Now().Sub(ent.at) >= c.opts.TTL
}

// settleUsageLocked records what a probe found for the account's usage and fills in the
// last reading when it found none (c.mu held):
//
//   - a probe that read usage (wanted) and got windows: the reading is kept (stamped
//     with its time) and the next poll is random(40-80 min) away;
//   - one that read usage but got none for an account that had some: the last reading
//     is shown, labelled, and the poll is retried sooner;
//   - a login and model check between polls (not wanted): the last reading is carried
//     as it is.
func (c *Capabilities) settleUsageLocked(e AccountEntry, res protocol.AgentAccount, wanted bool) protocol.AgentAccount {
	now := c.opts.Now()
	prev, had := c.lastUsage[e.ID]
	if wanted {
		defer c.saveOverlaysLocked()
		if eng, ok := c.opts.Engine(e.Agent); ok {
			if b, ok := eng.(UsageBlocker); ok {
				if until := b.UsageBlockedUntil(e.ID); until.After(now) {
					defer c.sched.Block(e.ID, until)
				}
			}
		}
	}
	if len(res.Usage) > 0 {
		stamp := now.UTC()
		if !wanted && had {
			stamp = prev.At.UTC() // the engine's cached numbers, as old as the last poll
		}
		res.Usage = append([]protocol.AgentRateLimit(nil), res.Usage...)
		for i := range res.Usage {
			if res.Usage[i].ObservedAt == nil {
				t := stamp
				res.Usage[i].ObservedAt = &t
			}
		}
		at := now
		if !wanted && had {
			at = prev.At
		}
		c.lastUsage[e.ID] = savedUsage{Usage: res.Usage, Credits: res.Credits, Plan: res.Plan, Note: res.UsageNote, At: at}
		if wanted {
			c.sched.Checked(e.ID)
		}
		return res
	}
	if wanted {
		if had && res.Auth.State != protocol.AuthLoggedOut {
			c.sched.Retry(e.ID)
		} else {
			// Signed out, or an account that never reports usage (an API key, an agent
			// without a usage source): nothing to retry sooner.
			c.sched.Checked(e.ID)
		}
	}
	if !had || res.Auth.State == protocol.AuthLoggedOut {
		return res
	}
	last := capEntry{acct: protocol.AgentAccount{Usage: prev.Usage, Credits: prev.Credits, Plan: prev.Plan}, at: prev.At}
	if wanted {
		return keepLastUsage(res, last, now)
	}
	if now.Sub(prev.At) > usageCarryMax {
		return res
	}
	res.Usage = prev.Usage
	if res.Credits == nil {
		res.Credits = prev.Credits
	}
	if res.Plan == "" {
		res.Plan = prev.Plan
	}
	res.UsageNote = prev.Note
	return res
}

// usageKeep is how old a last good usage reading may be to stand in for a probe that
// came back without one.
const usageKeep = 2 * time.Hour

// keepLastUsage keeps the last good usage when a probe came back without any for an
// account that isn't signed out (a timeout, an app-server that didn't answer on a busy
// machine): the footer then shows the last reading, labelled, instead of nothing until
// the next probe (SYR-BC18H).
func keepLastUsage(res protocol.AgentAccount, prev capEntry, now time.Time) protocol.AgentAccount {
	if len(res.Usage) > 0 || len(prev.acct.Usage) == 0 || res.Auth.State == protocol.AuthLoggedOut || now.Sub(prev.at) > usageKeep {
		return res
	}
	res.Usage = prev.acct.Usage
	if res.Credits == nil {
		res.Credits = prev.acct.Credits
	}
	if res.Plan == "" {
		res.Plan = prev.acct.Plan
	}
	why := cmpOrStr(res.UsageNote, res.Auth.Detail)
	res.UsageNote = "Last reading from " + prev.at.Local().Format("15:04")
	if why != "" {
		res.UsageNote += " (" + why + ")"
	}
	return res
}

func cmpOrStr(a, b string) string {
	if a != "" {
		return a
	}
	return b
}
