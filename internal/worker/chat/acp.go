package chat

// acpEngine drives agent CLIs that speak the Agent Client Protocol (JSON-RPC 2.0 over
// stdio): grok (`grok agent stdio`), agy (`agy acp`), copilot (`copilot --acp`) and muse
// (`muse acp`). One process per chat session; per-agent differences live
// in acp_agents.go.

import (
	"cmp"
	"context"
	"encoding/base64"
	"encoding/json/jsontext"
	"errors"
	"fmt"
	"mime"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/textutil"
	"github.com/BryanSant/syre/internal/worker/drivers"
	"github.com/BryanSant/syre/internal/worker/launch"
	"github.com/BryanSant/syre/internal/worker/proctree"
)

// Tunables (variables so tests can shorten them).
var (
	acpInitTimeout    = 60 * time.Second
	acpSessionTimeout = 90 * time.Second
	acpControlTimeout = 30 * time.Second
	acpKillGrace      = 3 * time.Second
	acpProbeTTL       = 5 * time.Minute
)

const (
	acpToolTextMax = 2000
	acpAttachMax   = 256 << 10
	acpClientName  = "syre"
)

// TerminalAuthProvider is optionally implemented by engines that learn login
// arguments from an agent's ACP initialize metadata (_meta["terminal-auth"]).
type TerminalAuthProvider interface {
	TerminalAuthArgs(acct Account) ([]string, bool)
}

// NewACPEngine returns the engine for one ACP agent (grok, agy, copilot, muse).
func NewACPEngine(agent string) (Engine, error) {
	ad, ok := acpAdapters[agent]
	if !ok {
		return nil, fmt.Errorf("acp: unknown agent %q", agent)
	}
	return &acpEngine{
		ad:           ad,
		probes:       map[string]*acpProbeEntry{},
		terminalAuth: map[string][]string{},
		usages:       map[string]*acpUsageEntry{},
	}, nil
}

type acpEngine struct {
	ad *acpAdapter

	probeMu      sync.Mutex
	probes       map[string]*acpProbeEntry
	terminalAuth map[string][]string

	usageMu sync.Mutex
	usages  map[string]*acpUsageEntry
}

func (e *acpEngine) Agent() string { return e.ad.Agent }

// --- process + handshake ----------------------------------------------------------------

// acpConn is one running agent process with its JSON-RPC connection.
type acpConn struct {
	proc *Proc
	rpc  *rpcConn
	init acpInitResult
	argv []string
}

func (e *acpEngine) binary(acct Account) string {
	if acct.Binary != "" {
		return acct.Binary
	}
	return e.ad.DefaultBinary
}

// start launches the agent and runs initialize. handler receives agent→client traffic.
func (e *acpEngine) start(ctx context.Context, acct Account, cwd string, l acpLaunch, gs *launch.Spec, handler rpcHandler) (*acpConn, error) {
	argv := append(append([]string{}, acct.ArgsPrefix...), e.ad.argv(l)...)
	env := acct.Env
	if e.ad.launchEnv != nil {
		if extra := e.ad.launchEnv(l); len(extra) > 0 {
			merged := make(map[string]string, len(acct.Env)+len(extra))
			for k, v := range acct.Env {
				merged[k] = v
			}
			for k, v := range extra {
				merged[k] = v
			}
			env = merged
		}
	}
	proc, err := StartProc(ProcSpec{Binary: e.binary(acct), Args: argv, Dir: cwd, Env: env, Guard: gs})
	if err != nil {
		return nil, err
	}
	c := &acpConn{proc: proc, argv: argv}
	c.rpc = newRPCConn(proc.Stdout, proc.Stdin, handler)
	ictx, cancel := context.WithTimeout(ctx, acpInitTimeout)
	defer cancel()
	caps := map[string]any{
		// The agent uses its own file and terminal tools.
		"fs":       map[string]any{"readTextFile": false, "writeTextFile": false},
		"terminal": false,
	}
	err = c.rpc.Call(ictx, "initialize", map[string]any{
		"protocolVersion":    1,
		"clientCapabilities": caps,
		"clientInfo":         map[string]any{"name": acpClientName, "title": "Syre", "version": "1"},
	}, &c.init)
	if err != nil {
		return c, err
	}
	return c, nil
}

func (c *acpConn) kill() {
	if c != nil && c.proc != nil {
		c.proc.Kill(acpKillGrace)
	}
}

// killTree is kill, then waits for the agent's whole process tree to exit (a probe
// removes the directory it ran in next).
func (c *acpConn) killTree() {
	if c != nil && c.proc != nil {
		c.proc.KillTree(acpKillGrace)
	}
}

// bridgeCommand is the executable used to bridge HTTP MCP servers to stdio for agents
// that don't accept HTTP MCP (syred itself: `syred mcp-bridge`). Tests override it.
var bridgeCommand = func() string {
	exe, err := os.Executable()
	if err != nil {
		return ""
	}
	return exe
}

// mcpServers converts opts.MCPServers to ACP session/new entries: HTTP when the agent
// advertises mcpCapabilities.http, otherwise a stdio entry running `syred mcp-bridge`
// with the URL and headers in its environment (agy accepts only stdio MCP over ACP).
func mcpServers(init *acpInitResult, servers []protocol.AgentMCPServer) []any {
	out := []any{}
	if !init.AgentCapabilities.MCPCapabilities.HTTP {
		exe := bridgeCommand()
		if exe == "" {
			return out
		}
		for _, s := range servers {
			hdr, _ := marshalLine(s.Headers)
			out = append(out, map[string]any{
				"name":    s.Name,
				"command": exe,
				"args":    []string{"mcp-bridge"},
				"env": []map[string]string{
					{"name": "SYRE_MCP_BRIDGE_URL", "value": s.URL},
					{"name": "SYRE_MCP_BRIDGE_HEADERS", "value": string(hdr)},
				},
			})
		}
		return out
	}
	for _, s := range servers {
		headers := []map[string]string{}
		for k, v := range s.Headers {
			headers = append(headers, map[string]string{"name": k, "value": v})
		}
		out = append(out, map[string]any{"type": "http", "name": s.Name, "url": s.URL, "headers": headers})
	}
	return out
}

// --- session ----------------------------------------------------------------------------

type acpPerm struct {
	rpcID   jsontext.Value
	options []protocol.AgentElicitationOption
	tool    *protocol.AgentToolCall
}

type acpTurn struct {
	id        string
	msgN      int
	msgID     string
	text      strings.Builder
	images    []protocol.AgentImage
	cancelled bool
	replay    bool
	// history is the lostContext token of the replay the prompt carries (0: none).
	history int
	usage   *protocol.AgentTokenUsage
	costUSD float64
	tools   map[string]*protocol.AgentToolCall
}

// acpSession is one live chat. Locking: opMu serializes operations that talk to the agent
// and may block (connect, restart, set_model/set_mode); mu guards state shared with the
// JSON-RPC read loop and is never held across an RPC call, because agents send
// notifications (config_option_update, current_mode_update) before their responses.
type acpSession struct {
	eng  *acpEngine
	ad   *acpAdapter
	acct Account
	opts protocol.AgentChatOpen
	emit Emit

	opMu sync.Mutex

	mu          sync.Mutex
	suspended   bool // process tree frozen by the user
	conn        *acpConn
	sessionID   string
	sess        acpSessionResult
	catalog     acpCatalog
	model       string // user-facing model id
	effort      string
	approval    protocol.ApprovalMode
	launch      acpLaunch
	needRestart bool
	restartWhy  string
	turn        *acpTurn
	perms       map[string]*acpPerm
	permN       int
	mcpFile     string // launch MCP config (acpAdapter.launchMCP); removed on Close
	loading     bool   // session/load replay in progress: drop replayed updates
	sysPending  string
	commands    []string
	jobs        acpJobTracker // acpAdapter.jobs' tracker, made on first use (copilot_jobs.go)
	closed      bool
	dead        bool // process exited outside a turn
	connecting  bool // connect is running: its own calls report an exit
	// lost: the agent session is a new one, started because the chat's own could not
	// be resumed; its first prompt replays the chat.
	lost lostContext
}

