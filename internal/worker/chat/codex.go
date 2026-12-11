package chat

// codexEngine drives `codex app-server` (JSON-RPC over stdio): one process per chat,
// a thread per chat (thread/start or thread/resume) and turn/start per user message with
// per-turn model / effort / approvalPolicy / sandboxPolicy. Approval requests arrive as
// server->client requests (item/commandExecution/requestApproval, ...).
//
// Login is checked first (`codex login status`, then account/read): a logged-out codex
// otherwise retries a 401 websocket several times before failing.

import (
	"cmp"
	"context"
	"encoding/json/jsontext"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/textutil"
	"github.com/BryanSant/syre/internal/worker/digest"
	"github.com/BryanSant/syre/internal/worker/proctree"
)

const (
	codexInitTimeout = 60 * time.Second
	codexCallTimeout = 60 * time.Second
)

type codexEngine struct {
	launch      ccLauncher
	run         ccRunner
	now         func() time.Time
	initTimeout time.Duration
	cancelGrace time.Duration
	probeDir    string
	trace       func(dir string, line []byte)
}

// NewCodexEngine returns the engine for the codex CLI.
func NewCodexEngine() Engine { return newCodexEngine() }

func newCodexEngine() *codexEngine {
	return &codexEngine{
		launch:      ccExecLaunch,
		run:         ccExecRun,
		now:         time.Now,
		initTimeout: codexInitTimeout,
		cancelGrace: claudeCancelGrace,
		probeDir:    os.TempDir(),
	}
}

func (e *codexEngine) Agent() string { return "codex" }

func (e *codexEngine) spec(acct Account, dir string, args ...string) ccSpec {
	bin := acct.Binary
	if bin == "" {
		bin = "codex"
	}
	return ccSpec{
		Binary: bin,
		Args:   append(append([]string(nil), acct.ArgsPrefix...), args...),
		Env:    ccBuildEnv(acct.Env, []string{"CLAUDECODE", "CLAUDE_CODE_ENTRYPOINT"}),
		Dir:    dir,
	}
}

func codexLabel(acct Account) string {
	if acct.Label != "" {
		return acct.Label
	}
	return "Codex"
}

// loginStatus runs `codex login status` (exit 1 = not logged in).
func (e *codexEngine) loginStatus(ctx context.Context, acct Account) (loggedIn bool, text string, err error) {
	cctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	out, code, err := e.run(cctx, e.spec(acct, e.probeDir, "login", "status"))
	if err != nil {
		return false, "", err
	}
	return code == 0, strings.TrimSpace(string(out)), nil
}

type codexAccountRead struct {
	Account *struct {
		Type          string `json:"type"`
		Email         string `json:"email"`
		PlanType      string `json:"planType"`
		WorkspaceName string `json:"workspaceName"`
	} `json:"account"`
	RequiresOpenaiAuth bool `json:"requiresOpenaiAuth"`
}

// --- approval modes -----------------------------------------------------------------------

func codexApprovalModes() []protocol.AgentApprovalMode {
	return []protocol.AgentApprovalMode{
		{ID: protocol.ApprovalModePlan, Label: "Plan", Description: "Read-only planning and exploration; no file edits or mutating commands.", Risk: 1, Icon: protocol.ApprovalIconEye},
		{ID: protocol.ApprovalModeAsk, Label: "Ask", Description: "Strict human gate: asks before untrusted commands and edits.", Risk: 2, Icon: protocol.ApprovalIconShield},
		{ID: protocol.ApprovalModeAuto, Label: "Auto", Description: "Codex's built-in workspace mode: works in the workspace sandbox and asks when going beyond it.", Risk: 3, Icon: protocol.ApprovalIconShieldCheck},
		{ID: protocol.ApprovalModeFullAccess, Label: "Full access", Description: "No sandbox and no approvals (danger-full-access).", Risk: 4, Icon: protocol.ApprovalIconShieldAlert},
	}
}

// codexMode maps a Syre approval mode id to codex's -a / -s values.
func codexMode(id protocol.ApprovalMode) (approval, sandbox string) {
	switch protocol.NormalizeApprovalMode(id) {
	case protocol.ApprovalModePlan:
		return "on-request", "read-only"
	case protocol.ApprovalModeAsk:
		return "untrusted", "workspace-write"
	case protocol.ApprovalModeFullAccess:
		return "never", "danger-full-access"
	case protocol.ApprovalModeAuto:
	}
	return "on-request", "workspace-write"
}

func codexModeID(id protocol.ApprovalMode) protocol.ApprovalMode {
	return protocol.NormalizeApprovalMode(id)
}

// codexSandboxPolicy is the turn/start sandboxPolicy for a sandbox mode.
func codexSandboxPolicy(sandbox, cwd string) map[string]any {
	switch sandbox {
	case "read-only":
		return map[string]any{"type": "readOnly", "networkAccess": false}
	case "danger-full-access":
		return map[string]any{"type": "dangerFullAccess"}
	}
	roots := []string{}
	if cwd != "" {
		roots = append(roots, cwd)
	}
	return map[string]any{"type": "workspaceWrite", "writableRoots": roots, "networkAccess": false, "excludeTmpdirEnvVar": false, "excludeSlashTmp": false}
}

// --- models / rate limits -----------------------------------------------------------------

type codexModel struct {
	ID                        string `json:"id"`
	Model                     string `json:"model"`
	DisplayName               string `json:"displayName"`
	Description               string `json:"description"`
	Hidden                    bool   `json:"hidden"`
	IsDefault                 bool   `json:"isDefault"`
	DefaultReasoningEffort    string `json:"defaultReasoningEffort"`
	SupportedReasoningEfforts []struct {
		ReasoningEffort string `json:"reasoningEffort"`
		Description     string `json:"description"`
	} `json:"supportedReasoningEfforts"`
}

func codexListModels(ctx context.Context, c *codexConn) ([]protocol.AgentModel, string, error) {
	var out []protocol.AgentModel
	def := ""
	var cursor *string
	for page := 0; page < 10; page++ {
		params := map[string]any{}
		if cursor != nil {
			params["cursor"] = *cursor
		}
		raw, err := c.call(ctx, "model/list", params)
		if err != nil {
			return out, def, err
		}
		var r struct {
			Data       []codexModel `json:"data"`
			NextCursor *string      `json:"nextCursor"`
		}
		if err := unmarshal(raw, &r); err != nil {
			return out, def, err
		}
		for _, m := range r.Data {
			if m.Hidden {
				continue
			}
			am := protocol.AgentModel{ID: m.ID, DisplayName: m.DisplayName, Description: m.Description, IsDefault: m.IsDefault, DefaultEffort: m.DefaultReasoningEffort}
			if am.DisplayName == "" {
				am.DisplayName = m.ID
			}
			for _, eff := range m.SupportedReasoningEfforts {
				label, short := ccEffortLabel(eff.ReasoningEffort)
				am.Efforts = append(am.Efforts, protocol.AgentEffort{ID: eff.ReasoningEffort, Label: label, Short: short})
			}
			if m.IsDefault {
				def = m.ID
			}
			out = append(out, am)
		}
		if r.NextCursor == nil || *r.NextCursor == "" {
			break
		}
		cursor = r.NextCursor
	}
	return out, def, nil
}

type codexRateWindow struct {
	UsedPercent        float64 `json:"usedPercent"`
	WindowDurationMins *int64  `json:"windowDurationMins"`
	ResetsAt           *int64  `json:"resetsAt"`
}

type codexRateSnapshot struct {
	LimitID              string           `json:"limitId"`
	LimitName            *string          `json:"limitName"`
	Primary              *codexRateWindow `json:"primary"`
	Secondary            *codexRateWindow `json:"secondary"`
	PlanType             string           `json:"planType"`
	RateLimitReachedType *string          `json:"rateLimitReachedType"`
	Credits              *struct {
		HasCredits bool   `json:"hasCredits"`
		Unlimited  bool   `json:"unlimited"`
		Balance    string `json:"balance"`
	} `json:"credits"`
}

// codexRateRead is account/rateLimits/read's answer: the default limit and every
// limit by id (per-model limits beside the default "codex" one).
type codexRateRead struct {
	RateLimits          *codexRateSnapshot           `json:"rateLimits"`
	RateLimitsByLimitID map[string]codexRateSnapshot `json:"rateLimitsByLimitId"`
}

