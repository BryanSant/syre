package worker

import (
	"context"
	"encoding/json/v2"
	"log/slog"
	"math/rand/v2"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/BryanSant/syre/internal/config"
	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/worker/chat"
)

// Agent chat wiring: hub messages → chat.Manager; events and capabilities → hub as
// control messages (never dropped like live PTY data).

// DefaultCapabilitiesInterval is how often agent capabilities are re-sent: each round
// waits a random 80-120 % of it, and its probes start spread over capabilitiesSpread, so
// machines and accounts don't check in step (SYR-6RN0G). Usage is polled on its own
// schedule (chat.UsageSchedule, SYR-1KR5E).
const DefaultCapabilitiesInterval = 10 * time.Minute

// capabilitiesSpread is the longest random delay before one account's periodic probe.
const capabilitiesSpread = 30 * time.Second

// usageTimerMax is the longest the usage timer sleeps: accounts added, or polls moved
// without a wake, are seen within it.
const usageTimerMax = time.Minute

// observedUsageFresh is how old a reading in an outside session's records may be to be
// used; an exhausted window is used while its reset time is ahead whatever its age.
const observedUsageFresh = 30 * time.Minute

// DisableAgentDiscoveryEnv=1 (or "true") limits agent accounts to configured and mock ones,
// skips CLI status commands, disables passive process/session discovery, and ignores
// hook-reported external sessions (for mock/e2e environments and tests).
const DisableAgentDiscoveryEnv = "SYRE_DISABLE_AGENT_DISCOVERY"

// agentDiscoveryDisabled reports whether DisableAgentDiscoveryEnv is set to "1" or "true".
func agentDiscoveryDisabled() bool {
	v := strings.ToLower(strings.TrimSpace(os.Getenv(DisableAgentDiscoveryEnv)))
	return v == "1" || v == "true"
}

// newAccountRegistry and chatStatusChecker are replaced by tests so they never run the
// developer's real agent CLIs or read their home directory.
var (
	newAccountRegistry = chat.NewAccountRegistry
	chatStatusChecker  chat.StatusChecker
)

// BuiltinChatEngines returns the chat engines syred registers at startup: claude
// (stream-json), codex (app-server) and, with --enable-mock-driver, the mock engine.
// The ACP engine (grok, agy, copilot, muse) is added by registerACPEngines.
var BuiltinChatEngines = func(cfg config.WorkerConfig, logger *slog.Logger) map[string]chat.Engine {
	engines := map[string]chat.Engine{
		"claude": chat.NewClaudeEngine(),
		"codex":  chat.NewCodexEngine(),
	}
	registerACPEngines(engines)
	if cfg.EnableMockDriver {
		engines[chat.MockAgent] = chat.NewMockEngine()
	}
	return engines
}