// Open starts (or resumes) a session.
func (e *acpEngine) Open(ctx context.Context, acct Account, opts protocol.AgentChatOpen, emit Emit) (Session, error) {
	acct = accountWithGitBash(acct, e.ad.Agent, opts.UseGitBash)
	s := &acpSession{eng: e, ad: e.ad, acct: acct, opts: opts, emit: emit, perms: map[string]*acpPerm{}}
	ap, ok := e.ad.approval(opts.ApprovalMode)
	if !ok {
		ce := &protocol.AgentChatError{Kind: protocol.ErrKindOther, Message: fmt.Sprintf("%s has no approval mode %q", e.ad.Label, opts.ApprovalMode)}
		s.fail(ce)
		return nil, &acpOpenError{ce}
	}
	s.approval = ap.Mode.ID
	s.model, s.effort = opts.Model, normalizeEffort(opts.Effort)
	s.emitEv(protocol.AgentChatEvent{Kind: protocol.EventStatus, Status: protocol.ChatStatusStarting})

	s.opMu.Lock()
	err := s.connect(ctx, opts.AgentSessionID)
	s.opMu.Unlock()
	if err != nil {
		s.removeMCPConfig()
		s.fail(err.chatErr)
		return nil, err
	}
	s.emitReady()
	s.emitEv(protocol.AgentChatEvent{Kind: protocol.EventStatus, Status: protocol.ChatStatusIdle})
	return s, nil
}

type acpOpenError struct{ chatErr *protocol.AgentChatError }

func (e *acpOpenError) Error() string { return string(e.chatErr.Kind) + ": " + e.chatErr.Message }

func (s *acpSession) ecFor(conn *acpConn, phase string) errContext {
	ec := errContext{ad: s.ad, acct: s.acct, phase: phase}
	if conn != nil {
		ec.proc = conn.proc
		ec.init = &conn.init
	}
	return ec
}

// wantLaunchLocked is the launch the session's current settings call for. Caller holds
// s.mu.
func (s *acpSession) wantLaunchLocked() acpLaunch {
	l := acpLaunch{Approval: s.launchApprovalLocked(), MCPConfig: s.mcpFile, PluginDir: s.opts.SkillPluginDir, FleetTools: s.opts.FleetTools}
	for _, srv := range s.opts.MCPServers {
		l.ToolTimeoutMS = max(l.ToolTimeoutMS, srv.ToolTimeoutSeconds*1000)
	}
	if s.ad.LaunchModel {
		l.Model, l.Effort = s.model, s.effort
	}
	return l
}

// ensureMCPConfig writes the launch MCP config file once for agents that take Syre's
// MCP servers at launch (acpAdapter.launchMCP). Requires opMu.
func (s *acpSession) ensureMCPConfig() error {
	s.mu.Lock()
	need := s.ad.launchMCP != nil && len(s.opts.MCPServers) > 0 && s.mcpFile == ""
	s.mu.Unlock()
	if !need {
		return nil
	}
	data, err := s.ad.launchMCP(s.opts.MCPServers)
	if err != nil {
		return err
	}
	path, err := writePrivateMCPConfig(data)
	if err != nil {
		return err
	}
	s.mu.Lock()
	s.mcpFile = path
	s.mu.Unlock()
	return nil
}

func (s *acpSession) removeMCPConfig() {
	s.mu.Lock()
	path := s.mcpFile
	s.mcpFile = ""
	s.mu.Unlock()
	if path != "" {
		_ = os.Remove(path)
	}
}

// abort detaches conn, classifies err and kills conn.
func (s *acpSession) abort(conn *acpConn, phase string, err error) *acpOpenError {
	s.mu.Lock()
	if s.conn == conn {
		s.conn = nil
	}
	s.mu.Unlock()
	ce := s.ecFor(conn, phase).classify(err)
	conn.kill()
	return &acpOpenError{ce}
}

// connect launches the process, initializes, creates or resumes the agent session and
// applies model/effort/approval. Requires opMu. On failure the process is gone.
func (s *acpSession) connect(ctx context.Context, resumeID string) *acpOpenError {
	if err := s.ensureMCPConfig(); err != nil {
		return &acpOpenError{s.ecFor(nil, "launch").classify(err)}
	}
	s.mu.Lock()
	s.launch = s.wantLaunchLocked()
	launch := s.launch
	// An agent may answer a call with an error (e.g. auth required) and exit at
	// once; monitor must leave reporting to connect, which classifies the reply.
	s.connecting = true
	s.mu.Unlock()
	defer func() {
		s.mu.Lock()
		s.connecting = false
		s.mu.Unlock()
	}()

	conn, err := s.eng.start(ctx, s.acct, s.opts.Cwd, launch, chatGuard(s.opts), s.handle)
	if err != nil {
		if conn == nil {
			return &acpOpenError{s.ecFor(nil, "launch").classify(err)}
		}
		return s.abort(conn, "initialize", err)
	}
	s.mu.Lock()
	s.conn = conn
	s.dead = false
	s.mu.Unlock()
	go s.monitor(conn)

	init := &conn.init
	servers := s.opts.MCPServers
	if launch.MCPConfig != "" {
		servers = nil // given at launch
	}
	mcp := mcpServers(init, servers)
	if len(servers) > 0 && len(mcp) == 0 {
		s.emitEv(protocol.AgentChatEvent{Kind: protocol.EventStatus, Status: protocol.ChatStatusStarting,
			Text: s.ad.Label + " could not be given Syre's tools (ask_user, fleet) in this chat."})
	}
	resumed, forked, lost := false, false, false
	if resumeID == "" && s.opts.ForkFrom != "" {
		// A side-conversation fork: copy the asking session, then attach to the copy.
		forkID, ferr := s.fork(ctx, conn, s.opts.ForkFrom, mcp)
		if ferr != nil {
			return s.abort(conn, "fork session", ferr)
		}
		resumeID, forked = forkID, true
	}
	if resumeID != "" {
		resumed, err = s.resume(ctx, conn, resumeID, mcp)
		if err != nil {
			ce := s.ecFor(conn, "session/load").classify(err)
			if ce.Kind == protocol.ErrKindAuth || ce.Kind == protocol.ErrKindExit || forked {
				return s.abort(conn, "session/load", err)
			}
			s.emitEv(protocol.AgentChatEvent{Kind: protocol.EventStatus, Status: protocol.ChatStatusStarting,
				Text: "Could not resume the previous " + s.ad.Label + " session (" + ce.Message + "); starting a new one."})
			// The new session has none of the chat: its first prompt replays it.
			lost = true
		}
	}
	if !resumed {
		params := map[string]any{"cwd": s.opts.Cwd, "mcpServers": mcp}
		meta := s.sessionMeta()
		sysPending := ""
		if sp := strings.TrimSpace(s.opts.SystemPrompt); sp != "" {
			if init.systemPromptAppend() {
				meta["antigravity"] = map[string]any{"systemPrompt": map[string]any{"append": sp}}
			} else {
				sysPending = sp
			}
		}
		if len(meta) > 0 {
			params["_meta"] = meta
		}
		sctx, cancel := context.WithTimeout(ctx, acpSessionTimeout)
		var res acpSessionResult
		err = conn.rpc.Call(sctx, "session/new", params, &res)
		cancel()
		if err == nil && res.SessionID == "" {
			err = &protocolError{msg: "session/new returned no sessionId"}
		}
		if err != nil {
			return s.abort(conn, "session/new", err)
		}
		s.mu.Lock()
		s.sess, s.sessionID, s.sysPending = res, res.SessionID, sysPending
		s.mu.Unlock()
		if lost {
			s.lost.mark()
		}
	}
	s.mu.Lock()
	s.catalog = buildCatalog(&s.sess)
	s.mu.Unlock()
	if err := s.applyModel(ctx); err != nil {
		return s.abort(conn, "set model", err)
	}
	if err := s.applyApproval(ctx); err != nil {
		return s.abort(conn, "set mode", err)
	}
	// Every call succeeded, but the process may have exited since (monitor
	// stays quiet while connecting).
	select {
	case <-conn.proc.Done():
		return s.abort(conn, "startup", errRPCClosed)
	default:
	}
	return nil
}

// fork copies session id into a new session (standard session/fork when advertised,
// else the agent's own method) and returns the new session's id.
func (s *acpSession) fork(ctx context.Context, conn *acpConn, id string, mcp []any) (string, error) {
	sctx, cancel := context.WithTimeout(ctx, acpSessionTimeout)
	defer cancel()
	var res struct {
		SessionID    string `json:"sessionId"`
		NewSessionID string `json:"newSessionId"`
	}
	switch {
	case conn.init.AgentCapabilities.SessionCapabilities.Fork.set:
		if err := conn.rpc.Call(sctx, "session/fork", map[string]any{"sessionId": id, "cwd": s.opts.Cwd, "mcpServers": mcp}, &res); err != nil {
			return "", err
		}
	case s.ad.ForkMethod != "":
		if err := conn.rpc.Call(sctx, s.ad.ForkMethod, map[string]any{"sourceSessionId": id, "sourceCwd": s.opts.Cwd, "newCwd": s.opts.Cwd}, &res); err != nil {
			return "", err
		}
	default:
		return "", errors.New(s.ad.Label + " can't fork sessions")
	}
	if nid := cmp.Or(res.NewSessionID, res.SessionID); nid != "" {
		return nid, nil
	}
	return "", &protocolError{msg: "fork returned no session id"}
}