// usage is the windows of the default limit, then of every other limit as labelled
// windows ("five_hour_<name>": the UI shows "5-hour Name").
func (r codexRateRead) usage() []protocol.AgentRateLimit {
	out := codexLimits(r.RateLimits)
	base := "codex"
	if r.RateLimits != nil && r.RateLimits.LimitID != "" {
		base = r.RateLimits.LimitID
	}
	ids := make([]string, 0, len(r.RateLimitsByLimitID))
	for id := range r.RateLimitsByLimitID {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	for _, id := range ids {
		if id == base {
			continue
		}
		snap := r.RateLimitsByLimitID[id]
		label := id
		if snap.LimitName != nil && strings.TrimSpace(*snap.LimitName) != "" {
			label = *snap.LimitName
		}
		slug := codexLimitSlug(label)
		for _, rl := range codexLimits(&snap) {
			rl.Window += "_" + slug
			out = append(out, rl)
		}
	}
	return out
}

// credits is the plan's credit balance, when it has one.
func (r codexRateRead) credits() *protocol.AgentCredits {
	c := r.RateLimits
	if c == nil || c.Credits == nil || !c.Credits.HasCredits && !c.Credits.Unlimited {
		return nil
	}
	return &protocol.AgentCredits{Balance: c.Credits.Balance, Unlimited: c.Credits.Unlimited}
}

// codexLimitSlug makes a limit's name a window suffix: lower case, words joined by "_".
func codexLimitSlug(s string) string {
	var b strings.Builder
	sep := false
	for _, r := range strings.ToLower(strings.TrimSpace(s)) {
		if r >= 'a' && r <= 'z' || r >= '0' && r <= '9' || r == '.' {
			if sep && b.Len() > 0 {
				b.WriteByte('_')
			}
			b.WriteRune(r)
			sep = false
		} else {
			sep = true
		}
	}
	return b.String()
}

func codexWindowName(w *codexRateWindow, fallback string) string {
	if w.WindowDurationMins == nil {
		return fallback
	}
	switch m := *w.WindowDurationMins; {
	case m == 300:
		return "five_hour"
	case m == 10080:
		return "seven_day"
	case m == 1440:
		return "daily"
	case m >= 40000 && m <= 46000:
		return "monthly"
	case m%60 == 0:
		return fmt.Sprintf("%d_hour", m/60)
	default:
		return fmt.Sprintf("%d_min", m)
	}
}

// codexLimits converts a rate-limit snapshot into windows.
func codexLimits(s *codexRateSnapshot) []protocol.AgentRateLimit {
	if s == nil {
		return nil
	}
	var out []protocol.AgentRateLimit
	reached := s.RateLimitReachedType != nil && *s.RateLimitReachedType != ""
	for i, w := range []*codexRateWindow{s.Primary, s.Secondary} {
		if w == nil {
			continue
		}
		rl := protocol.AgentRateLimit{Window: codexWindowName(w, []string{"primary", "secondary"}[i]), UsedPercent: w.UsedPercent, State: claudePercentState(w.UsedPercent)}
		if w.ResetsAt != nil && *w.ResetsAt > 0 {
			ts := time.Unix(*w.ResetsAt, 0).UTC()
			rl.ResetsAt = &ts
		}
		out = append(out, rl)
	}
	if reached {
		marked := false
		for i := range out {
			if out[i].UsedPercent >= 100 {
				out[i].State, marked = "exhausted", true
			}
		}
		if !marked && len(out) > 0 {
			// The backend says the limit is reached without a full window: mark the
			// fullest one.
			best := 0
			for i := range out {
				if out[i].UsedPercent > out[best].UsedPercent {
					best = i
				}
			}
			out[best].State = protocol.RateLimitExhausted
		}
	}
	return out
}

// codexRolloutRates is a rollout's token_count rate_limits: the snapshot the app-server
// sends as account/rateLimits/updated, with snake_case names and the window length in
// window_minutes (SYR-GXZ68).
type codexRolloutRates struct {
	LimitID   string `json:"limit_id"`
	LimitName string `json:"limit_name"`
	Primary   *struct {
		UsedPercent   float64 `json:"used_percent"`
		WindowMinutes *int64  `json:"window_minutes"`
		ResetsAt      *int64  `json:"resets_at"`
	} `json:"primary"`
	Secondary *struct {
		UsedPercent   float64 `json:"used_percent"`
		WindowMinutes *int64  `json:"window_minutes"`
		ResetsAt      *int64  `json:"resets_at"`
	} `json:"secondary"`
	PlanType             string  `json:"plan_type"`
	RateLimitReachedType *string `json:"rate_limit_reached_type"`
}

// CodexRolloutLimits converts the rate_limits of a codex rollout's token_count record
// into windows, named as the app-server's are: the default limit's as they are, another
// limit's suffixed with its name ("five_hour_<name>"). nil when it holds none.
func CodexRolloutLimits(raw []byte) []protocol.AgentRateLimit {
	var r codexRolloutRates
	if len(raw) == 0 || unmarshal(raw, &r) != nil {
		return nil
	}
	snap := &codexRateSnapshot{LimitID: r.LimitID, PlanType: r.PlanType, RateLimitReachedType: r.RateLimitReachedType}
	if w := r.Primary; w != nil {
		snap.Primary = &codexRateWindow{UsedPercent: w.UsedPercent, WindowDurationMins: w.WindowMinutes, ResetsAt: w.ResetsAt}
	}
	if w := r.Secondary; w != nil {
		snap.Secondary = &codexRateWindow{UsedPercent: w.UsedPercent, WindowDurationMins: w.WindowMinutes, ResetsAt: w.ResetsAt}
	}
	out := codexLimits(snap)
	if r.LimitID != "" && r.LimitID != "codex" {
		slug := codexLimitSlug(cmp.Or(strings.TrimSpace(r.LimitName), r.LimitID))
		for i := range out {
			out[i].Window += "_" + slug
		}
	}
	return out
}

// --- Probe --------------------------------------------------------------------------------

func (e *codexEngine) Probe(ctx context.Context, acct Account) protocol.AgentAccount {
	out := protocol.AgentAccount{
		ID: acct.ID, Agent: "codex", Label: codexLabel(acct),
		Approvals: codexApprovalModes(), DefaultApproval: protocol.ApprovalModeAuto, ChatSupported: true, Fork: true,
		CheckedAt: e.now().UTC(),
	}
	if v, code, err := e.run(ctx, e.spec(acct, e.probeDir, "--version")); err != nil {
		out.ChatSupported = false
		out.Auth = protocol.AgentAuthStatus{State: protocol.AuthUnknown, Detail: "codex is not installed or not runnable: " + err.Error()}
		return out
	} else if code == 0 {
		out.Version = strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(string(v)), "codex-cli"))
	}
	loggedIn, text, err := e.loginStatus(ctx, acct)
	switch {
	case err != nil:
		out.Auth = protocol.AgentAuthStatus{State: protocol.AuthUnknown, Detail: "codex login status failed: " + err.Error()}
	case !loggedIn:
		out.Auth = protocol.AgentAuthStatus{State: protocol.AuthLoggedOut, Detail: "Not signed in."}
	default:
		out.Auth = protocol.AgentAuthStatus{State: protocol.AuthOK, Detail: text}
		if strings.Contains(strings.ToLower(text), "api key") {
			out.Auth.Method = protocol.AuthAPIKey
		} else {
			out.Auth.Method = protocol.AuthOAuth
		}
	}

	cctx, cancel := context.WithTimeout(ctx, e.initTimeout)
	defer cancel()
	proc, err := e.launch(cctx, e.spec(acct, e.probeDir, "app-server"))
	if err != nil {
		out.ModelsSource = protocol.ModelsFallback
		out.UsageNote = "codex app-server did not start."
		return out
	}
	defer proc.Kill()
	conn := newCodexConn(proc)
	conn.trace = e.trace
	conn.onRequest = func(id jsontext.Value, _ string, _ jsontext.Value) {
		_ = conn.respondError(id, -32601, "not supported while probing")
	}
	go conn.serve()
	if err := codexHandshake(cctx, conn); err != nil {
		out.ModelsSource = protocol.ModelsFallback
		out.UsageNote = "codex app-server did not answer."
		return out
	}
	if raw, err := conn.call(cctx, "account/read", map[string]any{"refreshToken": false}); err == nil {
		var ar codexAccountRead
		if unmarshal(raw, &ar) == nil {
			if ar.Account == nil && ar.RequiresOpenaiAuth {
				out.Auth = protocol.AgentAuthStatus{State: protocol.AuthLoggedOut, Detail: "Not signed in."}
			} else if ar.Account != nil {
				if out.Auth.State == protocol.AuthUnknown {
					// `codex login status` failed (timed out on a busy machine), but the
					// app-server answers for a signed-in account: it is signed in.
					out.Auth = protocol.AgentAuthStatus{State: protocol.AuthOK}
				}
				out.Plan = ar.Account.PlanType
				out.Auth.Email = ar.Account.Email
				switch ar.Account.Type {
				case "chatgpt":
					out.Auth.Method = protocol.AuthOAuth
				case "apiKey":
					out.Auth.Method = protocol.AuthAPIKey
				}
			}
		}
	}
	if models, def, err := codexListModels(cctx, conn); err == nil && len(models) > 0 {
		out.Models, out.DefaultModel, out.ModelsSource = models, def, protocol.ModelsDiscovered
	} else {
		out.ModelsSource = protocol.ModelsFallback
	}
	if out.Auth.State != protocol.AuthOK {
		out.UsageNote = "Sign in to see usage."
		return out
	}
	if !UsageWanted(ctx) {
		return out // a login and model check between usage polls (SYR-1KR5E)
	}
	raw, err := conn.call(cctx, "account/rateLimits/read", nil)
	if err != nil {
		out.UsageNote = "Usage unavailable: " + err.Error()
		return out
	}
	var rr codexRateRead
	if unmarshal(raw, &rr) == nil {
		out.Usage = rr.usage()
		out.Credits = rr.credits()
		if out.Plan == "" && rr.RateLimits != nil {
			out.Plan = rr.RateLimits.PlanType
		}
	}
	if len(out.Usage) == 0 {
		out.UsageNote = "codex reported no usage windows."
	}
	return out
}

// --- Open / session -----------------------------------------------------------------------

func (e *codexEngine) authError(acct Account, msg string) *protocol.AgentChatError {
	return &protocol.AgentChatError{Kind: protocol.ErrKindAuth, Message: msg}
}

func (e *codexEngine) Open(ctx context.Context, acct Account, opts protocol.AgentChatOpen, emit Emit) (Session, error) {
	loggedIn, _, err := e.loginStatus(ctx, acct)
	if err != nil {
		cerr := &protocol.AgentChatError{Kind: protocol.ErrKindNotFound, Message: "codex is not installed or not runnable: " + err.Error()}
		emit(protocol.AgentChatEvent{Kind: protocol.EventError, Error: cerr})
		return nil, errors.New(cerr.Message)
	}
	if !loggedIn {
		cerr := e.authError(acct, codexLabel(acct)+" is not signed in")
		emit(protocol.AgentChatEvent{Kind: protocol.EventError, Error: cerr})
		return nil, errors.New(cerr.Message)
	}
	s := &codexSession{
		eng: e, acct: acct, opts: opts, emit: emit,
		model: opts.Model, effort: opts.Effort, mode: codexModeID(opts.ApprovalMode),
		threadID: opts.AgentSessionID,
		pending:  map[string]*codexPending{},
		stop:     make(chan struct{}),
	}
	if err := s.ensureProc(ctx); err != nil {
		var ce *codexStartError
		if errors.As(err, &ce) {
			emit(protocol.AgentChatEvent{Kind: protocol.EventError, Error: ce.cerr})
		} else {
			emit(protocol.AgentChatEvent{Kind: protocol.EventError, Error: &protocol.AgentChatError{Kind: protocol.ErrKindOther, Message: err.Error()}})
		}
		_ = s.Close()
		return nil, err
	}
	s.mu.Lock()
	ready := protocol.AgentChatEvent{Kind: protocol.EventSessionReady, AgentSessionID: s.threadID, Model: s.reportedModel, Effort: s.reportedEffort, ApprovalMode: s.mode}
	s.mu.Unlock()
	emit(ready)
	return s, nil
}