func (d *Daemon) initChat() {
	d.capRefresh = make(chan struct{}, 1)
	d.capPush = make(chan struct{}, 1)
	d.usageWake = make(chan struct{}, 1)
	opts := chat.AccountOptions{
		Configured: d.cfg.Accounts,
		EnableMock: d.cfg.EnableMockDriver,
		Logger:     d.logger,
	}
	status := chatStatusChecker
	if agentDiscoveryDisabled() {
		// Only configured and mock accounts; no PATH discovery, wrapper import or CLI
		// status commands (other packages' tests run daemons with this set).
		opts.LookPath = func(string) (string, bool) { return "", false }
		opts.DisableWrappers = true
		status = func(_ context.Context, a chat.Account) protocol.AgentAccount {
			return protocol.AgentAccount{ID: a.ID, Agent: a.Agent, Auth: protocol.AgentAuthStatus{State: protocol.AuthUnknown, Detail: "agent discovery disabled"}}
		}
	}
	d.accounts = newAccountRegistry(opts)
	d.chat = chat.NewManager(chat.ManagerOptions{
		Engines:           BuiltinChatEngines(d.cfg, d.logger),
		Accounts:          d.accounts,
		Sink:              d.sendChatEvent,
		Logger:            d.logger,
		OnFailure:         d.onChatFailure,
		OnRateLimit:       d.onChatRateLimit,
		OnActivity:        d.activity.Update,
		OnOpenChatsChange: d.kickHeartbeat,
		MachineName:       d.cfg.Name,
		// The orchestrator's skills (SYR-BPFVN), kept in syred's state dir.
		SkillPluginDir:        chat.SkillPluginDir(d.stateDir()),
		ResolveWorkspaceRoots: d.workspaceRootConfig,
		ProvisionBindings: func(ctx context.Context, ticketSID, requestedRoot string, bindings []protocol.TaskRepoBinding) (chat.ProvisionedWorktrees, error) {
			prov, err := provisionBindings(ctx, d.cfg.AllowedRoots, requestedRoot, ticketSID, bindings, true, d.logger)
			if err != nil {
				return chat.ProvisionedWorktrees{}, err
			}
			return chat.ProvisionedWorktrees{
				Workdir:   prov.workdir,
				Worktrees: prov.worktrees,
				BaseSHAs:  prov.worktreeBaseSHAs,
			}, nil
		},
		CheckApproval: func(agent, accountID, mode string) error {
			if !d.cfg.Sandbox || d.caps == nil {
				return nil
			}
			if accountID == "" {
				accountID = agent // default accounts use the agent name as id
			}
			if d.caps.ModeRisk(accountID, mode) > protocol.SandboxMaxRisk {
				return userMessage(protocol.SandboxDisabledReason)
			}
			return nil
		},
	})
	// Accounts with no saved schedule are first polled spread over syred's first
	// minutes; mock and e2e setups (no discovery) read usage at once.
	spread := chat.DefaultUsageStartSpread
	if agentDiscoveryDisabled() {
		spread = 0
	}
	d.caps = chat.NewCapabilities(chat.CapabilitiesOptions{
		Accounts: d.accounts,
		Engine:   d.chat.Engine,
		Status:   status,
		Logger:   d.logger,
		// Exhausted windows, last readings and the poll schedule survive a syred restart
		// (no secrets stored).
		PersistPath: usageCachePath(d.stateDir()),
		Schedule:    chat.NewUsageSchedule(chat.UsageScheduleOptions{StartSpread: spread}),
		Sandboxed:   d.cfg.Sandbox,
	})
	d.runner.SetAccounts(d.accounts)
}

// ChatManager returns the agent chat manager (to register engines, and for tests).
func (d *Daemon) ChatManager() *chat.Manager { return d.chat }

// Accounts returns the agent account registry.
func (d *Daemon) Accounts() *chat.AccountRegistry { return d.accounts }

// workspaceRootConfig gathers this machine's locally known workspace root candidates
// for the Auto-mode workspace-root sandbox guard (SYR-QMZXW):
//   - ConfiguredRoots: MachinePolicy.WorkspaceRoots (synced from Machine Settings),
//     followed by syred's AllowedRoots and CheckoutRoots.
//   - ProbedRoots: locally probed WorkspaceRoots from MachineFacts.
//   - WorkdirRoot: this machine's managed ticket workdir base.
func (d *Daemon) workspaceRootConfig() chat.WorkspaceRootConfig {
	var cfg chat.WorkspaceRootConfig
	if pol := d.policySnapshot(); pol != nil && len(pol.WorkspaceRoots) > 0 {
		cfg.ConfiguredRoots = append(cfg.ConfiguredRoots, pol.WorkspaceRoots...)
	}
	cfg.ConfiguredRoots = append(cfg.ConfiguredRoots, d.cfg.AllowedRoots...)
	cfg.ConfiguredRoots = append(cfg.ConfiguredRoots, d.cfg.CheckoutRoots...)

	d.factsMu.Lock()
	if d.lastFacts != nil {
		cfg.WorkdirRoot = d.lastFacts.WorkdirRoot
		for _, wf := range d.lastFacts.WorkspaceRoots {
			if p := strings.TrimSpace(wf.Path); p != "" {
				cfg.ProbedRoots = append(cfg.ProbedRoots, p)
			}
		}
	}
	d.factsMu.Unlock()

	if cfg.WorkdirRoot == "" && d.runner != nil {
		if root, err := d.runner.peekWorkdirRoot(); err == nil {
			cfg.WorkdirRoot = root
		}
	}
	return cfg
}

// RegisterChatEngine registers e for its agent and refreshes capabilities.
func (d *Daemon) RegisterChatEngine(e chat.Engine) {
	d.chat.Register(e)
	d.caps.Invalidate("")
	d.requestCapabilities()
}