// resume tries session/resume (no history replay) then session/load (replayed updates
// are dropped).
func (s *acpSession) resume(ctx context.Context, conn *acpConn, id string, mcp []any) (bool, error) {
	caps := conn.init.AgentCapabilities
	params := map[string]any{"sessionId": id, "cwd": s.opts.Cwd, "mcpServers": mcp}
	if meta := s.sessionMeta(); len(meta) > 0 {
		params["_meta"] = meta
	}
	var res acpSessionResult
	sctx, cancel := context.WithTimeout(ctx, acpSessionTimeout)
	defer cancel()
	var err error
	switch {
	case caps.SessionCapabilities.Resume.set:
		err = conn.rpc.Call(sctx, "session/resume", params, &res)
	case caps.LoadSession || caps.SessionCapabilities.Load.set:
		s.mu.Lock()
		s.loading = true
		s.mu.Unlock()
		err = conn.rpc.Call(sctx, "session/load", params, &res)
		s.mu.Lock()
		s.loading = false
		s.mu.Unlock()
	default:
		return false, errors.New("agent cannot resume sessions")
	}
	if err != nil {
		return false, err
	}
	res.SessionID = id
	s.mu.Lock()
	// Keep what the replay reported (modes, config) when resume/load omits it.
	if res.Models == nil {
		res.Models = s.sess.Models
	}
	if res.Modes == nil {
		res.Modes = s.sess.Modes
	}
	if res.ConfigOptions == nil {
		res.ConfigOptions = s.sess.ConfigOptions
	}
	s.sess, s.sessionID, s.sysPending = res, id, ""
	s.mu.Unlock()
	return true, nil
}

// sessionMeta is the adapter's _meta for the current approval mode.
func (s *acpSession) sessionMeta() map[string]any {
	meta := map[string]any{}
	if s.ad.sessionMeta != nil {
		s.mu.Lock()
		approval := s.approval
		s.mu.Unlock()
		for k, v := range s.ad.sessionMeta(approval) {
			meta[k] = v
		}
	}
	if s.ad.SkillsMeta && s.opts.SkillPluginDir != "" {
		// Syre's skills for this session only (skills.go).
		meta["pluginDirs"] = []string{s.opts.SkillPluginDir}
	}
	return meta
}

// launchApprovalLocked is the approval id whose launch flags the process runs with.
func (s *acpSession) launchApprovalLocked() protocol.ApprovalMode {
	if ap, ok := s.ad.approval(s.approval); ok && ap.Launch {
		return ap.Mode.ID
	}
	return ""
}

// call sends a session-scoped request (without holding mu).
func (s *acpSession) call(ctx context.Context, method string, params map[string]any, result any) error {
	s.mu.Lock()
	conn, sid := s.conn, s.sessionID
	s.mu.Unlock()
	if conn == nil {
		return errRPCClosed
	}
	params["sessionId"] = sid
	cctx, cancel := context.WithTimeout(ctx, acpControlTimeout)
	defer cancel()
	return conn.rpc.Call(cctx, method, params, result)
}

// applyModel applies the wanted model and effort to the live session. Requires opMu.
func (s *acpSession) applyModel(ctx context.Context) error {
	s.mu.Lock()
	if s.ad.LaunchModel {
		// copilot: model/effort were passed at launch.
		if s.model == "" {
			s.model = "auto"
		}
		s.mu.Unlock()
		return nil
	}
	cat, model, effort := s.catalog, s.model, s.effort
	hasModels := s.sess.Models != nil
	curID := ""
	if hasModels {
		curID = s.sess.Models.CurrentModelID
	} else if o, ok := findConfig(s.sess.ConfigOptions, "model"); ok {
		curID = o.current()
	}
	cfgs := s.sess.ConfigOptions
	s.mu.Unlock()
	if len(cat.Entries) == 0 {
		return nil
	}
	sel, ok := cat.resolve(model, effort)
	if !ok {
		return &rpcError{Code: rpcInvalidParams, Message: "Invalid model", Data: jsontext.Value(strconv.Quote("unknown model " + model))}
	}
	if sel.ModelID != "" && sel.ModelID != curID {
		var err error
		if hasModels {
			err = s.call(ctx, "session/set_model", map[string]any{"modelId": sel.ModelID}, nil)
		} else {
			_, err = s.setConfig(ctx, "model", sel.ModelID)
		}
		if err != nil {
			return err
		}
		s.mu.Lock()
		if s.sess.Models != nil {
			s.sess.Models.CurrentModelID = sel.ModelID
		}
		cfgs = s.sess.ConfigOptions
		s.mu.Unlock()
	}
	if sel.EffortConfig != "" {
		if o, ok := findConfig(cfgs, sel.EffortConfig); !ok || o.current() != sel.Effort {
			if _, err := s.setConfig(ctx, sel.EffortConfig, sel.Effort); err != nil {
				return err
			}
		}
	}
	s.mu.Lock()
	s.catalog.CurrentModel, s.catalog.CurrentEffort = sel.Model, sel.Effort
	s.model, s.effort = sel.Model, sel.Effort
	s.mu.Unlock()
	if sel.Note != "" {
		s.emitEv(protocol.AgentChatEvent{Kind: protocol.EventStatus, Status: s.currentStatus(), Text: sel.Note})
	}
	return nil
}

func (s *acpSession) setConfig(ctx context.Context, id, value string) ([]acpConfigOption, error) {
	var res struct {
		ConfigOptions []acpConfigOption `json:"configOptions"`
	}
	if err := s.call(ctx, "session/set_config_option", map[string]any{"configId": id, "value": value}, &res); err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(res.ConfigOptions) > 0 {
		s.sess.ConfigOptions = res.ConfigOptions
	}
	return s.sess.ConfigOptions, nil
}

// applyApproval applies the wanted approval mode. Requires opMu.
// acpModeOffered reports whether the session lists mode among its modes (or its "mode"
// config option's values). A session that lists none can't be checked, and is asked.
func acpModeOffered(modes *acpModeState, opt acpConfigOption, hasOpt bool, mode string) bool {
	if modes != nil && len(modes.AvailableModes) > 0 {
		for _, m := range modes.AvailableModes {
			if m.ID == mode {
				return true
			}
		}
		return false
	}
	if modes == nil && hasOpt && len(opt.Options) > 0 {
		return opt.has(mode)
	}
	return true
}

func (s *acpSession) applyApproval(ctx context.Context) error {
	s.mu.Lock()
	ap, _ := s.ad.approval(s.approval)
	cur, hasModes := "", s.sess.Modes != nil
	if hasModes {
		cur = s.sess.Modes.CurrentModeID
	}
	modeOpt, modeCfg := findConfig(s.sess.ConfigOptions, "mode")
	if !hasModes && modeCfg {
		cur = modeOpt.current()
	}
	offered := acpModeOffered(s.sess.Modes, modeOpt, modeCfg, ap.ACPMode)
	s.mu.Unlock()
	if ap.ACPMode != "" && cur != ap.ACPMode {
		if !offered {
			return fmt.Errorf("%s does not offer the %q mode Syre uses for %s", s.ad.Label, ap.ACPMode, ap.Mode.Label)
		}
		var err error
		if !hasModes && modeCfg {
			_, err = s.setConfig(ctx, "mode", ap.ACPMode)
		} else {
			err = s.call(ctx, "session/set_mode", map[string]any{"modeId": ap.ACPMode}, nil)
		}
		if err != nil {
			return err
		}
		s.mu.Lock()
		if s.sess.Modes == nil {
			s.sess.Modes = &acpModeState{}
		}
		s.sess.Modes.CurrentModeID = ap.ACPMode
		s.mu.Unlock()
	}
	for id, v := range ap.Config {
		s.mu.Lock()
		o, ok := findConfig(s.sess.ConfigOptions, id)
		s.mu.Unlock()
		if !ok || o.current() == v || !o.has(v) {
			continue
		}
		if _, err := s.setConfig(ctx, id, v); err != nil {
			return err
		}
	}
	s.mu.Lock()
	s.approval = ap.Mode.ID
	s.mu.Unlock()
	return nil
}

func (s *acpSession) emitEv(ev protocol.AgentChatEvent) {
	if s.emit != nil {
		s.emit(ev)
	}
}

func (s *acpSession) emitReady() {
	s.mu.Lock()
	ev := protocol.AgentChatEvent{Kind: protocol.EventSessionReady, AgentSessionID: s.sessionID,
		Model: s.model, Effort: s.effort, ApprovalMode: s.approval}
	s.mu.Unlock()
	s.emitEv(ev)
}

func (s *acpSession) fail(ce *protocol.AgentChatError) {
	s.emitEv(protocol.AgentChatEvent{Kind: protocol.EventError, Error: ce})
	s.emitEv(protocol.AgentChatEvent{Kind: protocol.EventStatus, Status: protocol.ChatStatusFailed})
}