// Discard archives a side-conversation fork's thread when the side conversation ends
// (Discarder), so it doesn't linger in `codex resume`. It uses codex's own thread/archive
// (the rollout moves to archived_sessions and leaves codex's thread index) rather than
// touching codex's files. Only forks are ever discarded.
func (e *codexEngine) Discard(acct Account, opts protocol.AgentChatOpen, agentSessionID string) error {
	if opts.ForkFrom == "" || agentSessionID == "" || agentSessionID == opts.ForkFrom {
		return nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), e.initTimeout)
	defer cancel()
	dir := opts.Cwd
	if dir == "" {
		dir = e.probeDir
	}
	proc, err := e.launch(ctx, e.spec(acct, dir, "app-server"))
	if err != nil {
		return err
	}
	defer proc.Kill()
	conn := newCodexConn(proc)
	conn.trace = e.trace
	conn.onRequest = func(id jsontext.Value, _ string, _ jsontext.Value) {
		_ = conn.respondError(id, -32601, "not supported while archiving")
	}
	go conn.serve()
	if err := codexHandshake(ctx, conn); err != nil {
		return err
	}
	if _, err := conn.call(ctx, "thread/archive", map[string]any{"threadId": agentSessionID}); err != nil {
		return fmt.Errorf("codex thread/archive: %w", err)
	}
	return nil
}

type codexStartError struct{ cerr *protocol.AgentChatError }

func (e *codexStartError) Error() string { return e.cerr.Message }

type codexPending struct {
	elicID      string
	rpcID       jsontext.Value
	method      string
	kind        protocol.ElicitationKind
	permissions jsontext.Value
	questionIDs []string
	options     []string // option labels of the first question
}

type codexTokenCounts struct {
	InputTokens           int64 `json:"inputTokens"`
	CachedInputTokens     int64 `json:"cachedInputTokens"`
	CacheWriteInputTokens int64 `json:"cacheWriteInputTokens"`
	OutputTokens          int64 `json:"outputTokens"`
	ReasoningOutputTokens int64 `json:"reasoningOutputTokens"`
}

func (c codexTokenCounts) empty() bool {
	return c.InputTokens == 0 && c.CachedInputTokens == 0 && c.CacheWriteInputTokens == 0 &&
		c.OutputTokens == 0 && c.ReasoningOutputTokens == 0
}

func (c codexTokenCounts) sub(base codexTokenCounts) codexTokenCounts {
	return codexTokenCounts{
		InputTokens:           max(0, c.InputTokens-base.InputTokens),
		CachedInputTokens:     max(0, c.CachedInputTokens-base.CachedInputTokens),
		CacheWriteInputTokens: max(0, c.CacheWriteInputTokens-base.CacheWriteInputTokens),
		OutputTokens:          max(0, c.OutputTokens-base.OutputTokens),
		ReasoningOutputTokens: max(0, c.ReasoningOutputTokens-base.ReasoningOutputTokens),
	}
}

func (c codexTokenCounts) toProtocol() *protocol.AgentTokenUsage {
	// Codex reports InputTokens inclusive of CachedInputTokens (and CacheWriteInputTokens);
	// normalize to uncached InputTokens to match AgentTokenUsage's canonical invariant.
	uncached := max(0, c.InputTokens-c.CachedInputTokens-c.CacheWriteInputTokens)
	return &protocol.AgentTokenUsage{
		InputTokens:       uncached,
		OutputTokens:      c.OutputTokens + c.ReasoningOutputTokens,
		CacheReadTokens:   c.CachedInputTokens,
		CacheCreateTokens: c.CacheWriteInputTokens,
	}
}

type codexTurn struct {
	id           string // syre turn id
	codexID      string
	cancelled    bool
	errored      bool
	usage        *protocol.AgentTokenUsage
	hasBaseTotal bool
	baseTotal    codexTokenCounts
	lastTotal    codexTokenCounts
	hasTotal     bool
	items        map[string]*protocol.AgentToolCall
	// starts are the files of running file changes as read when they started (SYR-4BX4X).
	starts map[string]map[string]fileState
	// steers are the steer ids delivered into this turn (turn/steer) the agent has not
	// taken in yet: its userMessage item carries the id as clientId once it has.
	steers map[string]bool
}

type codexSession struct {
	eng  *codexEngine
	acct Account
	opts protocol.AgentChatOpen
	emit Emit

	lifeMu sync.Mutex

	mu             sync.Mutex
	conn           *codexConn
	proc           ccProcess
	procGen        int
	threadID       string
	model          string
	effort         string
	mode           protocol.ApprovalMode
	reportedModel  string
	reportedEffort string
	turn           *codexTurn
	pending        map[string]*codexPending
	lastLimits     []protocol.AgentRateLimit
	hasUsageTotal  bool
	usageTotal     codexTokenCounts
	suspended      bool // process tree frozen by the user
	closed         bool
	retainedStderr string // stderr tail captured when the process is closed
	// lost: the thread is a new one, started because the chat's own could not be
	// resumed; its first prompt replays the chat.
	lost     lostContext
	stop     chan struct{}
	stopOnce sync.Once
	// execs are the unified exec commands running (codex_jobs.go), by item id; subs
	// maps a sub-agent's thread to the spawn call that started it, subsDone those that
	// finished.
	execs    map[string]*codexExec
	subs     map[string]string
	subsDone map[string]bool
}

func (s *codexSession) AgentSessionID() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.threadID
}

// StderrTail is the redacted engine stderr. A closed session returns the tail
// captured when the process exited.
func (s *codexSession) StderrTail(max int) string {
	s.mu.Lock()
	proc, saved, env := s.proc, s.retainedStderr, s.acct.Env
	s.mu.Unlock()
	return ccStderrTail(proc, saved, env, max)
}

// ensureProc starts app-server, checks the account and starts/resumes the thread.
func (s *codexSession) ensureProc(ctx context.Context) error {
	s.lifeMu.Lock()
	defer s.lifeMu.Unlock()
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return errors.New("session closed")
	}
	if s.proc != nil {
		s.mu.Unlock()
		return nil
	}
	s.procGen++
	gen := s.procGen
	cwd := s.opts.Cwd
	s.mu.Unlock()

	proc, conn, err := s.launchProc(ctx, gen, cwd)
	if err != nil {
		return err
	}

	fail := func(cerr *protocol.AgentChatError) error {
		s.mu.Lock()
		if s.procGen == gen {
			s.proc, s.conn = nil, nil
			s.procGen++
		}
		s.mu.Unlock()
		proc.Kill()
		return &codexStartError{cerr}
	}
	ictx, cancel := context.WithTimeout(ctx, s.eng.initTimeout)
	defer cancel()
	if cerr := s.handshakeAccount(ictx, proc, conn); cerr != nil {
		return fail(cerr)
	}

	if s.opts.SkillPluginDir != "" {
		// Syre's skills for this chat (skills.go), as an extra skill root of this
		// app-server only. An older codex without the method just goes without.
		sctx, scancel := context.WithTimeout(ictx, 5*time.Second)
		_, _ = conn.call(sctx, "skills/extraRoots/set", map[string]any{"extraRoots": []string{filepath.Join(s.opts.SkillPluginDir, "skills")}})
		scancel()
	}
	refused, cerr := s.openThread(ictx, conn, cwd)
	if refused {
		// codex has no such thread any more: a new one, whose first prompt replays the
		// chat. Its token counts start over with it.
		s.emit(protocol.AgentChatEvent{Kind: protocol.EventStatus, Status: protocol.ChatStatusStarting,
			Text: "Could not resume the previous Codex session (" + cerr.Message + "); starting a new one."})
		s.mu.Lock()
		s.threadID = ""
		s.hasUsageTotal, s.usageTotal = false, codexTokenCounts{}
		s.mu.Unlock()
		s.lost.mark()
		_, cerr = s.openThread(ictx, conn, cwd)
	}
	if cerr != nil {
		return fail(cerr)
	}
	return nil
}

// launchProc starts app-server in cwd for process generation gen, installs it as
// the session's process and serves its connection until it exits.
func (s *codexSession) launchProc(ctx context.Context, gen int, cwd string) (ccProcess, *codexConn, error) {
	spec := s.eng.spec(s.acct, cwd, "app-server")
	spec.Guard = chatGuard(s.opts)
	proc, err := s.eng.launch(ctx, spec)
	if err != nil {
		return nil, nil, &codexStartError{&protocol.AgentChatError{Kind: protocol.ErrKindNotFound, Message: "codex is not installed or not runnable: " + err.Error()}}
	}
	conn := newCodexConn(proc)
	conn.trace = s.eng.trace
	conn.onNotify = func(m string, p jsontext.Value) { s.onNotify(gen, m, p) }
	conn.onRequest = func(id jsontext.Value, m string, p jsontext.Value) { s.onRequest(gen, id, m, p) }
	s.mu.Lock()
	s.proc, s.conn = proc, conn
	s.mu.Unlock()
	go func() {
		conn.serve()
		code, stderr := proc.Wait()
		s.handleExit(gen, code, stderr)
	}()
	return proc, conn, nil
}

// handshakeAccount runs app-server's initialize handshake and checks the account
// is signed in. A failed handshake kills and reaps proc for its exit code and stderr.
func (s *codexSession) handshakeAccount(ictx context.Context, proc ccProcess, conn *codexConn) *protocol.AgentChatError {
	if err := codexHandshake(ictx, conn); err != nil {
		proc.Kill()
		code, stderr := proc.Wait()
		return &protocol.AgentChatError{Kind: protocol.ErrKindExit, Message: "codex app-server failed to start: " + err.Error(), ExitCode: &code, Stderr: ccRedact(ccTailLines(stderr, 20, 2000), s.acct.Env)}
	}
	raw, err := conn.call(ictx, "account/read", map[string]any{"refreshToken": false})
	if err != nil {
		return &protocol.AgentChatError{Kind: protocol.ErrKindProtocol, Message: "codex account/read failed: " + err.Error()}
	}
	var ar codexAccountRead
	_ = unmarshal(raw, &ar)
	if ar.Account == nil && ar.RequiresOpenaiAuth {
		return s.eng.authError(s.acct, codexLabel(s.acct)+" is not signed in")
	}
	return nil
}