func (d *Daemon) requestCapabilities() {
	select {
	case d.capRefresh <- struct{}{}:
	default:
	}
}

func (d *Daemon) pushCapabilities() {
	select {
	case d.capPush <- struct{}{}:
	default:
	}
}

// wakeUsage re-arms the usage timer (a poll was pulled in).
func (d *Daemon) wakeUsage() {
	select {
	case d.usageWake <- struct{}{}:
	default:
	}
}

// onObservedUsage folds the windows an outside session's records reported (codex's
// token_count, claude's limit hits) into the account's usage as riders, and pushes them
// when they changed. Old readings (a first read of a long transcript) are skipped; a
// limit hit that names no window asks for a poll instead.
func (d *Daemon) onObservedUsage(accountID string, usage []protocol.AgentRateLimit) {
	if d.caps == nil || accountID == "" {
		return
	}
	list, expedite := freshObservedUsage(usage, time.Now())
	if expedite {
		d.caps.ExpediteUsage(accountID)
		d.wakeUsage()
	}
	if len(list) > 0 && d.caps.NoteUsage(accountID, list) {
		d.pushCapabilities()
	}
}

// freshObservedUsage keeps the newest fresh reading of each window an outside session
// reported (or an exhausted one whose reset is ahead), in first-seen order. expedite
// says a fresh limit hit named no window: a poll should find out which.
func freshObservedUsage(usage []protocol.AgentRateLimit, now time.Time) (list []protocol.AgentRateLimit, expedite bool) {
	latest := map[string]protocol.AgentRateLimit{}
	var order []string
	for _, rl := range usage {
		fresh := rl.ObservedAt == nil || now.Sub(*rl.ObservedAt) < observedUsageFresh
		live := rl.State == "exhausted" && rl.ResetsAt != nil && rl.ResetsAt.After(now)
		if !fresh && !live {
			continue
		}
		if rl.Window == "" {
			expedite = expedite || fresh
			continue
		}
		if prev, ok := latest[rl.Window]; ok {
			if prev.ObservedAt != nil && rl.ObservedAt != nil && rl.ObservedAt.Before(*prev.ObservedAt) {
				continue
			}
		} else {
			order = append(order, rl.Window)
		}
		latest[rl.Window] = rl
	}
	for _, w := range order {
		list = append(list, latest[w])
	}
	return list, expedite
}

// onObservedActive tells the usage schedule an account's agent runs outside Syre without
// reporting usage: its next poll comes sooner (SYR-MTW39).
func (d *Daemon) onObservedActive(accountID string) {
	if d.caps != nil && accountID != "" && d.caps.NoteActivity(accountID) {
		d.wakeUsage()
	}
}

// onSharedUsage takes usage another machine read for the same subscription, passed on by
// the hub (SYR-SJ418): a rider, so this machine needn't poll it too.
func (d *Daemon) onSharedUsage(p protocol.AgentUsageShared) {
	if d.caps == nil || p.AccountID == "" || len(p.Usage) == 0 {
		return
	}
	if d.caps.NoteUsage(p.AccountID, p.Usage) {
		d.pushCapabilities()
	}
	d.wakeUsage()
}

// jitterInterval returns a random 80-120 % of iv.
func jitterInterval(iv time.Duration) time.Duration {
	return iv*4/5 + time.Duration(rand.Int64N(int64(iv*2/5)+1))
}

// usageWait is how long the usage timer sleeps: until the next account's poll, within
// [1 s, usageTimerMax].
func (d *Daemon) usageWait() time.Duration {
	next, ok := d.caps.NextUsage()
	if !ok {
		return usageTimerMax
	}
	return min(max(time.Until(next), time.Second), usageTimerMax)
}

// onChatFailure re-probes an account after an auth failure (rate-limited inside
// Capabilities.Invalidate, so a failing account is never probed in a loop). Usage-limit
// failures arrive through onChatRateLimit and only patch the cached report.
func (d *Daemon) onChatFailure(_, accountID string, err protocol.AgentChatError) {
	if err.Kind == protocol.ErrKindAuth && d.caps.Invalidate(accountID) {
		d.requestCapabilities()
	}
}

// onChatRateLimit folds window state seen in a chat into the cached capabilities and pushes
// them right away when they changed (e.g. a window just became exhausted).
func (d *Daemon) onChatRateLimit(accountID string, rl protocol.AgentRateLimit) {
	if d.caps.NoteRateLimit(accountID, rl) {
		d.pushCapabilities()
	}
}