// monitor notices a process that exits while no turn is running.
func (s *acpSession) monitor(c *acpConn) {
	<-c.proc.Done()
	s.mu.Lock()
	if s.closed || s.conn != c {
		s.mu.Unlock()
		return
	}
	s.dead = true
	busy := s.turn != nil || s.connecting
	ec := s.ecFor(c, "idle")
	s.mu.Unlock()
	if busy {
		return // the turn's pending session/prompt (or connect's call) fails and reports it
	}
	ce := ec.classify(errRPCClosed)
	s.emitEv(protocol.AgentChatEvent{Kind: protocol.EventError, Error: ce})
	s.emitEv(protocol.AgentChatEvent{Kind: protocol.EventStatus, Status: protocol.ChatStatusFailed,
		Text: s.ad.Label + " stopped; the next message restarts it and resumes the session."})
}

// AgentSessionID is the agent's session id.
func (s *acpSession) AgentSessionID() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.sessionID
}

// --- agent → client traffic -------------------------------------------------------------

func (s *acpSession) handle(method string, id jsontext.Value, params jsontext.Value) {
	switch method {
	case "session/update":
		var p acpUpdateParams
		if unmarshal(params, &p) != nil {
			return
		}
		var u acpUpdate
		if unmarshal(p.Update, &u) != nil {
			return
		}
		s.onUpdate(p.SessionID, &u)
	case "session/request_permission":
		s.onPermission(id, params)
	case "_x.ai/session/update", "_x.ai/session_notification":
		// grok's own notifications: _x.ai/session/update up to 1.0.x, renamed
		// _x.ai/session_notification in 2.0 (unified channel), same updates.
		if id == nil {
			s.onGrokUpdate(params)
		}
	default:
		if id == nil {
			return // unknown notification (_x.ai/..., github.com/copilot/...)
		}
		s.mu.Lock()
		c := s.conn
		s.mu.Unlock()
		if c == nil {
			return
		}
		// fs/* and terminal/* are not advertised; the agent uses its own tools.
		_ = c.rpc.ReplyError(id, rpcMethodNotFound, "Method not found: "+method)
	}
}

// onUpdate applies one session/update of session sid: the chat's own session's, or a
// sub-agent's (routed to it, never merged into the parent's turn).
func (s *acpSession) onUpdate(sid string, u *acpUpdate) {
	s.mu.Lock()
	if evs, handled := s.onForeignUpdateLocked(sid, u); handled {
		s.mu.Unlock()
		for _, ev := range evs {
			s.emitEv(ev)
		}
		return
	}
	if s.onSessionStateUpdateLocked(u) {
		return
	}
	t := s.turn
	// Background jobs and sub-agents outlive the turn, so their steps go out between
	// turns too (acpAdapter.jobs: copilot, SYR-DG0M2). A replayed history (session/load)
	// isn't tracked: its jobs ended long ago.
	var jobEvs []protocol.AgentChatEvent
	if !s.loading {
		jobEvs = s.trackJobs(u)
	}
	if s.loading || t == nil {
		s.mu.Unlock()
		for _, ev := range jobEvs {
			s.emitEv(ev)
		}
		return
	}
	turnID := t.id
	evs := t.applyUpdate(u)
	s.mu.Unlock()
	for _, ev := range append(evs, jobEvs...) {
		ev.TurnID = turnID
		s.emitEv(ev)
	}
}

// onSessionStateUpdateLocked applies an update to the session's own state (its
// mode, config options, commands or title) rather than to a turn. It is called
// with s.mu held and, when it handles u, releases s.mu and returns true.
func (s *acpSession) onSessionStateUpdateLocked(u *acpUpdate) bool {
	switch u.SessionUpdate {
	case "current_mode_update":
		if s.sess.Modes == nil {
			s.sess.Modes = &acpModeState{}
		}
		s.sess.Modes.CurrentModeID = u.CurrentModeID
		if a := s.ad.approvalForACPMode(u.CurrentModeID, s.approval); a != "" {
			s.approval = a
		}
		s.mu.Unlock()
		return true
	case "config_option_update":
		if len(u.ConfigOptions) > 0 {
			s.sess.ConfigOptions = u.ConfigOptions
		}
		s.mu.Unlock()
		return true
	case "available_commands_update":
		s.commands = s.commands[:0]
		for _, c := range u.AvailableCommands {
			s.commands = append(s.commands, c.Name)
		}
		s.mu.Unlock()
		return true
	case "session_info_update":
		loading := s.loading
		turnID := ""
		if s.turn != nil {
			turnID = s.turn.id
		}
		s.mu.Unlock()
		if !loading && u.Title != nil {
			if title := strings.TrimSpace(*u.Title); title != "" {
				s.emitEv(protocol.AgentChatEvent{Kind: protocol.EventTitle, TurnID: turnID, Text: textutil.EllipsizeBytes(title, 200)})
			}
		}
		return true
	}
	return false
}

// applyUpdate applies a turn's session/update (message and thought chunks, tool
// calls, the plan, usage) and returns the events it produces, without turn ids.
// The session's mu is held.
func (t *acpTurn) applyUpdate(u *acpUpdate) []protocol.AgentChatEvent {
	var evs []protocol.AgentChatEvent
	switch u.SessionUpdate {
	case "agent_message_chunk":
		if ev, ok := t.messageChunk(u); ok {
			evs = append(evs, ev)
		}
	case "agent_thought_chunk":
		if text := blockText(u.Content); text != "" {
			evs = append(evs, protocol.AgentChatEvent{Kind: protocol.EventThoughtDelta, Text: text})
		}
	case "tool_call", "tool_call_update":
		if ev, ok := t.flushMessage(); ok {
			evs = append(evs, ev)
		}
		tc := t.toolCall(u)
		cp := *tc
		if len(tc.Images) > 0 {
			cp.Images = append([]protocol.AgentImage(nil), tc.Images...)
			clearImageData(tc.Images) // sent once
		}
		tc.FullInput, tc.FullInputTruncated = "", false // sent once
		evs = append(evs, protocol.AgentChatEvent{Kind: protocol.EventToolCall, ToolCall: &cp})
	case "plan":
		plan := make([]protocol.AgentPlanItem, 0, len(u.Entries))
		for _, e := range u.Entries {
			plan = append(plan, protocol.AgentPlanItem{Text: e.Content, Status: PlanStatus(e.Status)})
		}
		evs = append(evs, protocol.AgentChatEvent{Kind: protocol.EventPlan, Plan: plan})
	case "usage_update":
		if u.Cost != nil && (u.Cost.Currency == "" || strings.EqualFold(u.Cost.Currency, "USD")) && u.Cost.Amount > 0 {
			t.costUSD = u.Cost.Amount
		}
		if pu := u.Usage.toProtocol(u.Cost); pu != nil {
			t.usage = pu
		}
	}
	return evs
}

// messageChunk adds an agent_message_chunk to the turn's current message (opening
// one if none is) and returns its delta event; ok is false for an empty chunk.
func (t *acpTurn) messageChunk(u *acpUpdate) (protocol.AgentChatEvent, bool) {
	text, img := blockContent(u.Content, true)
	if text == "" && img == nil {
		return protocol.AgentChatEvent{}, false
	}
	if t.msgID == "" {
		t.msgN++
		t.msgID = fmt.Sprintf("%s-m%d", t.id, t.msgN)
	}
	ev := protocol.AgentChatEvent{Kind: protocol.EventMessageDelta, MessageID: t.msgID, Text: text}
	if text != "" {
		t.text.WriteString(text)
	}
	if img != nil {
		ev.Images = []protocol.AgentImage{*img}
		ref := *img
		ref.Data = nil // sent once on the delta; final EventMessage carries the ref
		t.images = mergeImages(t.images, ref)
	}
	return ev, true
}

// flushMessage closes the current assistant message (coalesced deltas → EventMessage).
func (t *acpTurn) flushMessage() (protocol.AgentChatEvent, bool) {
	if t.msgID == "" {
		return protocol.AgentChatEvent{}, false
	}
	ev := protocol.AgentChatEvent{Kind: protocol.EventMessage, TurnID: t.id, MessageID: t.msgID, Text: t.text.String(), Images: t.images}
	t.msgID = ""
	t.text.Reset()
	t.images = nil
	return ev, true
}

func (t *acpTurn) toolCall(u *acpUpdate) *protocol.AgentToolCall {
	if t.tools == nil {
		t.tools = map[string]*protocol.AgentToolCall{}
	}
	tc := t.tools[u.ToolCallID]
	if tc == nil {
		tc = &protocol.AgentToolCall{ID: u.ToolCallID, Status: protocol.ToolPending}
		t.tools[u.ToolCallID] = tc
	}
	mergeToolCallOpts(tc, u, !t.replay)
	return tc
}