// openThread starts, resumes or forks the session's thread in cwd and records the
// thread id and the model and effort it runs with. resumeRefused reports that codex
// answered thread/resume of the chat's own thread with an error that is neither a
// sign-in problem nor its process ending: the chat can go on in a new thread. A side
// conversation's fork never does (its chat is forked again from the asking thread).
func (s *codexSession) openThread(ictx context.Context, conn *codexConn, cwd string) (resumeRefused bool, cerr *protocol.AgentChatError) {
	s.mu.Lock()
	approval, sandbox := codexMode(s.mode)
	if s.opts.FleetTools {
		approval, sandbox = "untrusted", "read-only"
	}
	params := map[string]any{"cwd": cwd, "approvalPolicy": approval, "sandbox": sandbox}
	if s.model != "" {
		params["model"] = s.model
	}
	if s.opts.SystemPrompt != "" {
		params["developerInstructions"] = s.opts.SystemPrompt
	}
	if len(s.opts.MCPServers) > 0 {
		params["config"] = map[string]any{"mcp_servers": codexMCPServers(s.opts.MCPServers)}
	}
	method := "thread/start"
	switch {
	case s.threadID != "":
		method = "thread/resume"
		params["threadId"] = s.threadID
		params["excludeTurns"] = true
	case s.opts.ForkFrom != "":
		// A side-conversation fork: a copy of the asking thread that runs on its own.
		// It is saved like any thread (not ephemeral: an ephemeral thread lives only in
		// this app-server, so the fork would be lost at the idle close), and Discard
		// deletes it when the side conversation ends.
		method = "thread/fork"
		params["threadId"] = s.opts.ForkFrom
		params["excludeTurns"] = true
	}
	s.mu.Unlock()
	raw, err := conn.call(ictx, method, params)
	if err != nil {
		kind := protocol.ErrKindProtocol
		if k, _ := codexClassifyText(err.Error()); k != protocol.ErrKindOther {
			kind = k
		}
		var answered *codexRPCError
		refused := method == "thread/resume" && s.opts.ForkFrom == "" && errors.As(err, &answered) &&
			kind != protocol.ErrKindAuth && kind != protocol.ErrKindExit
		return refused, &protocol.AgentChatError{Kind: kind, Message: "codex " + method + " failed: " + ccRedact(err.Error(), s.acct.Env)}
	}
	var tr struct {
		Thread struct {
			ID string `json:"id"`
		} `json:"thread"`
		Model           string  `json:"model"`
		ReasoningEffort *string `json:"reasoningEffort"`
	}
	_ = unmarshal(raw, &tr)
	s.mu.Lock()
	if tr.Thread.ID != "" {
		s.threadID = tr.Thread.ID
	}
	s.reportedModel = tr.Model
	if s.model != "" {
		s.reportedModel = s.model
	}
	s.reportedEffort = s.effort
	if s.reportedEffort == "" && tr.ReasoningEffort != nil {
		s.reportedEffort = *tr.ReasoningEffort
	}
	s.mu.Unlock()
	return false, nil
}

func codexMCPServers(servers []protocol.AgentMCPServer) map[string]any {
	m := map[string]any{}
	for _, srv := range servers {
		cfg := map[string]any{"url": srv.URL}
		if len(srv.Headers) > 0 {
			cfg["http_headers"] = srv.Headers
		}
		if srv.ToolTimeoutSeconds > 0 {
			// codex's MCP client gives up on a tool call after 60 s by default.
			cfg["tool_timeout_sec"] = srv.ToolTimeoutSeconds
		}
		m[srv.Name] = cfg
	}
	return m
}

func (s *codexSession) Prompt(ctx context.Context, p protocol.AgentChatPrompt) error {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return errors.New("session closed")
	}
	if s.turn != nil {
		s.mu.Unlock()
		return errors.New("a turn is already running")
	}
	s.mu.Unlock()
	if err := s.ensureProc(ctx); err != nil {
		var ce *codexStartError
		if errors.As(err, &ce) {
			s.emit(protocol.AgentChatEvent{Kind: protocol.EventError, TurnID: p.TurnID, Error: ce.cerr})
		}
		return err
	}
	// After any restart: a thread that had to be started anew gets the chat's
	// conversation with this prompt. A steer (Steer) never carries it.
	history, token := s.lost.history(ctx, s.opts.EngineHistory, p.TurnID, "Codex", s.emit)
	input := []map[string]any{{"type": "text", "text": withHistory(history, p.Text), "text_elements": []any{}}}
	for _, a := range p.Attachments {
		switch strings.ToLower(fileExt(a)) {
		case ".png", ".jpg", ".jpeg", ".gif", ".webp":
			input = append(input, map[string]any{"type": "localImage", "path": a})
		default:
			input = append(input, map[string]any{"type": "mention", "name": fileBase(a), "path": a})
		}
	}
	s.mu.Lock()
	if s.turn != nil {
		s.mu.Unlock()
		return errors.New("a turn is already running")
	}
	t := &codexTurn{id: p.TurnID, items: map[string]*protocol.AgentToolCall{}}
	s.turn = t
	approval, sandbox := codexMode(s.mode)
	if s.opts.FleetTools {
		approval, sandbox = "untrusted", "read-only"
	}
	params := map[string]any{
		"threadId":       s.threadID,
		"input":          input,
		"approvalPolicy": approval,
		"sandboxPolicy":  codexSandboxPolicy(sandbox, s.opts.Cwd),
	}
	if s.model != "" {
		params["model"] = s.model
	}
	if s.effort != "" {
		params["effort"] = s.effort
	}
	conn := s.conn
	s.mu.Unlock()
	cctx, cancel := context.WithTimeout(ctx, codexCallTimeout)
	defer cancel()
	raw, err := conn.call(cctx, "turn/start", params)
	if err != nil {
		s.mu.Lock()
		if s.turn == t {
			s.turn = nil
		}
		s.mu.Unlock()
		kind, retry := codexClassifyText(err.Error())
		if kind == protocol.ErrKindOther {
			kind = protocol.ErrKindProtocol
		}
		cerr := &protocol.AgentChatError{Kind: kind, Message: "codex turn/start failed: " + ccRedact(err.Error(), s.acct.Env), Retryable: retry}
		s.emit(protocol.AgentChatEvent{Kind: protocol.EventError, TurnID: p.TurnID, Error: cerr})
		return err
	}
	var r struct {
		Turn struct {
			ID string `json:"id"`
		} `json:"turn"`
	}
	_ = unmarshal(raw, &r)
	// codex took the prompt, and with it the chat's conversation when it carried it.
	s.lost.settle(token)
	s.mu.Lock()
	if s.turn == t && t.codexID == "" {
		t.codexID = r.Turn.ID
	}
	s.mu.Unlock()
	return nil
}

// Steer delivers p.Text into the running turn with turn/steer (Steerer). codex takes it
// in at its next model request (after the running command returns) and records it as a
// userMessage item whose clientId is p.SteerID: EventSteerHeard is emitted then.
func (s *codexSession) Steer(ctx context.Context, p protocol.AgentChatPrompt) error {
	s.mu.Lock()
	t := s.turn
	if s.closed || t == nil || t.codexID == "" || s.conn == nil {
		s.mu.Unlock()
		return errors.New("no codex turn is running")
	}
	if t.steers == nil {
		t.steers = map[string]bool{}
	}
	t.steers[p.SteerID] = true
	params := map[string]any{
		"threadId":            s.threadID,
		"expectedTurnId":      t.codexID,
		"input":               []map[string]any{{"type": "text", "text": p.Text, "text_elements": []any{}}},
		"clientUserMessageId": p.SteerID,
	}
	conn := s.conn
	s.mu.Unlock()
	cctx, cancel := context.WithTimeout(ctx, codexCallTimeout)
	defer cancel()
	if _, err := conn.call(cctx, "turn/steer", params); err != nil {
		s.mu.Lock()
		delete(t.steers, p.SteerID)
		s.mu.Unlock()
		return fmt.Errorf("codex turn/steer: %s", ccRedact(err.Error(), s.acct.Env))
	}
	return nil
}

// steerHeard reports a steer the agent took in (a userMessage item with its clientId).
func (s *codexSession) steerHeard(t *codexTurn, it codexItem) {
	if it.ClientID == "" {
		return
	}
	s.mu.Lock()
	ok := t.steers[it.ClientID]
	delete(t.steers, it.ClientID)
	s.mu.Unlock()
	if ok {
		s.emit(protocol.AgentChatEvent{Kind: protocol.EventSteerHeard, TurnID: t.id, MessageID: it.ClientID})
	}
}

