package worker

import (
	"cmp"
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
	"github.com/BryanSant/syre/internal/worker/observe"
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

// DisableAgentDiscoveryEnv=1 (or "true") finds no agent CLIs, skips CLI status commands,
// disables passive process/session discovery, and ignores hook-reported external sessions
// (for mock/e2e environments and tests).
const DisableAgentDiscoveryEnv = "SYRE_DISABLE_AGENT_DISCOVERY"

// agentDiscoveryDisabled reports whether DisableAgentDiscoveryEnv is set to "1" or "true".
func agentDiscoveryDisabled() bool {
	v := strings.ToLower(strings.TrimSpace(os.Getenv(DisableAgentDiscoveryEnv)))
	return v == "1" || v == "true"
}

// newAccountRegistry and chatStatusChecker are replaced by tests so they never run the
// developer's real agent CLIs.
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
		"pi":     chat.NewPiEngine(),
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
	// The subscriptions this machine keeps arrive from the hub (credential.keep); their
	// probe slots live under the state dir (else a fresh temporary directory) and are wiped
	// at every start.
	opts := chat.AccountOptions{Logger: d.logger}
	if dir := d.stateDir(); dir != "" {
		opts.SlotRoot = filepath.Join(dir, "subscription-keep")
	}
	status := chatStatusChecker
	if agentDiscoveryDisabled() {
		// No agent CLIs and no CLI status commands (other packages' tests run daemons
		// with this set); the mock engine needs neither.
		opts.LookPath = func(string) (string, bool) { return "", false }
		status = func(_ context.Context, a chat.Account) protocol.AgentAccount {
			return protocol.AgentAccount{ID: a.ID, Agent: a.Agent, Auth: protocol.AgentAuthStatus{State: protocol.AuthUnknown, Detail: "agent discovery disabled"}}
		}
	}
	d.accounts = newAccountRegistry(opts)
	d.chat = chat.NewManager(chat.ManagerOptions{
		Engines:           BuiltinChatEngines(d.cfg, d.logger),
		Binaries:          d.accounts,
		Sink:              d.sendChatEvent,
		History:           d.fetchChatHistory,
		Logger:            d.logger,
		OnFailure:         d.onChatFailure,
		OnRateLimit:       d.onChatRateLimit,
		OnActivity:        d.activity.UpdateWith,
		OnOpenChatsChange: d.kickHeartbeat,
		KeepOpen:          d.keepChatOpen,
		LaunchGate:        d.agentUpd.beginLaunch,
		MachineName:       d.cfg.Name,
		StateDir:          d.stateDir(),
		// Turn snapshots go to the hub through the snapshot module (spooled).
		OnTurnSnapshot: func(r protocol.TurnSnapshot) {
			if d.snapshots != nil {
				d.snapshots.Record(r)
			}
		},
		// The orchestrator's skills (SYR-BPFVN), kept in syred's state dir.
		SkillPluginDir:        chat.SkillPluginDir(d.stateDir()),
		ResolveWorkspaceRoots: d.workspaceRootConfig,
		ProvisionBindings: func(ctx context.Context, issueSID, requestedRoot string, bindings []protocol.TaskRepoBinding) (chat.ProvisionedCheckouts, error) {
			prov, err := provisionBindings(ctx, d.cfg.AllowedRoots, requestedRoot, issueSID, issueSID, bindings, true, d.cloner(), d.logger)
			if err != nil {
				return chat.ProvisionedCheckouts{}, err
			}
			return chat.ProvisionedCheckouts{
				Workdir:   prov.workdir,
				Checkouts: prov.checkouts,
				BaseSHAs:  prov.checkoutBaseSHAs,
			}, nil
		},
		CheckApproval: func(_, _ string, mode protocol.ApprovalMode) error {
			// The approval modes are Syre's own across engines: full access is the only one
			// above SandboxMaxRisk.
			if d.cfg.Sandbox && protocol.IsFullAccessApproval(mode) {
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
}

// ChatManager returns the agent chat manager (to register engines, and for tests).
func (d *Daemon) ChatManager() *chat.Manager { return d.chat }

// Accounts returns the registry of subscriptions this machine keeps.
func (d *Daemon) Accounts() *chat.AccountRegistry { return d.accounts }

// workspaceRootConfig gathers this machine's locally known workspace root candidates
// for the Auto-mode workspace-root sandbox guard (SYR-QMZXW):
//   - ConfiguredRoots: MachinePolicy.WorkspaceRoots (synced from Machine Settings),
//     followed by syred's AllowedRoots and CheckoutRoots.
//   - ProbedRoots: locally probed WorkspaceRoots from MachineFacts.
//   - WorkdirRoot: this machine's managed issue workdir base.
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

// onSharedUsage takes usage a chat or run on another machine saw for a subscription this
// machine keeps, passed on by the hub: a rider, so its own poll moves out.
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
// them right away when they changed (e.g. a window just became exhausted). A subscription
// another machine keeps gets it through the hub instead.
func (d *Daemon) onChatRateLimit(accountID string, rl protocol.AgentRateLimit) {
	if _, kept := d.accounts.Entry(accountID); !kept {
		if accountID != "" && rl.Window != "" {
			d.sendJSON(protocol.MsgAgentUsageObserved, protocol.AgentUsageShared{AccountID: accountID, Usage: []protocol.AgentRateLimit{rl}})
		}
		return
	}
	if d.caps.NoteRateLimit(accountID, rl) {
		d.pushCapabilities()
	}
}

// onCredentialKeep takes the set of subscriptions the hub has this machine keep, and
// re-probes them when it changed.
func (d *Daemon) onCredentialKeep(p protocol.CredentialKeep) {
	if d.accounts.Keep(p.Leases) {
		d.caps.Invalidate("")
		d.requestCapabilities()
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
		if p.IssueSID != "" {
			work = protocol.WorkIssue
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
			if p.Discard || p.Forget {
				if p.Discard {
					d.chat.DiscardChat(p.ChatID)
				} else {
					d.chat.ForgetChat(p.ChatID)
				}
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
	case protocol.MsgCredentialKeep:
		if p, err := protocol.DecodePayload[protocol.CredentialKeep](env); err == nil {
			d.onCredentialKeep(p)
		} else {
			d.logger.Warn("decode credential.keep failed", "err", err)
		}
	case protocol.MsgCredentialRefresh:
		if p, err := protocol.DecodePayload[protocol.CredentialRefresh](env); err == nil {
			chats := 0
			if d.chat != nil {
				chats = d.chat.RefreshCredential(p.Lease)
			}
			tasks := 0
			if d.runner != nil {
				tasks = d.runner.RefreshCredential(p.Lease)
			}
			if chats > 0 || tasks > 0 {
				d.logger.Debug("refreshed active credential slots", "subscription_id", p.Lease.SubscriptionID, "chats", chats, "tasks", tasks)
			}
		} else {
			d.logger.Warn("decode credential.refresh failed", "err", err)
		}
	case protocol.MsgAgentUsageShared:
		if p, err := protocol.DecodePayload[protocol.AgentUsageShared](env); err == nil {
			d.onSharedUsage(p)
		}
	case protocol.MsgAgentCapabilitiesRefresh:
		var req capabilitiesRefreshRequest
		if len(env.Payload) > 0 {
			if err := json.Unmarshal(env.Payload, &req); err != nil {
				// Read as an empty request: every subscription is probed again.
				d.logger.Warn("decode agent.capabilities.refresh failed", "err", err)
			}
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

// shutdownChat closes every agent chat engine, then wipes the kept subscriptions' slots
// so no credential outlives syred on disk.
func (d *Daemon) shutdownChat() {
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	d.chat.Shutdown(ctx)
	d.accounts.Close()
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

// chatNodeDetail reads one node's detail for a Syre-owned agent chat:
// background shells read their output file (checked against the agent's output rule);
// sub-agents combine the agent's on-disk transcript (observe.ReadSubagent) with live
// wire events buffered in chat.Manager.
func (d *Daemon) chatNodeDetail(ctx context.Context, req protocol.NodeDetailRequest) protocol.NodeDetail {
	res := protocol.NodeDetail{NodeID: req.NodeID}
	if d.chat == nil {
		res.Reason = "This machine is not running agent chats."
		return res
	}
	info := d.chat.ChatJobInfo(req.ChatID, req.NodeID)
	if !info.Found {
		res.Reason = "This machine no longer tracks that chat."
		return res
	}
	var job protocol.ActivityNode
	hasJob := false
	if d.activity != nil {
		for _, j := range d.activity.Nodes("chat:" + req.ChatID) {
			if j.ID == req.NodeID || (j.ToolCallID != "" && j.ToolCallID == req.NodeID) || (j.AgentTaskID != "" && j.AgentTaskID == req.NodeID) {
				job, hasJob = j, true
				break
			}
		}
	}
	if hasJob && job.Kind == protocol.NodeShell {
		if info.OutputFile == "" && job.AgentTaskID != "" {
			info.OutputFile = d.chat.ChatJobInfo(req.ChatID, job.AgentTaskID).OutputFile
		}
		return shellJobDetail(res, observedJob{agent: info.Agent, job: job, outputFile: info.OutputFile})
	}
	if !hasJob {
		job = protocol.ActivityNode{ID: req.NodeID, ToolCallID: req.NodeID, Kind: protocol.NodeSubagent, AgentType: info.AgentType}
	}
	var disk observe.SubagentDetail
	if obs := d.observed(); obs != nil && info.AgentSessionID != "" {
		if sp := obs.SessionPath(info.Agent, info.AgentSessionID, info.Cwd); sp != "" {
			disk = observe.ReadSubagent(ctx, info.Agent, sp, info.AgentSessionID, job)
		}
	}
	// Prefer whichever source (on-disk transcript vs in-memory live wire stream) has more
	// events; merge prompt and agent type from both so neither is lost.
	if disk.Available && (len(disk.Events) >= len(info.Events) && (len(disk.Events) > 0 || disk.Prompt != "")) {
		res.Available = true
		res.Prompt = cmp.Or(disk.Prompt, info.Prompt)
		res.AgentType = cmp.Or(disk.AgentType, info.AgentType, job.AgentType)
		res.Events = disk.Events
		res.EventsTruncated = disk.Truncated
		return res
	}
	if len(info.Events) > 0 || info.Prompt != "" {
		res.Available = true
		res.Prompt = cmp.Or(info.Prompt, disk.Prompt)
		res.AgentType = cmp.Or(info.AgentType, disk.AgentType, job.AgentType)
		res.Events = info.Events
		res.EventsTruncated = info.Truncated
		return res
	}
	if disk.Available {
		res.Available = true
		res.AgentType = cmp.Or(disk.AgentType, info.AgentType, job.AgentType)
		return res
	}
	res.Reason = cmp.Or(disk.Reason, "No steps recorded for this sub-agent yet.")
	return res
}

// userMessage is an error whose text is a complete sentence shown to the user.
type userMessage string

func (m userMessage) Error() string { return string(m) }