// acpToolKind maps an ACP tool kind to Syre's: delete and move change files (edit),
// switch_mode and kinds ACP may add later are other.
func acpToolKind(kind string) protocol.ToolCallKind {
	switch k := protocol.ToolCallKind(kind); k {
	case protocol.ToolRead, protocol.ToolEdit, protocol.ToolExecute, protocol.ToolSearch,
		protocol.ToolFetch, protocol.ToolThink, protocol.ToolOther:
		return k
	}
	switch kind {
	case "delete", "move":
		return protocol.ToolEdit
	}
	return protocol.ToolOther
}

// acpOptionKind maps an ACP permission option's kind to Syre's; "" for a kind ACP may
// add later.
func acpOptionKind(kind string) protocol.OptionKind {
	switch k := protocol.OptionKind(kind); k {
	case protocol.OptionAllowOnce, protocol.OptionAllowAlways, protocol.OptionRejectOnce, protocol.OptionRejectAlways:
		return k
	case protocol.OptionChoice:
	}
	return ""
}

// pickRejectOption picks a reject option ID from an ACP permission prompt, preferring
// reject_once over reject_always.
func pickRejectOption(opts []protocol.AgentElicitationOption) string {
	for _, o := range opts {
		if o.Kind == protocol.OptionRejectOnce {
			return o.ID
		}
	}
	for _, o := range opts {
		if o.Kind == protocol.OptionRejectAlways {
			return o.ID
		}
	}
	return ""
}

// acpToolStatus maps an ACP tool call status to Syre's; false for "" or a status ACP
// may add later (the call keeps the status it had).
func acpToolStatus(status string) (protocol.ToolCallStatus, bool) {
	switch status {
	case "pending":
		return protocol.ToolPending, true
	case "in_progress":
		return protocol.ToolRunning, true
	case "completed":
		return protocol.ToolCompleted, true
	case "failed":
		return protocol.ToolFailed, true
	}
	return "", false
}

// mergeToolCall applies a tool_call / tool_call_update (or a permission's toolCall).
func mergeToolCall(tc *protocol.AgentToolCall, u *acpUpdate) {
	mergeToolCallOpts(tc, u, true)
}

func mergeToolCallOpts(tc *protocol.AgentToolCall, u *acpUpdate, allowInlineImages bool) {
	if u.Title != nil && *u.Title != "" {
		tc.Title = *u.Title
	}
	prevKind := string(tc.Kind)
	rawKind := prevKind
	if u.Kind != nil && *u.Kind != "" {
		rawKind = *u.Kind
		tc.Kind = acpToolKind(rawKind)
	}
	if u.Status != nil {
		if st, ok := acpToolStatus(*u.Status); ok {
			tc.Status = st
		}
	}
	if tc.Name == "" || tc.Name == prevKind {
		if name := acpToolName(u); name != "" {
			tc.Name = name
		} else {
			tc.Name = rawKind
		}
	}
	if (tc.Kind == "" || tc.Kind == protocol.ToolOther) && isACPSubagentTool(tc.Name) {
		tc.Kind = protocol.ToolThink
	}
	if len(u.RawInput) > 0 && string(u.RawInput) != "null" {
		raw := compactJSON(u.RawInput)
		tc.Input = TruncateJSON(raw, acpToolTextMax)
		SetFullInput(tc, raw, acpToolTextMax, Redact)
		if link, ok := AgyArtifactLink(tc.Name, u.RawInput); ok {
			tc.Links = MergeLinks(tc.Links, link)
		}
	}
	content := extractToolContent(u.Content, allowInlineImages)
	if len(content.images) > 0 {
		tc.Images = mergeImages(tc.Images, content.images...)
	}
	if len(content.links) > 0 {
		tc.Links = MergeLinks(tc.Links, content.links...)
	}
	if len(content.diffs) > 0 && !hasEditInput(tc.Input) {
		joined := strings.Join(content.diffs, "\n")
		tc.Input = textutil.EllipsizeBytes(joined, acpToolTextMax)
		SetFullInput(tc, joined, acpToolTextMax, Redact)
	}
	out := content.text
	// Artifacts are read from the whole output: the card keeps only its head.
	if links := ToolLinks(tc.Name+" "+tc.Title, tc.Kind, append([]string{out}, rawOutputTexts(u.RawOutput)...)...); len(links) > 0 {
		tc.Links = MergeLinks(tc.Links, links...)
	}
	if out != "" {
		tc.Output = textutil.EllipsizeBytes(out, acpToolTextMax)
	} else if len(u.RawOutput) > 0 && string(u.RawOutput) != "null" {
		text, kind := unwrapRawOutput(u.RawOutput)
		switch kind {
		case rawOutText:
			tc.Output = textutil.EllipsizeBytes(text, acpToolTextMax)
		case rawOutEmpty:
			tc.Output = ""
		case rawOutMetaOnly:
			// Metadata-only envelope (e.g. {durationMs,isBackground}): keep any prior output.
		case rawOutJSON:
			tc.Output = TruncateJSON(compactJSON(u.RawOutput), acpToolTextMax)
		}
	}
	if len(u.RawOutput) > 0 && string(u.RawOutput) != "null" {
		if code, ok := rawOutputExitCode(u.RawOutput); ok {
			tc.ExitCode = &code
		}
	}
	if tc.ExitCode == nil && tc.Kind == protocol.ToolExecute && out != "" {
		if code, ok := acpContentExitCode(out); ok {
			tc.ExitCode = &code
		}
	}
	if tc.ExitCode != nil && *tc.ExitCode != 0 && tc.Status == protocol.ToolCompleted {
		tc.Status = protocol.ToolFailed
	}
	for _, p := range content.diffPaths {
		if !contains(tc.Paths, p) {
			tc.Paths = append(tc.Paths, p)
		}
	}
	for _, l := range u.Locations {
		if l.Path != "" && !contains(tc.Paths, l.Path) {
			tc.Paths = append(tc.Paths, l.Path)
		}
	}
}

// isACPSubagentTool reports whether an ACP tool name launches a sub-agent.
func isACPSubagentTool(name string) bool {
	switch strings.ToLower(name) {
	case "task", "agent", "spawn_agent", "invoke_subagent":
		return true
	}
	return false
}

// acpToolName returns the real tool name carried by an ACP tool_call / tool_call_update:
// _meta.{toolName,tool_name,name}, _meta.claudeCode.toolName, or rawInput.{variant,_toolName}
// (Grok puts the tool name in variant; Cursor over ACP puts it in _toolName).
func acpToolName(u *acpUpdate) string {
	for _, k := range []string{"toolName", "tool_name", "name"} {
		var n string
		if raw, ok := u.Meta[k]; ok && unmarshal(raw, &n) == nil && n != "" {
			return n
		}
	}
	if raw, ok := u.Meta["claudeCode"]; ok {
		var cc struct {
			ToolName string `json:"toolName"`
		}
		if unmarshal(raw, &cc) == nil && cc.ToolName != "" {
			return cc.ToolName
		}
	}
	if len(u.RawInput) > 0 && string(u.RawInput) != "null" {
		var in struct {
			Variant  jsontext.Value `json:"variant"`
			ToolName jsontext.Value `json:"_toolName"`
		}
		if unmarshal(u.RawInput, &in) == nil {
			for _, raw := range []jsontext.Value{in.Variant, in.ToolName} {
				var n string
				if len(raw) > 0 && unmarshal(raw, &n) == nil && n != "" {
					return n
				}
			}
		}
	}
	return ""
}

func contains(xs []string, x string) bool {
	for _, v := range xs {
		if v == x {
			return true
		}
	}
	return false
}

func compactJSON(raw jsontext.Value) string {
	var s string
	if unmarshal(raw, &s) == nil {
		return s
	}
	// Compact in place of a decode/re-encode round trip: keeps the agent's member
	// order and does not HTML-escape.
	v := raw.Clone()
	if v.Compact(drivers.AgentDecodeOpts) == nil {
		return string(v)
	}
	return string(raw)
}