func fileExt(p string) string {
	if i := strings.LastIndexByte(p, '.'); i >= 0 && !strings.ContainsAny(p[i:], `/\`) {
		return p[i:]
	}
	return ""
}

func fileBase(p string) string {
	if i := strings.LastIndexAny(p, `/\`); i >= 0 {
		return p[i+1:]
	}
	return p
}

func (s *codexSession) Respond(_ context.Context, r protocol.AgentChatRespond) error {
	s.mu.Lock()
	p := s.pending[r.ElicitationID]
	delete(s.pending, r.ElicitationID)
	conn := s.conn
	tid := ""
	if s.turn != nil {
		tid = s.turn.id
	}
	s.mu.Unlock()
	if p == nil {
		return fmt.Errorf("no pending elicitation %q", r.ElicitationID)
	}
	if conn == nil {
		return errors.New("codex is not running")
	}
	if err := conn.respond(p.rpcID, codexAnswer(p, r)); err != nil {
		return err
	}
	s.emit(protocol.AgentChatEvent{Kind: protocol.EventElicitationOK, TurnID: tid, Text: r.OptionID, Elicitation: &protocol.AgentElicitation{ID: p.elicID, Kind: p.kind}})
	return nil
}

// codexAnswer builds the JSON-RPC result for the user's choice.
func codexAnswer(p *codexPending, r protocol.AgentChatRespond) any {
	switch p.method {
	case "item/commandExecution/requestApproval", "item/fileChange/requestApproval":
		switch r.OptionID {
		case "allow_once", "allow":
			return map[string]any{"decision": "accept"}
		case "allow_always":
			return map[string]any{"decision": "acceptForSession"}
		case "cancel":
			return map[string]any{"decision": "cancel"}
		default:
			return map[string]any{"decision": "decline"}
		}
	case "item/permissions/requestApproval":
		perms := jsontext.Value(`{}`)
		scope := "turn"
		switch r.OptionID {
		case "allow_once", "allow":
			perms = codexGranted(p.permissions)
		case "allow_always":
			perms, scope = codexGranted(p.permissions), "session"
		}
		return map[string]any{"permissions": perms, "scope": scope}
	case "item/tool/requestUserInput":
		answer := strings.TrimSpace(r.Text)
		if answer == "" {
			for i, l := range p.options {
				if r.OptionID == fmt.Sprintf("opt_%d", i) {
					answer = l
				}
			}
		}
		answers := map[string]any{}
		for _, id := range p.questionIDs {
			answers[id] = map[string]any{"answers": []string{answer}}
		}
		return map[string]any{"answers": answers}
	}
	return map[string]any{}
}

// codexGranted turns a requested permission profile into a granted one (drops nulls).
func codexGranted(requested jsontext.Value) jsontext.Value {
	var m map[string]jsontext.Value
	if unmarshal(requested, &m) != nil {
		return jsontext.Value(`{}`)
	}
	out := map[string]jsontext.Value{}
	for k, v := range m {
		if string(v) != "null" {
			out[k] = v
		}
	}
	b, _ := marshalLine(out)
	return b
}

func (s *codexSession) Control(ctx context.Context, c protocol.AgentChatControl) error {
	s.mu.Lock()
	if c.Model != "" {
		s.model = c.Model
	}
	if c.Effort != "" {
		s.effort = c.Effort
	}
	if c.ApprovalMode != "" {
		s.mode = codexModeID(c.ApprovalMode)
	}
	s.mu.Unlock()
	if c.Cancel {
		return s.cancel(ctx)
	}
	return nil
}

func (s *codexSession) cancel(ctx context.Context) error {
	s.mu.Lock()
	t := s.turn
	conn := s.conn
	if t == nil || conn == nil {
		s.mu.Unlock()
		return nil
	}
	t.cancelled = true
	pend := s.pending
	s.pending = map[string]*codexPending{}
	threadID, codexID, gen := s.threadID, t.codexID, s.procGen
	s.mu.Unlock()
	for _, p := range pend {
		_ = conn.respond(p.rpcID, codexAnswer(p, protocol.AgentChatRespond{OptionID: "cancel"}))
		s.emit(protocol.AgentChatEvent{Kind: protocol.EventElicitationOK, TurnID: t.id, Text: "canceled", Elicitation: &protocol.AgentElicitation{ID: p.elicID, Kind: p.kind}})
	}
	var err error
	if codexID != "" {
		cctx, cancel := context.WithTimeout(ctx, codexCallTimeout)
		_, err = conn.call(cctx, "turn/interrupt", map[string]any{"threadId": threadID, "turnId": codexID})
		cancel()
	}
	go func() {
		select {
		case <-time.After(s.eng.cancelGrace):
		case <-s.stop:
			return
		}
		s.mu.Lock()
		stuck := s.turn == t && s.procGen == gen && s.proc != nil
		var proc ccProcess
		var orphans codexOrphans
		if stuck {
			proc = s.proc
			s.proc, s.conn = nil, nil
			s.procGen++
			s.turn = nil
			orphans = s.takeOrphansLocked()
		}
		s.mu.Unlock()
		if stuck {
			proc.Kill()
			s.endOrphans(orphans)
			s.emit(protocol.AgentChatEvent{Kind: protocol.EventTurnEnd, TurnID: t.id, StopReason: protocol.StopCanceled})
		}
	}()
	if err != nil {
		return fmt.Errorf("interrupt codex: %w", err)
	}
	return nil
}

func (s *codexSession) Close() error {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return nil
	}
	s.closed = true
	proc := s.proc
	s.proc, s.conn = nil, nil
	s.procGen++
	env := s.acct.Env
	s.mu.Unlock()
	s.stopOnce.Do(func() { close(s.stop) })
	if proc != nil {
		if tail := ccShutdown(proc, env); tail != "" {
			s.mu.Lock()
			s.retainedStderr = tail
			s.mu.Unlock()
		}
	}
	return nil
}

func (s *codexSession) handleExit(gen, code int, stderr string) {
	s.mu.Lock()
	if gen != s.procGen {
		s.mu.Unlock()
		return
	}
	s.proc, s.conn = nil, nil
	t := s.turn
	s.turn = nil
	s.pending = map[string]*codexPending{}
	closed := s.closed
	orphans := s.takeOrphansLocked()
	s.mu.Unlock()
	s.endOrphans(orphans)
	if closed || t == nil {
		return
	}
	if t.cancelled {
		s.emit(protocol.AgentChatEvent{Kind: protocol.EventTurnEnd, TurnID: t.id, StopReason: protocol.StopCanceled})
		return
	}
	if t.errored {
		return
	}
	tail := ccRedact(ccTailLines(stderr, 20, 2000), s.acct.Env)
	kind, retry := codexClassifyText(tail)
	cerr := &protocol.AgentChatError{Kind: kind, Message: fmt.Sprintf("codex exited with code %d", code), ExitCode: &code, Stderr: tail, Retryable: retry}
	if kind == protocol.ErrKindOther {
		cerr.Kind = protocol.ErrKindExit
	}
	s.emit(protocol.AgentChatEvent{Kind: protocol.EventError, TurnID: t.id, Error: cerr})
}

// --- notifications ------------------------------------------------------------------------

type codexItem struct {
	Type             string         `json:"type"`
	ID               string         `json:"id"`
	ClientID         string         `json:"clientId"` // userMessage: the steer's clientUserMessageId
	Text             string         `json:"text"`
	Command          string         `json:"command"`
	Cwd              string         `json:"cwd"`
	Status           string         `json:"status"`
	AggregatedOutput *string        `json:"aggregatedOutput"`
	ExitCode         *int           `json:"exitCode"`
	Changes          []codexChange  `json:"changes"`
	Server           string         `json:"server"`
	Tool             string         `json:"tool"`
	Arguments        jsontext.Value `json:"arguments"`
	Result           jsontext.Value `json:"result"`
	Error            *struct {
		Message string `json:"message"`
	} `json:"error"`
	Query   string   `json:"query"`
	Path    string   `json:"path"`
	Summary []string `json:"summary"`
	// webSearch: what the search did (search with queries, openPage or findInPage with a url).
	Action jsontext.Value `json:"action"`
	// commandExecution: the unified exec process running it (unifiedExecStartup).
	ProcessID      *string `json:"processId"`
	Source         string  `json:"source"`
	CommandActions []struct {
		Command string `json:"command"`
	} `json:"commandActions"`
	// collabAgentToolCall (Tool: spawnAgent, wait, closeAgent, …) and subAgentActivity.
	ReceiverThreadIDs []string `json:"receiverThreadIds"`
	Prompt            *string  `json:"prompt"`
	AgentsStates      map[string]struct {
		Status string `json:"status"`
	} `json:"agentsStates"`
	Kind          string `json:"kind"`
	AgentThreadID string `json:"agentThreadId"`
	AgentPath     string `json:"agentPath"`
}

type codexChange struct {
	Path string `json:"path"`
	Diff string `json:"diff"`
	Kind struct {
		Type string `json:"type"`
	} `json:"kind"`
}

type codexTurnError struct {
	Message           string         `json:"message"`
	CodexErrorInfo    jsontext.Value `json:"codexErrorInfo"`
	AdditionalDetails *string        `json:"additionalDetails"`
}

// current returns the active turn if the notification belongs to the live process.
func (s *codexSession) current(gen int) (*codexTurn, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if gen != s.procGen {
		return nil, false
	}
	return s.turn, true
}

// onNotify routes one app-server notification of process gen: rate limits, then a child
// thread's notifications, then the ones that may outlive the turn, then the turn's own.
func (s *codexSession) onNotify(gen int, method string, params jsontext.Value) {
	t, live := s.current(gen)
	if !live {
		return
	}
	if method == "account/rateLimits/updated" {
		s.notifyRateLimits(t, params)
		return
	}
	if th := codexThreadOf(params); s.childThread(th) {
		s.onChildNotify(t, th, method, params)
		return
	}
	if s.notifyThread(t, method, params) {
		return
	}
	if t == nil {
		return
	}
	s.notifyTurn(gen, t, method, params)
}

// notifyRateLimits records the account's rate limits and emits each window, on the
// active turn if there is one.
func (s *codexSession) notifyRateLimits(t *codexTurn, params jsontext.Value) {
	var n struct {
		RateLimits *codexRateSnapshot `json:"rateLimits"`
	}
	if unmarshal(params, &n) != nil {
		return
	}
	limits := codexLimits(n.RateLimits)
	s.mu.Lock()
	s.lastLimits = limits
	s.mu.Unlock()
	tid := ""
	if t != nil {
		tid = t.id
	}
	for i := range limits {
		rl := limits[i]
		s.emit(protocol.AgentChatEvent{Kind: protocol.EventRateLimit, TurnID: tid, RateLimit: &rl})
	}
}

// notifyThread handles the notifications that need no active turn (t may be nil): items
// and polls of commands and sub-agents that outlive the turn arrive after it, and the
// thread's name. It reports whether method was one of them.
func (s *codexSession) notifyThread(t *codexTurn, method string, params jsontext.Value) bool {
	switch method {
	case "item/started", "item/completed":
		var n struct {
			Item codexItem `json:"item"`
		}
		if unmarshal(params, &n) == nil {
			s.handleItem(t, n.Item, method == "item/completed")
		}
	case "item/commandExecution/terminalInteraction":
		var n struct {
			ItemID    string `json:"itemId"`
			ProcessID string `json:"processId"`
		}
		if unmarshal(params, &n) == nil && n.ItemID+n.ProcessID != "" {
			s.backgroundExecs(codexTurnID(t), n.ItemID, n.ProcessID)
		}
	case "thread/name/updated":
		s.notifyThreadName(t, params)
	default:
		return false
	}
	return true
}

// notifyThreadName emits this thread's new name as the chat's title.
func (s *codexSession) notifyThreadName(t *codexTurn, params jsontext.Value) {
	var n struct {
		ThreadID   string `json:"threadId"`
		ThreadName string `json:"threadName"`
		Name       string `json:"name"`
		Title      string `json:"title"`
	}
	if unmarshal(params, &n) != nil {
		return
	}
	title := strings.TrimSpace(cmp.Or(n.ThreadName, n.Name, n.Title))
	if title == "" {
		return
	}
	s.mu.Lock()
	match := n.ThreadID == "" || s.threadID == "" || n.ThreadID == s.threadID
	s.mu.Unlock()
	if match {
		s.emit(protocol.AgentChatEvent{Kind: protocol.EventTitle, TurnID: codexTurnID(t), Text: textutil.EllipsizeBytes(title, 200)})
	}
}

// notifyTurn handles the notifications of the active turn t.
func (s *codexSession) notifyTurn(gen int, t *codexTurn, method string, params jsontext.Value) {
	switch method {
	case "turn/started":
		s.notifyTurnStarted(t, params)
	case "item/agentMessage/delta":
		s.notifyDelta(t, params, protocol.EventMessageDelta)
	case "item/reasoning/summaryTextDelta", "item/reasoning/textDelta":
		s.notifyDelta(t, params, protocol.EventThoughtDelta)
	case "turn/plan/updated":
		s.notifyPlan(t, params)
	case "thread/tokenUsage/updated":
		s.notifyTokenUsage(t, params)
	case "error":
		s.notifyError(gen, t, params)
	case "turn/completed":
		s.notifyTurnCompleted(t, params)
	}
}

// notifyTurnStarted records codex's own id of the turn.
func (s *codexSession) notifyTurnStarted(t *codexTurn, params jsontext.Value) {
	var n struct {
		Turn struct {
			ID string `json:"id"`
		} `json:"turn"`
	}
	if unmarshal(params, &n) == nil {
		s.mu.Lock()
		if t.codexID == "" {
			t.codexID = n.Turn.ID
		}
		s.mu.Unlock()
	}
}

// notifyDelta emits a message or thought delta as kind. The model speaking again means
// its calls returned.
func (s *codexSession) notifyDelta(t *codexTurn, params jsontext.Value, kind protocol.ChatEventKind) {
	var n struct {
		ItemID string `json:"itemId"`
		Delta  string `json:"delta"`
	}
	if unmarshal(params, &n) == nil && n.Delta != "" {
		s.backgroundExecs(t.id, "", "")
		s.emit(protocol.AgentChatEvent{Kind: kind, TurnID: t.id, MessageID: n.ItemID, Text: n.Delta})
	}
}

// notifyPlan emits the turn's plan.
func (s *codexSession) notifyPlan(t *codexTurn, params jsontext.Value) {
	var n struct {
		Plan []struct {
			Step   string `json:"step"`
			Status string `json:"status"`
		} `json:"plan"`
	}
	if unmarshal(params, &n) == nil && len(n.Plan) > 0 {
		plan := make([]protocol.AgentPlanItem, 0, len(n.Plan))
		for _, p := range n.Plan {
			plan = append(plan, protocol.AgentPlanItem{Text: p.Step, Status: PlanStatus(p.Status)})
		}
		s.emit(protocol.AgentChatEvent{Kind: protocol.EventPlan, TurnID: t.id, Plan: plan})
	}
}

// notifyTokenUsage updates the turn's token usage: from the thread's running total less
// the pre-turn baseline, or by adding each step when codex sends only the last one.
func (s *codexSession) notifyTokenUsage(t *codexTurn, params jsontext.Value) {
	var n struct {
		TokenUsage struct {
			Total codexTokenCounts `json:"total"`
			Last  codexTokenCounts `json:"last"`
		} `json:"tokenUsage"`
	}
	if unmarshal(params, &n) != nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if !n.TokenUsage.Total.empty() {
		if !t.hasBaseTotal {
			if s.hasUsageTotal {
				t.baseTotal = s.usageTotal
			} else {
				// First notification in a fresh or resumed process: derive the
				// pre-turn baseline from total - last so prior turns in a resumed
				// thread aren't attributed to this turn.
				t.baseTotal = n.TokenUsage.Total.sub(n.TokenUsage.Last)
			}
			t.hasBaseTotal = true
		}
		t.lastTotal = n.TokenUsage.Total
		t.hasTotal = true
		t.usage = n.TokenUsage.Total.sub(t.baseTotal).toProtocol()
	} else if !n.TokenUsage.Last.empty() {
		step := n.TokenUsage.Last.toProtocol()
		if t.usage == nil {
			t.usage = step
		} else {
			t.usage.InputTokens += step.InputTokens
			t.usage.OutputTokens += step.OutputTokens
			t.usage.CacheReadTokens += step.CacheReadTokens
			t.usage.CacheCreateTokens += step.CacheCreateTokens
		}
	}
}

// notifyError shows an error codex will retry as a working status, and fails the turn on
// any other; an auth error also stops the process of gen.
func (s *codexSession) notifyError(gen int, t *codexTurn, params jsontext.Value) {
	var n struct {
		Error     codexTurnError `json:"error"`
		WillRetry bool           `json:"willRetry"`
	}
	if unmarshal(params, &n) != nil {
		return
	}
	cerr := s.turnError(n.Error)
	if n.WillRetry && cerr.Kind != protocol.ErrKindAuth {
		s.emit(protocol.AgentChatEvent{Kind: protocol.EventStatus, TurnID: t.id, Status: protocol.ChatStatusWorking, Text: "codex is retrying: " + textutil.EllipsizeBytes(cerr.Message, 200)})
		return
	}
	s.failTurn(t, cerr)
	if cerr.Kind == protocol.ErrKindAuth {
		// Never let codex's 401 reconnect loop run: stop the turn and the process.
		s.killProc(gen)
	}
}

// notifyTurnCompleted ends the active turn t: it clears the turn, keeps its usage total
// for the next turn's baseline, then emits the usage and the turn's end (cancelled,
// failed unless already reported, or normal).
func (s *codexSession) notifyTurnCompleted(t *codexTurn, params jsontext.Value) {
	var n struct {
		Turn struct {
			ID     string          `json:"id"`
			Status string          `json:"status"`
			Error  *codexTurnError `json:"error"`
		} `json:"turn"`
	}
	if unmarshal(params, &n) != nil {
		return
	}
	s.mu.Lock()
	if s.turn != t {
		s.mu.Unlock()
		return
	}
	s.turn = nil
	s.pending = map[string]*codexPending{}
	if t.hasTotal {
		s.usageTotal = t.lastTotal
		s.hasUsageTotal = true
	}
	usage, cancelled, errored := t.usage, t.cancelled, t.errored
	s.mu.Unlock()
	s.endTurnExecs(t)
	if usage != nil {
		s.emit(protocol.AgentChatEvent{Kind: protocol.EventUsage, TurnID: t.id, Usage: usage})
	}
	switch {
	case n.Turn.Status == "interrupted" || cancelled:
		s.emit(protocol.AgentChatEvent{Kind: protocol.EventTurnEnd, TurnID: t.id, StopReason: protocol.StopCanceled})
	case n.Turn.Status == "failed":
		if !errored {
			te := codexTurnError{Message: "codex turn failed"}
			if n.Turn.Error != nil {
				te = *n.Turn.Error
			}
			s.emit(protocol.AgentChatEvent{Kind: protocol.EventError, TurnID: t.id, Error: s.turnError(te)})
		}
	default:
		if !errored {
			s.emit(protocol.AgentChatEvent{Kind: protocol.EventTurnEnd, TurnID: t.id, StopReason: protocol.StopEndTurn})
		}
	}
}

// failTurn reports a turn failure once.
func (s *codexSession) failTurn(t *codexTurn, cerr *protocol.AgentChatError) {
	s.mu.Lock()
	already := t.errored
	t.errored = true
	s.mu.Unlock()
	if !already {
		s.emit(protocol.AgentChatEvent{Kind: protocol.EventError, TurnID: t.id, Error: cerr})
	}
}

// killProc stops the live process; the next Prompt restarts and resumes the thread.
func (s *codexSession) killProc(gen int) {
	s.mu.Lock()
	if gen != s.procGen || s.proc == nil {
		s.mu.Unlock()
		return
	}
	proc := s.proc
	s.proc, s.conn = nil, nil
	s.procGen++
	s.turn = nil
	s.pending = map[string]*codexPending{}
	orphans := s.takeOrphansLocked()
	s.mu.Unlock()
	go proc.Kill()
	s.endOrphans(orphans)
}

// codexErrorInfo extracts the error code name and an HTTP status from codexErrorInfo,
// which is a string ("usageLimitExceeded") or a one-key object
// ({"httpConnectionFailed": {"httpStatusCode": 401}}).
func codexErrorInfo(raw jsontext.Value) (name string, status int) {
	if len(raw) == 0 || string(raw) == "null" {
		return "", 0
	}
	if unmarshal(raw, &name) == nil {
		return name, 0
	}
	var obj map[string]struct {
		HTTPStatusCode *int `json:"httpStatusCode"`
	}
	if unmarshal(raw, &obj) == nil {
		for k, v := range obj {
			name = k
			if v.HTTPStatusCode != nil {
				status = *v.HTTPStatusCode
			}
		}
	}
	return name, status
}

// turnError classifies a codex TurnError.
func (s *codexSession) turnError(te codexTurnError) *protocol.AgentChatError {
	name, status := codexErrorInfo(te.CodexErrorInfo)
	text := te.Message
	if te.AdditionalDetails != nil {
		text += "\n" + *te.AdditionalDetails
	}
	msg := textutil.EllipsizeBytes(ccRedact(text, s.acct.Env), 1000)
	cerr := &protocol.AgentChatError{Kind: protocol.ErrKindOther, Message: msg}
	switch {
	case name == "unauthorized" || status == 401:
		cerr.Kind = protocol.ErrKindAuth
	case name == "usageLimitExceeded" || name == "sessionBudgetExceeded":
		cerr.Kind = protocol.ErrKindUsageLimit
	case name == "rateLimitExceeded" || name == "serverOverloaded" || name == "policyCapacityUnavailable" || status == 429 || status == 503:
		cerr.Kind, cerr.Retryable = protocol.ErrKindRateLimit, true
	case name == "modelNotFound":
		cerr.Kind = protocol.ErrKindModel
	default:
		cerr.Kind, cerr.Retryable = codexClassifyText(text)
	}
	switch cerr.Kind {
	case protocol.ErrKindAuth:
		cerr.Message = codexLabel(s.acct) + " needs you to sign in again (" + msg + ")"
	case protocol.ErrKindUsageLimit:
		s.mu.Lock()
		limits := s.lastLimits
		s.mu.Unlock()
		for _, l := range limits {
			if l.State == protocol.RateLimitExhausted {
				cerr.Window, cerr.ResetsAt = l.Window, l.ResetsAt
				break
			}
		}
		m := codexLabel(s.acct) + " is out of usage"
		if w := claudeWindowLabel(cerr.Window); w != "" {
			m = codexLabel(s.acct) + " is out of " + w + " usage"
		}
		if cerr.ResetsAt != nil {
			m += " until " + cerr.ResetsAt.UTC().Format("2006-01-02 15:04 MST")
		}
		cerr.Message = m + " (" + msg + ")"
	case protocol.ErrKindRateLimit, protocol.ErrKindExit, protocol.ErrKindNotFound, protocol.ErrKindModel,
		protocol.ErrKindTimeout, protocol.ErrKindProtocol, protocol.ErrKindOther, protocol.ErrKindOOM,
		protocol.ErrKindDiskFull, protocol.ErrKindMissingTool, protocol.ErrKindVerify,
		protocol.ErrKindAgentError, protocol.ErrKindCanceled, protocol.ErrKindLost, protocol.ErrKindConflict,
		protocol.ErrKindStalled, protocol.ErrKindMemoryPressureShed, protocol.ErrKindMigration,
		protocol.ErrKindPrepare, protocol.FailureHostMemoryFull:
	}
	return cerr
}

func codexClassifyText(text string) (protocol.ErrorKind, bool) {
	if k := digest.ClassifyText(text); k != "" {
		return k, k == protocol.ErrKindRateLimit
	}
	if strings.Contains(strings.ToLower(text), "does not exist") {
		return protocol.ErrKindModel, false
	}
	return protocol.ErrKindOther, false
}

// handleItem shows an item of the chat's thread; t is nil after the turn (only its
// jobs and sub-agents are followed then).
func (s *codexSession) handleItem(t *codexTurn, it codexItem, completed bool) {
	if !s.itemJobs(t, it, completed) || t == nil {
		return
	}
	switch it.Type {
	case "agentMessage":
		if completed && it.Text != "" {
			s.emit(protocol.AgentChatEvent{Kind: protocol.EventMessage, TurnID: t.id, MessageID: it.ID, Text: it.Text})
		}
		return
	case "userMessage":
		s.steerHeard(t, it)
		return
	case "reasoning", "hookPrompt", "contextCompaction", "plan":
		return
	}
	tc := codexToolCall(it)
	if tc == nil {
		return
	}
	if completed && it.Type == "subAgentActivity" {
		tc.Status = protocol.ToolCompleted // the item has no status of its own
	}
	change := it.Type == "fileChange"
	var reads map[string]fileState
	if change && !completed {
		reads = s.readChangeStarts(it)
	}
	s.mu.Lock()
	prev := t.items[it.ID]
	if prev != nil {
		if len(tc.Paths) == 0 {
			tc.Paths = prev.Paths
		}
		if tc.Input == "" {
			tc.Input = prev.Input
		}
	}
	var starts map[string]fileState
	if change {
		if t.starts == nil {
			t.starts = map[string]map[string]fileState{}
		}
		if reads != nil && t.starts[it.ID] == nil {
			t.starts[it.ID] = reads
		}
		starts = t.starts[it.ID]
	}
	if completed {
		delete(t.items, it.ID)
		delete(t.starts, it.ID)
	} else {
		t.items[it.ID] = tc
	}
	s.mu.Unlock()
	if tc.Output != "" {
		tc.Output = textutil.EllipsizeBytes(ccRedact(tc.Output, s.acct.Env), claudeOutputMax)
	}
	if change {
		if prev == nil {
			// The whole patch goes once, with the item's first event.
			SetFullInput(tc, codexChangeDiffs(it), claudeInputMax, s.redact)
		}
		if completed && tc.Status == protocol.ToolCompleted {
			tc.Files = s.changeFiles(it, starts)
		}
	}
	s.emit(protocol.AgentChatEvent{Kind: protocol.EventToolCall, TurnID: t.id, ToolCall: tc})
}

// redact removes the account's secrets and token-looking strings from s.
func (s *codexSession) redact(v string) string { return ccRedact(v, s.acct.Env) }

// codexChangeDiffs is a file change's whole patch, as its card's input shows it.
func codexChangeDiffs(it codexItem) string {
	diffs := make([]string, 0, len(it.Changes))
	for _, c := range it.Changes {
		diffs = append(diffs, c.Diff)
	}
	return strings.Join(diffs, "\n")
}

// readChangeStarts reads the files of a file change as it starts.
func (s *codexSession) readChangeStarts(it codexItem) map[string]fileState {
	if len(it.Changes) == 0 {
		return nil
	}
	out := make(map[string]fileState, len(it.Changes))
	for _, c := range it.Changes {
		if p := absPath(c.Path, s.opts.Cwd); filepath.IsAbs(p) {
			out[p] = readFileState(p)
		}
	}
	return out
}

// changeFiles snapshots a completed file change's files: the start read is the before
// when it differs from the file after (else unknown); an added file is created.
func (s *codexSession) changeFiles(it codexItem, starts map[string]fileState) []protocol.AgentToolFile {
	var out []protocol.AgentToolFile
	seen := map[string]bool{}
	for _, c := range it.Changes {
		p := absPath(c.Path, s.opts.Cwd)
		if !filepath.IsAbs(p) || seen[p] {
			continue
		}
		seen[p] = true
		start, ok := starts[p]
		if !ok && c.Kind.Type == "add" {
			start = fileState{known: true} // did not exist
		}
		if f, ok := snapshotFile(p, start, replaceBefore(start), s.redact); ok {
			out = append(out, f)
		}
	}
	return out
}

// codexStatus maps a codex item's status to a tool call's; a status codex may add later
// reads as running.
func codexStatus(st string) protocol.ToolCallStatus {
	switch st {
	case "completed":
		return protocol.ToolCompleted
	case "failed", "declined":
		return protocol.ToolFailed
	}
	return protocol.ToolRunning
}

func codexToolCall(it codexItem) *protocol.AgentToolCall {
	tc := &protocol.AgentToolCall{ID: it.ID, Status: codexStatus(it.Status)}
	switch it.Type {
	case "commandExecution":
		tc.Name, tc.Kind = "exec", protocol.ToolExecute
		tc.Title = "Run: " + textutil.EllipsizeBytes(strings.TrimSpace(it.Command), 200)
		tc.Input = textutil.EllipsizeBytes(it.Command, claudeInputMax)
		if it.AggregatedOutput != nil {
			tc.Output = *it.AggregatedOutput
		}
		if it.ExitCode != nil {
			n := *it.ExitCode
			tc.ExitCode = &n
			if n != 0 && tc.Status == protocol.ToolCompleted {
				tc.Status = protocol.ToolFailed
			}
		}
		if it.ExitCode != nil && tc.Output == "" && tc.Status != protocol.ToolRunning {
			tc.Output = fmt.Sprintf("exit code %d", *it.ExitCode)
		}
	case "fileChange":
		tc.Name, tc.Kind = "patch", protocol.ToolEdit
		var diffs []string
		for _, c := range it.Changes {
			tc.Paths = append(tc.Paths, c.Path)
			diffs = append(diffs, c.Diff)
		}
		tc.Title = "Edit: " + strings.Join(tc.Paths, ", ")
		if len(tc.Paths) == 0 {
			tc.Title = "Edit files"
		}
		tc.Input = textutil.EllipsizeBytes(strings.Join(diffs, "\n"), claudeInputMax)
		if it.Status == "declined" {
			tc.Output = "declined"
		}
	case "mcpToolCall":
		tc.Name, tc.Kind = it.Server+"."+it.Tool, protocol.ToolOther
		tc.Title = it.Server + ": " + it.Tool
		tc.Input = TruncateJSON(string(it.Arguments), claudeInputMax)
		if it.Error != nil {
			tc.Output = it.Error.Message
		} else if len(it.Result) > 0 && string(it.Result) != "null" {
			tc.Output, tc.Images = codexMCPResult(it.Result)
			// Read from the whole result: the card's output is cut below.
			tc.Links = MergeLinks(tc.Links, ToolLinks(tc.Name, tc.Kind, tc.Output)...)
		}
	case "dynamicToolCall":
		tc.Name, tc.Kind, tc.Title = it.Tool, protocol.ToolOther, it.Tool
		tc.Input = TruncateJSON(string(it.Arguments), claudeInputMax)
	case "webSearch":
		tc.Name, tc.Kind, tc.Title = "web_search", protocol.ToolFetch, "Search the web: "+it.Query
		if len(it.Action) > 0 && string(it.Action) != "null" {
			tc.Output = `{"action":` + string(it.Action) + `}`
		}
	case "imageView":
		tc.Name, tc.Kind, tc.Title = "view_image", protocol.ToolRead, "View: "+it.Path
		if it.Path != "" {
			tc.Paths = []string{it.Path}
			tc.Images = []protocol.AgentImage{{
				Path:      it.Path,
				MediaType: imageMediaType(it.Path),
				Name:      filepath.Base(it.Path),
			}}
		}
	case "collabAgentToolCall":
		tc.Name, tc.Kind, tc.Title = it.Type, protocol.ToolThink, codexCollabTitle(it)
		if it.Prompt != nil {
			tc.Input = textutil.EllipsizeBytes(*it.Prompt, claudeInputMax)
		}
	case "subAgentActivity":
		if it.Kind != "started" {
			return nil // its end, a message to it: the sub-agent's own state, no card
		}
		tc.Name, tc.Kind, tc.Title = it.Type, protocol.ToolThink, "Sub-agent: "+codexAgentName(it.AgentPath)
	default:
		return nil
	}
	return tc
}

func codexMCPResult(raw jsontext.Value) (string, []protocol.AgentImage) {
	var r struct {
		Content []struct {
			Type     string `json:"type"`
			Text     string `json:"text"`
			Data     string `json:"data"`
			MimeType string `json:"mimeType"`
		} `json:"content"`
	}
	if unmarshal(raw, &r) == nil && len(r.Content) > 0 {
		var parts []string
		var imgs []protocol.AgentImage
		for _, c := range r.Content {
			switch c.Type {
			case "text":
				parts = append(parts, c.Text)
			case "image":
				if img, ok := inlineImageRef(c.MimeType, c.Data, "", "", true); ok {
					imgs = mergeImages(imgs, img)
				}
			}
		}
		return strings.Join(parts, "\n"), imgs
	}
	return string(raw), nil
}

// --- server requests ------------------------------------------------------------------------

// codexApprovalParams are the fields app-server's approval requests share.
type codexApprovalParams struct {
	ThreadID string  `json:"threadId"`
	ItemID   string  `json:"itemId"`
	Reason   *string `json:"reason"`
	Command  *string `json:"command"`
	Cwd      *string `json:"cwd"`
}

// codexPermOptions are the choices offered on a permission elicitation.
func codexPermOptions() []protocol.AgentElicitationOption {
	return []protocol.AgentElicitationOption{
		{ID: "allow_once", Label: "Allow", Kind: protocol.OptionAllowOnce},
		{ID: "allow_always", Label: "Always allow", Kind: protocol.OptionAllowAlways},
		{ID: "reject", Label: "Deny", Kind: protocol.OptionRejectOnce},
	}
}

// onRequest handles a server request from app-server: an approval or a question
// becomes a pending elicitation (or is answered at once under full access or a
// workdir auto-approval); anything else is declined or refused.
func (s *codexSession) onRequest(gen int, id jsontext.Value, method string, params jsontext.Value) {
	s.mu.Lock()
	live := gen == s.procGen
	conn := s.conn
	t := s.turn
	s.mu.Unlock()
	if !live || conn == nil {
		return
	}
	elicID := "codex-" + codexIDKey(id)
	p := &codexPending{elicID: elicID, rpcID: id, method: method, kind: protocol.ElicitPermission}
	el := &protocol.AgentElicitation{ID: elicID, Kind: protocol.ElicitPermission}
	var common codexApprovalParams
	_ = unmarshal(params, &common)
	reason := ""
	if common.Reason != nil {
		reason = *common.Reason
	}
	switch method {
	case "item/commandExecution/requestApproval":
		s.fillCommandApproval(el, t, &common, reason)
	case "item/fileChange/requestApproval":
		s.fillFileChangeApproval(el, t, common.ItemID, reason)
	case "item/permissions/requestApproval":
		fillCodexPermissionsApproval(el, p, params, reason)
	case "item/tool/requestUserInput":
		if !fillCodexUserInput(el, p, params) {
			_ = conn.respondError(id, -32602, "no questions")
			return
		}
	case "mcpServer/elicitation/request":
		_ = conn.respond(id, map[string]any{"action": "decline", "content": nil, "_meta": nil})
		return
	default:
		// account/chatgptAuthTokens/refresh, attestation/generate, legacy v1 approvals,
		// item/tool/call (no client tools registered): not supported.
		_ = conn.respondError(id, -32601, "syre does not support "+method)
		return
	}
	s.mu.Lock()
	fullAccess := protocol.IsFullAccessApproval(s.mode)
	if p.kind == protocol.ElicitPermission {
		if s.opts.FleetTools {
			s.mu.Unlock()
			_ = conn.respond(id, codexAnswer(p, protocol.AgentChatRespond{OptionID: "reject"}))
			return
		}
		if fullAccess {
			s.mu.Unlock()
			_ = conn.respond(id, codexAnswer(p, protocol.AgentChatRespond{OptionID: "allow_always"}))
			return
		}
		dec, autoOK := workdirAutoApproves(&s.opts, s.mode, el.ToolCall, params)
		if autoOK {
			s.mu.Unlock()
			_ = conn.respond(id, codexAnswer(p, protocol.AgentChatRespond{OptionID: "allow_once"}))
			return
		}
		el.HardStop = dec.HardStop
		el.HardStopReason = dec.HardStopReason
	}
	s.pending[elicID] = p
	tid := ""
	if s.turn != nil {
		tid = s.turn.id
	}
	s.mu.Unlock()
	// A sub-agent's request is shown as the sub-agent's.
	s.emit(protocol.AgentChatEvent{Kind: protocol.EventElicitation, TurnID: tid, ParentToolCallID: s.subOf(common.ThreadID), Elicitation: el})
}

// fillCommandApproval fills el for a command-execution approval: the command (or,
// when the request omits it, the turn's earlier item for it) to run in cwd.
func (s *codexSession) fillCommandApproval(el *protocol.AgentElicitation, t *codexTurn, common *codexApprovalParams, reason string) {
	cmd := ""
	if common.Command != nil {
		cmd = *common.Command
	}
	cwd := ""
	if common.Cwd != nil {
		cwd = *common.Cwd
	}
	tc := &protocol.AgentToolCall{ID: common.ItemID, Name: "exec", Kind: protocol.ToolExecute, Status: protocol.ToolPending, Title: "Run: " + textutil.EllipsizeBytes(cmd, 200), Input: textutil.EllipsizeBytes(cmd, claudeInputMax)}
	if t != nil {
		s.mu.Lock()
		if prev := t.items[common.ItemID]; prev != nil && cmd == "" {
			tc.Title, tc.Input = prev.Title, prev.Input
			cmd = prev.Input
		}
		s.mu.Unlock()
	}
	el.ToolCall, el.Options = tc, codexPermOptions()
	el.Permission = &protocol.AgentPermission{
		Action:  protocol.PermissionActionRun,
		Command: cmd,
		Cwd:     cwd,
		Note:    reason,
	}
	protocol.NormalizePermission(el)
}

// fillFileChangeApproval fills el for a file-change approval, from the turn's
// earlier item for it when there is one.
func (s *codexSession) fillFileChangeApproval(el *protocol.AgentElicitation, t *codexTurn, itemID, reason string) {
	tc := &protocol.AgentToolCall{ID: itemID, Name: "patch", Kind: protocol.ToolEdit, Status: protocol.ToolPending, Title: "Edit files"}
	if t != nil {
		s.mu.Lock()
		if prev := t.items[itemID]; prev != nil {
			cp := *prev
			tc = &cp
			tc.Status = protocol.ToolPending
		}
		s.mu.Unlock()
	}
	el.ToolCall, el.Options = tc, codexPermOptions()
	el.Permission = &protocol.AgentPermission{
		Action: protocol.PermissionActionEdit,
		Paths:  tc.Paths,
		Note:   reason,
	}
	protocol.NormalizePermission(el)
}

// fillCodexPermissionsApproval fills el and p for a request to grant extra
// permissions, keeping the requested permissions on p for the answer.
func fillCodexPermissionsApproval(el *protocol.AgentElicitation, p *codexPending, params jsontext.Value, reason string) {
	var pp struct {
		Permissions jsontext.Value `json:"permissions"`
	}
	_ = unmarshal(params, &pp)
	p.permissions = pp.Permissions
	el.Permission = &protocol.AgentPermission{
		Action:  protocol.PermissionActionOther,
		Summary: "Grant extra permissions",
		Tool:    "codex",
		Note:    reason,
		Raw:     textutil.EllipsizeBytes(string(pp.Permissions), 500),
	}
	el.Options = codexPermOptions()
	protocol.NormalizePermission(el)
}

// fillCodexUserInput turns a requestUserInput request into a question
// elicitation: the first question with its options, and every question's id on p.
// It returns false when the request has no questions.
func fillCodexUserInput(el *protocol.AgentElicitation, p *codexPending, params jsontext.Value) bool {
	var q struct {
		Questions []struct {
			ID       string `json:"id"`
			Header   string `json:"header"`
			Question string `json:"question"`
			Options  []struct {
				Label string `json:"label"`
			} `json:"options"`
		} `json:"questions"`
	}
	if unmarshal(params, &q) != nil || len(q.Questions) == 0 {
		return false
	}
	p.kind, el.Kind = protocol.ElicitQuestion, protocol.ElicitQuestion
	el.Title, el.AllowText = q.Questions[0].Question, true
	for i, o := range q.Questions[0].Options {
		p.options = append(p.options, o.Label)
		el.Options = append(el.Options, protocol.AgentElicitationOption{ID: fmt.Sprintf("opt_%d", i), Label: o.Label, Kind: protocol.OptionChoice})
	}
	for _, qq := range q.Questions {
		p.questionIDs = append(p.questionIDs, qq.ID)
	}
	return true
}

// ProcessID is the app-server process id, 0 while none runs (ProcessIDer).
func (s *codexSession) ProcessID() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	if p, ok := s.proc.(interface{ pid() int }); ok {
		return p.pid()
	}
	return 0
}

// Suspend freezes the app-server process tree (Suspender).
func (s *codexSession) Suspend() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.suspended {
		return nil
	}
	if p, ok := s.proc.(interface{ pid() int }); ok {
		if err := proctree.Suspend(p.pid()); err != nil {
			return err
		}
	}
	s.suspended = true
	return nil
}

// Resume thaws the app-server process tree (Suspender).
func (s *codexSession) Resume() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.suspended {
		return nil
	}
	if p, ok := s.proc.(interface{ pid() int }); ok {
		if err := proctree.Resume(p.pid()); err != nil && !errors.Is(err, proctree.ErrNoProcess) {
			return err
		}
	}
	s.suspended = false
	return nil
}