// sendChatEvent spools a chat event (daemon_spool.go): it reaches the hub in order after
// a disconnect, a hub sleep or a daemon restart.
func (d *Daemon) sendChatEvent(ev protocol.AgentChatEvent) {
	if ev.Kind == protocol.EventSessionReady && ev.AgentSessionID != "" && d.discovery != nil && d.discovery.observed != nil {
		// The chat's own session in the agent's store is managed, not observed.
		// The event doesn't name the agent, and asking the chat manager here could
		// re-enter it: mark the id for any agent.
		d.discovery.observed.MarkManaged("", ev.AgentSessionID)
	}
	d.sendJSON(protocol.MsgAgentChatEvent, ev)
}

// activeChats lists the chats open on this daemon for worker.hello.
func (d *Daemon) activeChats() []protocol.ActiveChatInfo {
	if d.chat == nil {
		return nil
	}
	var out []protocol.ActiveChatInfo
	for _, c := range d.chat.Chats() {
		if c.Open || c.TurnActive {
			out = append(out, protocol.ActiveChatInfo{ChatID: c.ChatID, TurnActive: c.TurnActive, LastSeq: c.LastSeq})
		}
	}
	return out
}

// activeChatIDs lists the chat IDs currently alive on this daemon for heartbeats.
func (d *Daemon) activeChatIDs() []string {
	if d.chat == nil {
		return nil
	}
	var out []string
	for _, c := range d.chat.Chats() {
		if c.Open || c.TurnActive {
			out = append(out, c.ChatID)
		}
	}
	return out
}

func (d *Daemon) sendCapabilities(rep protocol.AgentCapabilitiesReport) {
	if rep.Accounts == nil {
		rep.Accounts = []protocol.AgentAccount{}
	}
	d.sendJSON(protocol.MsgAgentCapabilities, rep)
	// Legacy worker.quotas, now sourced from the capabilities usage (real sources only).
	if qs := quotasFromCapabilities(rep, d.cfg.WorkerID); len(qs) > 0 {
		d.sendJSON(protocol.MsgWorkerQuotas, protocol.WorkerQuotasPayload{Quotas: qs})
	}
}

// capabilitiesLoop sends agent capabilities after hello, every CapabilitiesInterval, on
// refresh requests, and (from cache) whenever chat usage changes. It runs per connection.
func (d *Daemon) capabilitiesLoop(ctx context.Context) {
	interval := d.CapabilitiesInterval
	if interval <= 0 {
		interval = DefaultCapabilitiesInterval
	}
	probe := func(spread time.Duration) {
		rep := d.caps.ReportSpread(ctx, false, spread)
		if ctx.Err() == nil {
			d.sendCapabilities(rep)
		}
	}
	probe(0)
	t := time.NewTimer(jitterInterval(interval))
	defer t.Stop()
	u := time.NewTimer(d.usageWait())
	defer u.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			probe(min(capabilitiesSpread, interval/4))
			t.Reset(jitterInterval(interval))
		case <-u.C:
			// Each account's usage is polled when its own time comes (SYR-1KR5E).
			if d.caps.PollDueUsage(ctx) && ctx.Err() == nil {
				d.sendCapabilities(d.caps.Cached())
			}
			u.Reset(d.usageWait())
		case <-d.usageWake:
			u.Reset(d.usageWait())
		case <-d.capRefresh:
			probe(0)
			u.Reset(d.usageWait()) // an explicit refresh may have pulled a poll in
		case <-d.capPush:
			d.sendCapabilities(d.caps.Cached())
		}
	}
}

// capabilitiesRefreshRequest is the optional payload of agent.capabilities.refresh.
type capabilitiesRefreshRequest struct {
	AccountID string `json:"account_id,omitempty"`
	// Usage asks for the account's usage windows to be read too (setup-token Claude
	// accounts): "auto" only when it has not reported for 30 minutes, "now" always.
	Usage string `json:"usage,omitempty"`
}