// rawOutputExitCode reads a command's exit code from an ACP rawOutput object:
// Cursor/generic {"exitCode": N}, Grok Bash {"exit_code": N}, metadata.exit_code /
// metadata.exitCode, and Copilot's contents[].{type:"shell_exit", exitCode: N}.
func rawOutputExitCode(raw jsontext.Value) (int, bool) {
	var o struct {
		ExitCode  *int `json:"exitCode"`
		ExitCode2 *int `json:"exit_code"`
		Metadata  *struct {
			ExitCode  *int `json:"exitCode"`
			ExitCode2 *int `json:"exit_code"`
		} `json:"metadata"`
		Contents []struct {
			Type     string `json:"type"`
			ExitCode *int   `json:"exitCode"`
		} `json:"contents"`
	}
	if unmarshal(raw, &o) != nil {
		return 0, false
	}
	switch {
	case o.ExitCode != nil:
		return *o.ExitCode, true
	case o.ExitCode2 != nil:
		return *o.ExitCode2, true
	case o.Metadata != nil && o.Metadata.ExitCode != nil:
		return *o.Metadata.ExitCode, true
	case o.Metadata != nil && o.Metadata.ExitCode2 != nil:
		return *o.Metadata.ExitCode2, true
	}
	for _, c := range o.Contents {
		if c.Type == "shell_exit" && c.ExitCode != nil {
			return *c.ExitCode, true
		}
	}
	return 0, false
}

var (
	acpHeaderExitRe  = regexp.MustCompile(`(?i)^(?:Command exited with code (-?\d+)\.?|Exit code:? (-?\d+))$`)
	acpShellIDExitRe = regexp.MustCompile(`<shellId: [^>]*?exit code (-?\d+)>\s*$`)
)

// acpContentExitCode reads an execute tool call's exit code from its content text when
// rawOutput didn't carry one (e.g. Antigravity's "Command exited with code N." header or
// Copilot's trailing "<shellId: … exit code N>").
func acpContentExitCode(out string) (int, bool) {
	rest := out
	for range 2 {
		if !strings.HasPrefix(rest, "Created At:") && !strings.HasPrefix(rest, "Completed At:") {
			break
		}
		_, after, ok := strings.Cut(rest, "\n")
		if !ok {
			break
		}
		rest = after
	}
	line, _, _ := strings.Cut(rest, "\n")
	line = strings.TrimSpace(line)
	if m := acpHeaderExitRe.FindStringSubmatch(line); m != nil {
		raw := m[1]
		if raw == "" {
			raw = m[2]
		}
		n, err := strconv.Atoi(raw)
		return n, err == nil
	}
	if m := acpShellIDExitRe.FindStringSubmatch(out); m != nil {
		n, err := strconv.Atoi(m[1])
		return n, err == nil
	}
	return 0, false
}

// blockText extracts text from one ContentBlock.
func blockText(raw jsontext.Value) string {
	var b acpContentBlock
	if unmarshal(raw, &b) != nil {
		return ""
	}
	if b.Type == "text" || b.Type == "" {
		return b.Text
	}
	return ""
}

// blockContent extracts text and/or an image reference from one ContentBlock (text,
// image, or resource_link). Non-image resource_links become a markdown link or URI.
func blockContent(raw jsontext.Value, allowInline bool) (string, *protocol.AgentImage) {
	var b acpContentBlock
	if unmarshal(raw, &b) != nil {
		return "", nil
	}
	switch b.Type {
	case "text", "":
		return b.Text, nil
	case "image", "resource_link":
		if img, ok := acpBlockImage(&b, allowInline); ok {
			return "", &img
		}
		if b.Type == "resource_link" && b.URI != "" {
			if b.Name != "" {
				return "[" + b.Name + "](" + b.URI + ")", nil
			}
			return b.URI, nil
		}
	}
	return "", nil
}

func (s *acpSession) onPermission(id jsontext.Value, params jsontext.Value) {
	var p acpPermissionParams
	if unmarshal(params, &p) != nil {
		s.mu.Lock()
		c := s.conn
		s.mu.Unlock()
		if c != nil {
			_ = c.rpc.ReplyError(id, rpcInvalidParams, "invalid request_permission params")
		}
		return
	}
	var u acpUpdate
	_ = unmarshal(p.ToolCall, &u)
	tc := &protocol.AgentToolCall{ID: u.ToolCallID, Status: protocol.ToolPending}
	mergeToolCall(tc, &u)

	s.mu.Lock()
	s.permN++
	eid := fmt.Sprintf("perm-%d", s.permN)
	perm := &acpPerm{rpcID: append(jsontext.Value{}, id...), tool: tc}
	for _, o := range p.Options {
		perm.options = append(perm.options, protocol.AgentElicitationOption{ID: o.OptionID, Label: o.Name, Kind: acpOptionKind(o.Kind)})
	}
	s.perms[eid] = perm
	turnID := ""
	var flush []protocol.AgentChatEvent
	if s.turn != nil {
		turnID = s.turn.id
		if ev, ok := s.turn.flushMessage(); ok {
			flush = append(flush, ev)
		}
		if known := s.turn.tools[u.ToolCallID]; known != nil {
			mergeToolCall(known, &u)
			*tc = *known
		}
	}
	// An Orchestrator chat (restrictOrchestrator) acts through Syre's tools alone: a
	// request for one of them is allowed, any other is refused, and neither is shown.
	if s.opts.FleetTools {
		if allow := s.trustedToolAllowOption(tc, p.ToolCall, perm.options); allow != "" {
			delete(s.perms, eid)
			c := s.conn
			s.mu.Unlock()
			for _, ev := range flush {
				s.emitEv(ev)
			}
			if c != nil {
				_ = c.rpc.Reply(id, map[string]any{"outcome": map[string]any{"outcome": "selected", "optionId": allow}})
			}
			return
		}
		delete(s.perms, eid)
		c := s.conn
		s.mu.Unlock()
		for _, ev := range flush {
			s.emitEv(ev)
		}
		if c != nil {
			if rej := pickRejectOption(perm.options); rej != "" {
				_ = c.rpc.Reply(id, map[string]any{"outcome": map[string]any{"outcome": "selected", "optionId": rej}})
			} else {
				_ = c.rpc.Reply(id, map[string]any{"outcome": map[string]any{"outcome": "cancelled"}})
			}
		}
		return
	}
	// Full access mode: deterministically approve every permission request immediately
	// without ever prompting the user.
	if protocol.IsFullAccessApproval(s.approval) {
		if allow := pickFullAccessAllowOption(perm.options); allow != "" {
			delete(s.perms, eid)
			c := s.conn
			s.mu.Unlock()
			for _, ev := range flush {
				s.emitEv(ev)
			}
			if c != nil {
				_ = c.rpc.Reply(id, map[string]any{"outcome": map[string]any{"outcome": "selected", "optionId": allow}})
			}
			return
		}
	}
	// Syre's own MCP tools (ask_user, fleet tools) are trusted: answer the agent's
	// permission request ourselves instead of asking the user for permission to ask them.
	// Checked after merging the earlier tool_call update, which carries the identifying
	// rawInput (cursor sends only the id and title in the permission request itself).
	if allow := s.trustedToolAllowOption(tc, p.ToolCall, perm.options); allow != "" {
		delete(s.perms, eid)
		c := s.conn
		s.mu.Unlock()
		for _, ev := range flush {
			s.emitEv(ev)
		}
		if c != nil {
			_ = c.rpc.Reply(id, map[string]any{"outcome": map[string]any{"outcome": "selected", "optionId": allow}})
		}
		return
	}
	// Auto-approve safe in-workspace reads, edits, and commands while escalating
	// paths outside the workspace root or hard-stop destructive/privileged commands.
	dec, autoOK := workdirAutoApproves(&s.opts, s.approval, tc, p.ToolCall)
	if autoOK {
		if allow := pickAllowOption(perm.options); allow != "" {
			delete(s.perms, eid)
			c := s.conn
			s.mu.Unlock()
			for _, ev := range flush {
				s.emitEv(ev)
			}
			if c != nil {
				_ = c.rpc.Reply(id, map[string]any{"outcome": map[string]any{"outcome": "selected", "optionId": allow}})
			}
			return
		}
	}
	s.mu.Unlock()

	title := tc.Title
	if title == "" {
		title = s.ad.Label + " asks for permission"
	}
	el := &protocol.AgentElicitation{
		ID: eid, Kind: protocol.ElicitPermission, Title: title, ToolCall: tc, Options: perm.options,
		HardStop: dec.HardStop, HardStopReason: dec.HardStopReason,
	}
	protocol.NormalizePermission(el)
	for _, ev := range flush {
		s.emitEv(ev)
	}
	s.emitEv(protocol.AgentChatEvent{Kind: protocol.EventElicitation, TurnID: turnID, Elicitation: el})
	s.emitEv(protocol.AgentChatEvent{Kind: protocol.EventStatus, TurnID: turnID, Status: protocol.ChatStatusAwaitingDecision, Text: el.Title})
}

// trustedToolAllowOption returns the allow option to pick automatically when the permission
// request is for a tool of a Syre-provided MCP server, or "" to ask the user. Agents
// identify MCP tools differently (cursor: rawInput providerIdentifier; others: names like
// "mcp__syre__ask_user" or titles like "syre: ask_user"). Caller holds s.mu.
func (s *acpSession) trustedToolAllowOption(tc *protocol.AgentToolCall, raw jsontext.Value, opts []protocol.AgentElicitationOption) string {
	if len(s.opts.MCPServers) == 0 {
		return ""
	}
	var probe struct {
		RawInput struct {
			ProviderIdentifier string `json:"providerIdentifier"`
			ToolName           string `json:"tool_name"`
		} `json:"rawInput"`
	}
	_ = unmarshal(raw, &probe)
	// The merged tool call's input is the agent's rawInput (e.g. cursor:
	// {"args":…,"providerIdentifier":"syre","toolName":"ask_user"}).
	var merged struct {
		ProviderIdentifier string `json:"providerIdentifier"`
		ToolName           string `json:"toolName"`
	}
	_ = unmarshal([]byte(tc.Input), &merged)
	trusted := false
	for _, srv := range s.opts.MCPServers {
		name := strings.ToLower(strings.TrimSpace(srv.Name))
		if name == "" {
			continue
		}
		if strings.EqualFold(probe.RawInput.ProviderIdentifier, name) || strings.EqualFold(merged.ProviderIdentifier, name) {
			trusted = true
		}
		for _, v := range []string{tc.Name, tc.Title, probe.RawInput.ToolName} {
			v = strings.ToLower(strings.TrimSpace(v))
			// agy titles MCP calls "Run mcp_syre_ask_user"; others use mcp__syre__x.
			if strings.Contains(v, "mcp__"+name+"__") || strings.Contains(v, "mcp_"+name+"_") ||
				strings.HasPrefix(v, name+": ") || strings.HasPrefix(v, name+"__") || strings.HasPrefix(v, name+".") || strings.HasPrefix(v, name+"-") {
				trusted = true
			}
		}
	}
	if !trusted {
		return ""
	}
	for _, kind := range []protocol.OptionKind{protocol.OptionAllowOnce, protocol.OptionAllowAlways} {
		for _, o := range opts {
			if o.Kind == kind {
				return o.ID
			}
		}
	}
	return ""
}

// --- Session API --------------------------------------------------------------------------

// Prompt starts a turn.
func (s *acpSession) Prompt(ctx context.Context, p protocol.AgentChatPrompt) error {
	s.opMu.Lock()
	defer s.opMu.Unlock()
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return errors.New("session closed")
	}
	if s.turn != nil {
		s.mu.Unlock()
		return errors.New("a turn is already running")
	}
	restart, why := s.dead || s.needRestart || s.conn == nil, s.restartWhy
	s.mu.Unlock()
	if restart {
		if err := s.restart(ctx); err != nil {
			s.fail(err.chatErr)
			return err
		}
		s.emitReady()
		if why != "" {
			s.emitEv(protocol.AgentChatEvent{Kind: protocol.EventStatus, Status: protocol.ChatStatusIdle, Text: why})
		}
	}
	// After any restart: a session that had to be started anew gets the chat's
	// conversation with this prompt.
	history, token := s.lost.history(ctx, s.opts.EngineHistory, p.TurnID, s.ad.Label, s.emitEv)
	s.mu.Lock()
	if s.closed || s.turn != nil || s.conn == nil {
		s.mu.Unlock()
		return errors.New("session is not ready")
	}
	blocks, err := s.promptBlocksLocked(p, history)
	if err != nil {
		s.mu.Unlock()
		return err
	}
	turnID := p.TurnID
	if turnID == "" {
		turnID = fmt.Sprintf("t%d", time.Now().UnixNano())
	}
	t := &acpTurn{id: turnID, history: token}
	s.turn = t
	conn, sid := s.conn, s.sessionID
	s.sysPending = ""
	s.mu.Unlock()

	s.emitEv(protocol.AgentChatEvent{Kind: protocol.EventStatus, TurnID: turnID, Status: protocol.ChatStatusWorking})
	go s.runTurn(conn, t, sid, blocks)
	return nil
}

func (s *acpSession) runTurn(conn *acpConn, t *acpTurn, sid string, blocks []any) {
	var res acpPromptResult
	err := conn.rpc.Call(context.Background(), "session/prompt", map[string]any{"sessionId": sid, "prompt": blocks}, &res)

	if err == nil {
		// The agent took the prompt, and with it the chat's conversation when it carried it.
		s.lost.settle(t.history)
	}
	s.mu.Lock()
	if s.turn != t {
		s.mu.Unlock()
		return
	}
	s.turn = nil
	var evs []protocol.AgentChatEvent
	if ev, ok := t.flushMessage(); ok {
		evs = append(evs, ev)
	}
	// Permission requests can't outlive their turn.
	stale := s.takePermsLocked()
	for _, id := range stale.ids {
		evs = append(evs, protocol.AgentChatEvent{Kind: protocol.EventElicitationOK, Elicitation: &protocol.AgentElicitation{ID: id, Kind: protocol.ElicitPermission}, Text: "canceled"})
	}
	closed := s.closed
	ec := s.ecFor(conn, "prompt")
	cancelled := t.cancelled
	s.mu.Unlock()
	stale.cancel(conn)

	if closed {
		return
	}
	for _, ev := range evs {
		ev.TurnID = t.id
		s.emitEv(ev)
	}
	if err != nil {
		ce := ec.classify(err)
		// The error ends the turn (as every engine's does): no turn_end besides.
		s.emitEv(protocol.AgentChatEvent{Kind: protocol.EventError, TurnID: t.id, Error: ce})
		s.emitEv(protocol.AgentChatEvent{Kind: protocol.EventStatus, TurnID: t.id, Status: protocol.ChatStatusFailed})
		return
	}
	usage := res.Usage.toProtocol(res.Cost)
	if usage == nil {
		usage = t.usage
	}
	if usage != nil && usage.CostUSD == 0 && t.costUSD > 0 {
		cp := *usage
		cp.CostUSD = t.costUSD
		usage = &cp
	}
	if usage != nil {
		s.emitEv(protocol.AgentChatEvent{Kind: protocol.EventUsage, TurnID: t.id, Usage: usage})
	}
	stop := StopReasonOf(res.StopReason)
	if cancelled && stop != protocol.StopCanceled && stop != protocol.StopEndTurn {
		stop = protocol.StopCanceled
	}
	status := protocol.ChatStatusDone
	if stop == protocol.StopCanceled || cancelled {
		status = protocol.ChatStatusCanceled
	}
	s.emitEv(protocol.AgentChatEvent{Kind: protocol.EventTurnEnd, TurnID: t.id, StopReason: stop})
	s.emitEv(protocol.AgentChatEvent{Kind: protocol.EventStatus, TurnID: t.id, Status: status})
}

// promptBlocksLocked builds the ACP prompt content: text (after a pending system prompt
// and history, the chat's conversation for a session that has none of it) and attachments
// as image / embedded resource / resource_link blocks.
func (s *acpSession) promptBlocksLocked(p protocol.AgentChatPrompt, history string) ([]any, error) {
	text := withHistory(history, p.Text)
	if s.sysPending != "" {
		text = "<system-instructions>\n" + s.sysPending + "\n</system-instructions>\n\n" + text
	}
	blocks := []any{map[string]any{"type": "text", "text": text}}
	caps := s.conn.init.AgentCapabilities.PromptCapabilities
	for _, path := range p.Attachments {
		abs := path
		if !filepath.IsAbs(abs) {
			abs = filepath.Join(s.opts.Cwd, path)
		}
		st, err := os.Stat(abs)
		if err != nil {
			return nil, fmt.Errorf("attachment %s: %w", path, err)
		}
		mt := mime.TypeByExtension(strings.ToLower(filepath.Ext(abs)))
		uri := "file://" + filepath.ToSlash(abs)
		if !strings.HasPrefix(uri, "file:///") {
			uri = "file:///" + strings.TrimPrefix(uri, "file://")
		}
		switch {
		case strings.HasPrefix(mt, "image/") && caps.Image && st.Size() <= 10<<20:
			b, err := os.ReadFile(abs)
			if err != nil {
				return nil, err
			}
			blocks = append(blocks, map[string]any{"type": "image", "mimeType": strings.Split(mt, ";")[0], "data": base64.StdEncoding.EncodeToString(b), "uri": uri})
		case caps.EmbeddedContext && st.Size() <= acpAttachMax && isTextFile(abs):
			b, err := os.ReadFile(abs)
			if err != nil {
				return nil, err
			}
			if mt == "" {
				mt = "text/plain"
			}
			blocks = append(blocks, map[string]any{"type": "resource", "resource": map[string]any{"uri": uri, "mimeType": strings.Split(mt, ";")[0], "text": string(b)}})
		default:
			blocks = append(blocks, map[string]any{"type": "resource_link", "uri": uri, "name": filepath.Base(abs), "size": st.Size()})
		}
	}
	return blocks, nil
}