// handleChatMessage routes agent chat messages. It never blocks the read loop: the
// manager runs each chat's operations on that chat's own goroutine.
func (d *Daemon) handleChatMessage(env protocol.Envelope) bool {
	switch env.Type {
	case protocol.MsgAgentChatOpen:
		p, err := protocol.DecodePayload[protocol.AgentChatOpen](env)
		if err != nil {
			d.logger.Warn("decode agent.chat.open failed", "err", err)
			break
		}
		work := protocol.WorkChat
		if p.TicketSID != "" {
			work = protocol.WorkTicket
		}
		if msg := d.admissionRefusal(work, p.ChatID); msg != "" {
			d.sendChatEvent(protocol.AgentChatEvent{
				ChatID: p.ChatID,
				Kind:   protocol.EventError,
				Status: protocol.ChatStatusFailed,
				At:     time.Now().UTC(),
				Error:  &protocol.AgentChatError{Kind: protocol.ErrKindOther, Message: msg},
			})
			break
		}
		p.MCPServers = d.relayMCPServers(p.ChatID, p.MCPServers)
		d.chat.Open(p)
	case protocol.MsgAgentChatPrompt:
		if p, err := protocol.DecodePayload[protocol.AgentChatPrompt](env); err == nil {
			d.chat.Prompt(p)
		} else {
			d.logger.Warn("decode agent.chat.prompt failed", "err", err)
		}
	case protocol.MsgAgentChatRespond:
		if p, err := protocol.DecodePayload[protocol.AgentChatRespond](env); err == nil {
			d.chat.Respond(p)
		}
	case protocol.MsgAgentChatControl:
		if p, err := protocol.DecodePayload[protocol.AgentChatControl](env); err == nil {
			d.chat.Control(p)
		}
	case protocol.MsgAgentChatClose:
		if p, err := protocol.DecodePayload[protocol.AgentChatClose](env); err == nil {
			if p.Discard {
				d.chat.DiscardChat(p.ChatID)
				d.activity.Forget("chat:" + p.ChatID)
				d.shells.Forget("chat:" + p.ChatID)
			} else if p.CancelTurn {
				grace := time.Duration(protocol.NormalizeStopGraceS(p.GraceS)) * time.Second
				d.chat.StopChat(p.ChatID, grace)
			} else {
				d.chat.CloseChat(p.ChatID)
			}
		}
	case protocol.MsgAgentChatSuspend:
		if p, err := protocol.DecodePayload[protocol.AgentChatSuspend](env); err == nil {
			d.chat.Suspend(p.ChatID)
		}
	case protocol.MsgAgentChatResume:
		if p, err := protocol.DecodePayload[protocol.AgentChatSuspend](env); err == nil {
			d.chat.Resume(p.ChatID)
		}
	case protocol.MsgAgentUsageShared:
		if p, err := protocol.DecodePayload[protocol.AgentUsageShared](env); err == nil {
			d.onSharedUsage(p)
		}
	case protocol.MsgAgentCapabilitiesRefresh:
		var req capabilitiesRefreshRequest
		if len(env.Payload) > 0 {
			_ = json.Unmarshal(env.Payload, &req)
		}
		if req.Usage != "" && req.AccountID != "" {
			go d.refreshAccountUsage(req.AccountID, req.Usage == "auto")
			break
		}
		// An explicit refresh always re-probes (it bypasses the failure rate limit).
		d.caps.Forget(req.AccountID)
		d.requestCapabilities()
	default:
		return false
	}
	return true
}

// refreshAccountUsage runs the account's usage probe (a setup-token Claude account has no
// usage endpoint) and, when one ran, re-probes the account so its windows reach the hub.
func (d *Daemon) refreshAccountUsage(accountID string, onlyIfStale bool) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	ran, err := d.caps.RefreshUsage(ctx, accountID, onlyIfStale)
	if err != nil {
		d.logger.Warn("usage probe failed", "account", accountID, "err", err)
	}
	if ran || !onlyIfStale {
		d.caps.Forget(accountID)
		d.requestCapabilities()
	}
}

// shutdownChat closes every agent chat engine.
func (d *Daemon) shutdownChat() {
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	d.chat.Shutdown(ctx)
}

// usageCachePath is <state dir>/usage-cache.json ("" when there is no state dir).
func usageCachePath(dir string) string {
	if dir == "" {
		dir = defaultStateDir()
	}
	if dir == "" {
		return ""
	}
	return filepath.Join(dir, "usage-cache.json")
}

// userMessage is an error whose text is a complete sentence shown to the user.
type userMessage string

func (m userMessage) Error() string { return string(m) }