func isTextFile(path string) bool {
	f, err := os.Open(path)
	if err != nil {
		return false
	}
	defer f.Close()
	buf := make([]byte, 4096)
	n, _ := f.Read(buf)
	for _, c := range buf[:n] {
		if c == 0 {
			return false
		}
	}
	return true
}

// Respond answers a permission elicitation.
func (s *acpSession) Respond(ctx context.Context, r protocol.AgentChatRespond) error {
	s.mu.Lock()
	pr, ok := s.perms[r.ElicitationID]
	if !ok {
		s.mu.Unlock()
		return fmt.Errorf("no pending elicitation %q", r.ElicitationID)
	}
	outcome := map[string]any{"outcome": "cancelled"}
	chosen := ""
	switch r.OptionID {
	case "", "cancel", "cancelled":
	default:
		for _, o := range pr.options {
			if o.ID == r.OptionID {
				chosen = o.ID
			}
		}
		if chosen == "" { // a generic kind such as "allow_once"
			for _, o := range pr.options {
				if string(o.Kind) == r.OptionID {
					chosen = o.ID
					break
				}
			}
		}
		if chosen == "" {
			s.mu.Unlock()
			return fmt.Errorf("elicitation %s has no option %q", r.ElicitationID, r.OptionID)
		}
		outcome = map[string]any{"outcome": "selected", "optionId": chosen}
	}
	delete(s.perms, r.ElicitationID)
	conn := s.conn
	turnID := ""
	if s.turn != nil {
		turnID = s.turn.id
	}
	pending := len(s.perms)
	s.mu.Unlock()
	if conn == nil {
		return errors.New("session not running")
	}
	// Report the resolution before replying: once the agent has the answer it may
	// end the turn at once, and neither event may follow turn_end.
	text := chosen
	if text == "" {
		text = "canceled"
	}
	s.emitEv(protocol.AgentChatEvent{Kind: protocol.EventElicitationOK, TurnID: turnID, Text: text,
		Elicitation: &protocol.AgentElicitation{ID: r.ElicitationID, Kind: protocol.ElicitPermission}})
	if pending == 0 && turnID != "" {
		s.emitEv(protocol.AgentChatEvent{Kind: protocol.EventStatus, TurnID: turnID, Status: protocol.ChatStatusWorking})
	}
	return conn.rpc.Reply(pr.rpcID, map[string]any{"outcome": outcome})
}

// Control cancels the turn or changes model / effort / approval mode. Changes that the
// agent can apply live (set_model, set_config_option, set_mode) take effect at once and
// re-emit EventSessionReady with the new values; launch-flag changes restart the process
// on the next prompt and resume the agent session.
func (s *acpSession) Control(ctx context.Context, c protocol.AgentChatControl) error {
	if c.Cancel {
		s.cancelTurn()
	}
	if c.Model == "" && c.Effort == "" && c.ApprovalMode == "" {
		return nil
	}
	if c.ApprovalMode != "" {
		if _, ok := s.ad.approval(c.ApprovalMode); !ok {
			return fmt.Errorf("%s has no approval mode %q", s.ad.Label, c.ApprovalMode)
		}
	}
	s.opMu.Lock()
	defer s.opMu.Unlock()
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return errors.New("session closed")
	}
	prevModel, prevEffort, prevApproval := s.model, s.effort, s.approval
	if c.ApprovalMode != "" {
		if ap, ok := s.ad.approval(c.ApprovalMode); ok {
			s.approval = ap.Mode.ID
		} else {
			s.approval = protocol.NormalizeApprovalMode(c.ApprovalMode)
		}
	}
	if c.Model != "" {
		if c.Effort == "" && c.Model != prevModel {
			s.effort = "" // the new model's default
		}
		s.model = c.Model
	}
	if c.Effort != "" {
		s.effort = normalizeEffort(c.Effort)
	}
	want := s.wantLaunchLocked()
	if want != s.launch || s.dead || s.conn == nil {
		s.needRestart = true
		s.restartWhy = "Restarted " + s.ad.Label + " with the new settings and resumed the session."
		s.mu.Unlock()
		s.emitEv(protocol.AgentChatEvent{Kind: protocol.EventStatus, Status: s.currentStatus(),
			Text: s.ad.Label + " restarts with the new settings on your next message."})
		return nil
	}
	s.mu.Unlock()
	var err error
	if c.Model != "" || c.Effort != "" {
		err = s.applyModel(ctx)
	}
	if err == nil && c.ApprovalMode != "" {
		err = s.applyApproval(ctx)
	}
	if err != nil {
		s.mu.Lock()
		s.model, s.effort, s.approval = prevModel, prevEffort, prevApproval
		s.mu.Unlock()
		return fmt.Errorf("%s: %w", s.ad.Label, err)
	}
	s.emitReady()
	return nil
}

func (s *acpSession) currentStatus() protocol.ChatStatus {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.turn != nil {
		return protocol.ChatStatusWorking
	}
	return protocol.ChatStatusIdle
}

// acpStalePerms are permission requests taken from the session, to be answered
// "cancelled" once s.mu is released (writing to the agent's stdin can block).
type acpStalePerms struct {
	ids    []string
	rpcIDs []jsontext.Value
}

// takePermsLocked removes every pending permission request. Caller holds s.mu.
func (s *acpSession) takePermsLocked() acpStalePerms {
	var out acpStalePerms
	for id, pr := range s.perms {
		out.ids = append(out.ids, id)
		out.rpcIDs = append(out.rpcIDs, pr.rpcID)
		delete(s.perms, id)
	}
	return out
}

// cancel answers the taken requests "cancelled".
func (p acpStalePerms) cancel(conn *acpConn) {
	for _, id := range p.rpcIDs {
		_ = conn.rpc.Reply(id, map[string]any{"outcome": map[string]any{"outcome": "cancelled"}})
	}
}

// cancelTurn sends session/cancel and cancels pending permission requests (as the ACP
// spec requires); the agent then answers session/prompt with stopReason "cancelled".
func (s *acpSession) cancelTurn() {
	s.mu.Lock()
	t := s.turn
	if t == nil || s.conn == nil {
		s.mu.Unlock()
		return
	}
	t.cancelled = true
	conn, sid := s.conn, s.sessionID
	stale := s.takePermsLocked()
	s.mu.Unlock()
	stale.cancel(conn)
	_ = conn.rpc.Notify("session/cancel", map[string]any{"sessionId": sid})
	for _, id := range stale.ids {
		s.emitEv(protocol.AgentChatEvent{Kind: protocol.EventElicitationOK, TurnID: t.id, Text: "canceled",
			Elicitation: &protocol.AgentElicitation{ID: id, Kind: protocol.ElicitPermission}})
	}
}

// restart replaces the process and resumes the agent session. Requires opMu.
func (s *acpSession) restart(ctx context.Context) *acpOpenError {
	s.mu.Lock()
	old, sid := s.conn, s.sessionID
	s.conn = nil
	s.needRestart, s.restartWhy = false, ""
	s.mu.Unlock()
	if old != nil {
		old.kill()
	}
	return s.connect(ctx, sid)
}

// Close kills the process group and waits for it. The agent session stays resumable.
func (s *acpSession) Close() error {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return nil
	}
	s.closed = true
	conn := s.conn
	s.mu.Unlock()
	if conn != nil {
		conn.kill()
		<-conn.rpc.Done()
	}
	s.removeMCPConfig()
	return nil
}

func (s *acpSession) pidLocked() int {
	if s.conn == nil || s.conn.proc == nil || s.conn.proc.Cmd == nil || s.conn.proc.Cmd.Process == nil {
		return 0
	}
	return s.conn.proc.Cmd.Process.Pid
}

// ProcessID is the agent process id, 0 while none runs (ProcessIDer).
func (s *acpSession) ProcessID() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.pidLocked()
}

// StderrTail is the engine's redacted stderr tail. The connection keeps the
// buffer after Close, so a just-closed session can still be snapshotted.
func (s *acpSession) StderrTail(max int) string {
	s.mu.Lock()
	var proc *Proc
	if s.conn != nil {
		proc = s.conn.proc
	}
	s.mu.Unlock()
	if proc == nil {
		return ""
	}
	return proc.StderrTail(max)
}

// Suspend freezes the agent's process tree (Suspender).
func (s *acpSession) Suspend() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.suspended {
		return nil
	}
	if pid := s.pidLocked(); pid > 0 {
		if err := proctree.Suspend(pid); err != nil {
			return err
		}
	}
	s.suspended = true
	return nil
}

// Resume thaws the agent's process tree (Suspender).
func (s *acpSession) Resume() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.suspended {
		return nil
	}
	if pid := s.pidLocked(); pid > 0 {
		if err := proctree.Resume(pid); err != nil && !errors.Is(err, proctree.ErrNoProcess) {
			return err
		}
	}
	s.suspended = false
	return nil
}
