package chat

// piEngine drives Pi (`pi --mode rpc`, verified against Pi 1.8.0) over its native
// bidirectional JSONL RPC protocol on stdin/stdout.
//
// Bare Pi core has no built-in interactive Ask/Auto approval gate: Plan mode enforces
// read-only execution via `--tools read,grep,find,ls`, and Full access uses default tools.
// Syre only advertises those two modes for Pi, and fleet placement filters Pi out whenever
// a chat or task requests Ask or Auto.

import (
	"bytes"
	"cmp"
	"context"
	"encoding/base64"
	"encoding/json/jsontext"
	"errors"
	"fmt"
	"mime"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/scratch"
	"github.com/BryanSant/syre/internal/textutil"
	"github.com/BryanSant/syre/internal/worker/digest"
	"github.com/BryanSant/syre/internal/worker/redact"
)

const (
	piPlanTools    = "read,grep,find,ls"
	piProbeTimeout = 30 * time.Second
	piKillGrace    = 3 * time.Second
)

// piRPCTimeout bounds every Pi RPC call: they run on the chat's op queue, so one Pi
// never answers would hold back everything queued after it, a cancel included (a
// variable so tests can shorten it).
var piRPCTimeout = 30 * time.Second

// piApprovals are the only approval modes Pi genuinely enforces natively.
var piApprovals = []protocol.AgentApprovalMode{
	mode(protocol.ApprovalModePlan, "Plan", "Read-only planning and exploration (--tools read,grep,find,ls).", 1, protocol.ApprovalIconEye),
	mode(protocol.ApprovalModeFullAccess, "Full access", "Runs tools directly without approval prompts.", 4, protocol.ApprovalIconShieldAlert),
}

var piThinkingLevels = []protocol.AgentEffort{
	{ID: "off", Label: "Off", Short: "Off"},
	{ID: "minimal", Label: "Minimal", Short: "Min"},
	{ID: "low", Label: "Low", Short: "Low"},
	{ID: "medium", Label: "Medium", Short: "Med"},
	{ID: "high", Label: "High", Short: "High"},
	{ID: "xhigh", Label: "Extra High", Short: "XHigh"},
	{ID: "max", Label: "Max", Short: "Max"},
}

// NewPiEngine returns the native JSONL-RPC engine for `pi`.
func NewPiEngine() Engine {
	return &piEngine{}
}

type piEngine struct{}

func (e *piEngine) Agent() string { return "pi" }

func (e *piEngine) binary(acct Account) string {
	if acct.Binary != "" {
		return acct.Binary
	}
	return "pi"
}

func (e *piEngine) Probe(ctx context.Context, acct Account) protocol.AgentAccount {
	rep := protocol.AgentAccount{
		ID:              acct.ID,
		Agent:           "pi",
		Label:           cmp.Or(acct.Label, "Pi"),
		Approvals:       append([]protocol.AgentApprovalMode(nil), piApprovals...),
		DefaultApproval: protocol.ApprovalModeFullAccess,
		CheckedAt:       time.Now().UTC(),
		ChatSupported:   true,
	}
	bin := e.binary(acct)
	if ver, _, code, err := RunQuickBoth(ctx, "", bin, append(append([]string{}, acct.ArgsPrefix...), "--version"), acct.Env, 10*time.Second); err == nil && code == 0 {
		rep.Version = strings.TrimSpace(ver)
	}

	pctx, cancel := context.WithTimeout(ctx, piProbeTimeout)
	defer cancel()
	argv := append(append([]string{}, acct.ArgsPrefix...), "--mode", "rpc", "--no-session")
	proc, err := StartProc(ProcSpec{Binary: bin, Args: argv, Env: acct.Env})
	if err != nil {
		rep.Auth = protocol.AgentAuthStatus{State: protocol.AuthUnknown, Detail: err.Error()}
		return rep
	}
	defer proc.Kill(piKillGrace)

	cli := newPiRPCClient(proc, nil, nil)
	defer cli.close()

	var modelsResp struct {
		Models []piModelInfo `json:"models"`
	}
	if err := cli.call(pctx, "get_available_models", nil, &modelsResp); err == nil && len(modelsResp.Models) > 0 {
		rep.ModelsSource = protocol.ModelsDiscovered
		for i, m := range modelsResp.Models {
			id := m.ID
			if m.Provider != "" && !strings.Contains(id, "/") {
				id = m.Provider + "/" + id
			}
			am := protocol.AgentModel{
				ID:            id,
				DisplayName:   cmp.Or(m.Name, id),
				ContextTokens: m.ContextWindow,
				IsDefault:     i == 0,
			}
			if m.Reasoning {
				am.Efforts = append([]protocol.AgentEffort(nil), piThinkingLevels...)
				am.DefaultEffort = "medium"
			}
			rep.Models = append(rep.Models, am)
		}
		if len(rep.Models) > 0 {
			rep.DefaultModel = rep.Models[0].ID
		}
	}

	if len(rep.Models) > 0 || hasBYOKEnv(acct.Env) {
		rep.Auth = protocol.AgentAuthStatus{
			State:  protocol.AuthOK,
			Method: protocol.AuthAPIKey,
		}
	} else {
		rep.Auth = protocol.AgentAuthStatus{
			State:  protocol.AuthLoggedOut,
			Detail: "No models available; run 'pi auth login <provider>' or set a provider API key.",
		}
	}
	return rep
}

type piModelInfo struct {
	ID            string `json:"id"`
	Name          string `json:"name"`
	Provider      string `json:"provider"`
	Reasoning     bool   `json:"reasoning"`
	ContextWindow int64  `json:"contextWindow"`
}

func piApprovalSupported(mode protocol.ApprovalMode) (protocol.ApprovalMode, error) {
	if strings.TrimSpace(string(mode)) == "" {
		return protocol.ApprovalModeFullAccess, nil
	}
	norm, ok := protocol.KnownApprovalMode(string(mode))
	if !ok {
		return "", fmt.Errorf("pi: unknown approval mode %q", mode)
	}
	switch norm {
	case protocol.ApprovalModePlan, protocol.ApprovalModeFullAccess:
		return norm, nil
	case protocol.ApprovalModeAsk, protocol.ApprovalModeAuto:
		return "", fmt.Errorf("pi only supports Plan and Full access approval modes (requested %q)", norm)
	}
	return "", fmt.Errorf("pi: unsupported approval mode %q", mode)
}

func (e *piEngine) Open(ctx context.Context, acct Account, opts protocol.AgentChatOpen, emit Emit) (Session, error) {
	approval, err := piApprovalSupported(opts.ApprovalMode)
	if err != nil {
		return nil, err
	}
	s := &piSession{
		eng:       e,
		acct:      acct,
		opts:      opts,
		emit:      emit,
		approval:  approval,
		model:     strings.TrimSpace(opts.Model),
		effort:    strings.TrimSpace(opts.Effort),
		sessionID: strings.TrimSpace(opts.AgentSessionID),
		pendingUI: map[string]piUIMethod{},
	}
	if err := s.startProcess(ctx); err != nil {
		_ = s.Close() // the MCP extension holds the servers' bearer tokens
		return nil, err
	}
	return s, nil
}

// piSession is one live `pi --mode rpc` subprocess bound to a chat.
type piSession struct {
	eng  *piEngine
	acct Account
	opts protocol.AgentChatOpen
	emit Emit

	mu        sync.Mutex
	proc      *Proc
	cli       *piRPCClient
	approval  protocol.ApprovalMode
	model     string
	effort    string
	sessionID string
	turnID    string
	msgID     string
	turnUsage protocol.AgentTokenUsage
	closed    bool
	mcpFile   string
	// pendingUI holds the extension dialogs waiting for the user, by request id.
	pendingUI map[string]piUIMethod
	// steers are the steers Pi queued in the running turn and has not taken in yet.
	steers []piSteer
}

func (s *piSession) buildArgs(sessionID string) []string {
	args := append([]string{}, s.acct.ArgsPrefix...)
	args = append(args, "--mode", "rpc")
	// An Orchestrator chat (restrictOrchestrator) gets the read-only tools too. Not
	// --no-tools: that takes Syre's own (extension) tools away with the built-in ones.
	if s.opts.FleetTools || s.approval == protocol.ApprovalModePlan {
		args = append(args, "--tools", piPlanTools)
	}
	if s.model != "" {
		args = append(args, "--model", s.model)
	}
	if s.effort != "" {
		args = append(args, "--thinking", s.effort)
	}
	if sessionID != "" {
		args = append(args, "--session-id", sessionID)
	}
	if sp := strings.TrimSpace(s.opts.SystemPrompt); sp != "" {
		args = append(args, "--append-system-prompt", sp)
	}
	if s.opts.SkillPluginDir != "" {
		skillsDir := filepath.Join(s.opts.SkillPluginDir, "skills")
		if info, err := os.Stat(skillsDir); err == nil && info.IsDir() {
			args = append(args, "--skill", skillsDir)
		}
	}
	return args
}

// writeMCPExtension writes, once per session, the Pi extension that registers Syre's MCP
// servers (pi.registerMcpServer, the same config as an mcp.json entry) and returns its
// path for --extension; "" when there are none. Pi reads mcp.json only from its agent
// folder and trusted projects: writing Syre's servers there would change the user's own
// Pi config (or, moving PI_CODING_AGENT_DIR, hide their sign-in), while a registration
// lives only as long as the process.
func (s *piSession) writeMCPExtension() (string, error) {
	if len(s.opts.MCPServers) == 0 {
		return "", nil
	}
	s.mu.Lock()
	dir := s.mcpFile
	s.mu.Unlock()
	if dir == "" {
		d, err := scratch.MkdirTemp("syre-pi-mcp-*")
		if err != nil {
			return "", err
		}
		dir = d
		s.mu.Lock()
		s.mcpFile = dir
		s.mu.Unlock()
	}
	src, err := piMCPExtensionSource(s.opts.MCPServers)
	if err != nil {
		return "", err
	}
	path := filepath.Join(dir, "syre-mcp.ts")
	// 0600: the servers' headers carry their tokens.
	if err := os.WriteFile(path, src, 0o600); err != nil {
		return "", err
	}
	return path, nil
}

// piMCPExtensionSource is the extension module registering servers.
func piMCPExtensionSource(servers []protocol.AgentMCPServer) ([]byte, error) {
	type piMCPServer struct {
		URL      string            `json:"url"`
		Headers  map[string]string `json:"headers,omitempty"`
		Timeout  int               `json:"timeout,omitzero"`
		Exposure string            `json:"exposure,omitempty"`
	}
	byName := map[string]piMCPServer{}
	for _, srv := range servers {
		timeout := srv.ToolTimeoutSeconds
		if timeout <= 0 {
			timeout = 2400
		}
		byName[srv.Name] = piMCPServer{URL: srv.URL, Headers: srv.Headers, Timeout: timeout, Exposure: "direct"}
	}
	raw, err := marshalLine(byName)
	if err != nil {
		return nil, err
	}
	var b bytes.Buffer
	b.WriteString("// Written by Syre for one Pi session: its MCP servers. Removed when the session closes.\n")
	b.WriteString("const servers = ")
	b.Write(raw)
	b.WriteString(";\nexport default function (pi) {\n\tfor (const [name, config] of Object.entries(servers)) pi.registerMcpServer(name, config);\n}\n")
	return b.Bytes(), nil
}

// procSpec is how the session's Pi process is launched; ext is the MCP extension's
// path, "" for none. The guard is every chat engine's: its container, shed priority
// and OOM attribution.
func (s *piSession) procSpec(ext string) ProcSpec {
	args := s.buildArgs(s.sessionID)
	if ext != "" {
		args = append(args, "--extension", ext)
	}
	return ProcSpec{
		Binary: s.eng.binary(s.acct),
		Args:   args,
		Dir:    s.opts.Cwd,
		Env:    s.acct.Env,
		Guard:  chatGuard(s.opts),
	}
}

func (s *piSession) startProcess(ctx context.Context) error {
	ext, err := s.writeMCPExtension()
	if err != nil {
		return err
	}
	proc, err := StartProc(s.procSpec(ext))
	if err != nil {
		return err
	}
	cli := newPiRPCClient(proc, s.handleEvent, s.processExited)

	var state struct {
		SessionID     string      `json:"sessionId"`
		Model         piModelInfo `json:"model"`
		ThinkingLevel string      `json:"thinkingLevel"`
	}
	if err := cli.call(ctx, "get_state", nil, &state); err != nil {
		cli.close()
		proc.Kill(piKillGrace)
		return s.startErr(proc, err)
	}
	// The process is the session's only once it answered: an exit before this is
	// startProcess's error, not a dead session's.
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		cli.close()
		proc.Kill(piKillGrace)
		return errors.New("pi session closed")
	}
	s.proc = proc
	s.cli = cli
	if state.SessionID != "" {
		s.sessionID = state.SessionID
	}
	if s.model == "" && state.Model.ID != "" && state.Model.ID != "unknown" {
		if state.Model.Provider != "" && !strings.Contains(state.Model.ID, "/") {
			s.model = state.Model.Provider + "/" + state.Model.ID
		} else {
			s.model = state.Model.ID
		}
	}
	if s.effort == "" && state.ThinkingLevel != "" {
		s.effort = state.ThinkingLevel
	}
	sid, mdl, eff, ap := s.sessionID, s.model, s.effort, s.approval
	s.mu.Unlock()
	if cli.isClosed() {
		// It exited between answering and being attached: report it as a dead session.
		s.processExited(cli)
	}

	s.emit(protocol.AgentChatEvent{
		Kind:           protocol.EventSessionReady,
		AgentSessionID: sid,
		Model:          mdl,
		Effort:         eff,
		ApprovalMode:   ap,
	})
	return nil
}

func (s *piSession) AgentSessionID() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.sessionID
}

func (s *piSession) Prompt(ctx context.Context, p protocol.AgentChatPrompt) error {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return errors.New("pi session closed")
	}
	if s.cli == nil {
		// The process died (processExited): start it again on the same Pi session.
		s.mu.Unlock()
		if err := s.startProcess(ctx); err != nil {
			return err
		}
		s.mu.Lock()
		if s.closed || s.cli == nil {
			s.mu.Unlock()
			return errors.New("pi session closed")
		}
	}
	if s.turnID != "" {
		s.mu.Unlock()
		return errors.New("pi: turn already running")
	}
	s.turnID = p.TurnID
	s.msgID = p.TurnID + "-msg"
	s.turnUsage = protocol.AgentTokenUsage{}
	cli := s.cli
	s.mu.Unlock()

	imgs, others := piEncodeImages(p.Attachments)
	params := map[string]any{
		"message": withAttachedFiles(p.Text, others),
	}
	if len(imgs) > 0 {
		params["images"] = imgs
	}
	var resp struct {
		Disposition string `json:"disposition"`
	}
	if err := cli.call(ctx, "prompt", params, &resp); err != nil {
		s.mu.Lock()
		s.turnID = ""
		s.mu.Unlock()
		if errors.Is(err, errPiClosed) {
			return err // the process died: processExited reports it
		}
		ce := s.classifyErr(err)
		s.emit(protocol.AgentChatEvent{Kind: protocol.EventError, TurnID: p.TurnID, Error: ce})
		return err
	}
	if resp.Disposition == "handled" {
		s.mu.Lock()
		s.turnID = ""
		s.mu.Unlock()
		s.emit(protocol.AgentChatEvent{
			Kind:       protocol.EventTurnEnd,
			TurnID:     p.TurnID,
			StopReason: protocol.StopEndTurn,
		})
	}
	return nil
}

// Steer delivers a message into the running turn (Steerer) with Pi's native `prompt`
// `streamingBehavior: "steer"` (verified against Pi 1.8.0): Pi answers disposition
// "queued" at once and takes the message in after the running tool calls finish, before
// its next model request, when it emits the message as a user message_start/message_end.
// EventSteerHeard is emitted then (handleEvent). A steer still queued when the run
// settles was never heard.
func (s *piSession) Steer(ctx context.Context, p protocol.AgentChatPrompt) error {
	s.mu.Lock()
	if s.closed || s.cli == nil {
		s.mu.Unlock()
		return errors.New("pi session closed")
	}
	if s.turnID == "" {
		s.mu.Unlock()
		return errors.New("pi: no running turn to steer")
	}
	cli := s.cli
	// Before the call: Pi may take the message in before its response is read.
	s.steers = append(s.steers, piSteer{id: p.SteerID, text: strings.TrimSpace(p.Text)})
	s.mu.Unlock()

	params := map[string]any{
		"message":           p.Text,
		"streamingBehavior": "steer",
	}
	var resp struct {
		Disposition string `json:"disposition"`
	}
	err := cli.call(ctx, "prompt", params, &resp)
	if err == nil && resp.Disposition == "queued" {
		return nil
	}
	s.mu.Lock()
	for i, st := range s.steers {
		if st.id == p.SteerID {
			s.steers = append(s.steers[:i], s.steers[i+1:]...)
			break
		}
	}
	s.mu.Unlock()
	if err != nil {
		return err
	}
	return fmt.Errorf("pi: steer not queued (disposition %q)", resp.Disposition)
}

// piSteer is a steer Pi queued and has not taken in yet.
type piSteer struct{ id, text string }

// steerHeard reports the queued steer a user message taken into the running turn is.
func (s *piSession) steerHeard(tid, text string) {
	text = strings.TrimSpace(text)
	s.mu.Lock()
	id, found := "", false
	for i, st := range s.steers {
		if st.text == text {
			id, found = st.id, true
			s.steers = append(s.steers[:i], s.steers[i+1:]...)
			break
		}
	}
	s.mu.Unlock()
	if found && id != "" {
		s.emit(protocol.AgentChatEvent{Kind: protocol.EventSteerHeard, TurnID: tid, MessageID: id})
	}
}

func (s *piSession) Respond(ctx context.Context, r protocol.AgentChatRespond) error {
	s.mu.Lock()
	cli := s.cli
	method, ok := s.pendingUI[r.ElicitationID]
	delete(s.pendingUI, r.ElicitationID)
	s.mu.Unlock()
	if cli == nil || !ok {
		return nil
	}
	return cli.sendRaw(piUIResponse(r, method))
}

// piUIResponse is the extension_ui_response answering a dialog of method (Pi's
// RpcExtensionUIResponse): confirmed for a confirm, the value for the others, cancelled
// when the user gave nothing.
func piUIResponse(r protocol.AgentChatRespond, method piUIMethod) map[string]any {
	out := map[string]any{"type": "extension_ui_response", "id": r.ElicitationID}
	val := cmp.Or(r.OptionID, r.Text)
	switch method {
	case piUIConfirm:
		switch r.OptionID {
		case piConfirmYes:
			out["confirmed"] = true
		case piConfirmNo:
			out["confirmed"] = false
		default:
			out["cancelled"] = true
		}
		return out
	case piUISelect, piUIInput, piUIEditor:
	case piUINotify, piUISetStatus, piUISetWidget, piUISetTitle, piUISetEditorText:
		// Never pending: they ask nothing.
	}
	if val == "" {
		out["cancelled"] = true
	} else {
		out["value"] = val
	}
	return out
}

func (s *piSession) Control(ctx context.Context, c protocol.AgentChatControl) error {
	s.mu.Lock()
	if s.closed || s.cli == nil {
		s.mu.Unlock()
		return errors.New("pi session closed")
	}
	cli := s.cli
	s.mu.Unlock()

	if c.Cancel {
		// Steers still queued go first: Pi's abort runs queued messages as a run of their
		// own, one no turn of the chat's would own.
		if err := cli.call(ctx, "clear_queue", nil, nil); err != nil {
			return err
		}
		s.mu.Lock()
		s.steers = nil
		s.mu.Unlock()
		return cli.call(ctx, "abort", nil, nil)
	}
	if c.Model != "" {
		prov, id := splitProviderModel(c.Model)
		params := map[string]any{"modelId": id}
		if prov != "" {
			params["provider"] = prov
		}
		if err := cli.call(ctx, "set_model", params, nil); err != nil {
			return err
		}
		s.mu.Lock()
		s.model = c.Model
		s.mu.Unlock()
	}
	if c.Effort != "" {
		if err := cli.call(ctx, "set_thinking_level", map[string]any{"level": c.Effort}, nil); err != nil {
			return err
		}
		s.mu.Lock()
		s.effort = c.Effort
		s.mu.Unlock()
	}
	if c.ApprovalMode != "" {
		ap, err := piApprovalSupported(c.ApprovalMode)
		if err != nil {
			return err
		}
		s.mu.Lock()
		changed := ap != s.approval
		oldProc, oldCli := s.proc, s.cli
		tid := ""
		if changed {
			s.approval = ap
			// Detached first, so its exit is a restart, not a dead session.
			s.proc, s.cli = nil, nil
			// Pi takes the mode only at launch: the restart ends a running turn.
			tid = s.turnID
			s.turnID = ""
			s.turnUsage = protocol.AgentTokenUsage{}
			clear(s.pendingUI)
			s.steers = nil
		}
		s.mu.Unlock()
		if changed {
			if oldCli != nil {
				oldCli.close()
			}
			if oldProc != nil {
				oldProc.Kill(piKillGrace)
			}
			if tid != "" {
				s.emit(protocol.AgentChatEvent{Kind: protocol.EventTurnEnd, TurnID: tid, StopReason: protocol.StopCanceled})
			}
			if err := s.startProcess(ctx); err != nil {
				return err
			}
		}
	}
	return nil
}

func (s *piSession) Close() error {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return nil
	}
	s.closed = true
	proc, cli, mcpDir := s.proc, s.cli, s.mcpFile
	s.mu.Unlock()
	if cli != nil {
		cli.close()
	}
	if proc != nil {
		proc.Kill(piKillGrace)
	}
	if mcpDir != "" {
		_ = os.RemoveAll(mcpDir)
	}
	return nil
}

// handleEvent handles one event line of Pi's RPC stream, on the current turn and
// message.
func (s *piSession) handleEvent(raw []byte) {
	var env struct {
		Type string `json:"type"`
	}
	if unmarshal(raw, &env) != nil {
		return
	}
	s.mu.Lock()
	tid := s.turnID
	mid := s.msgID
	s.mu.Unlock()

	switch env.Type {
	case "message_update":
		s.onMessageUpdate(raw, tid, mid)
	case "tool_execution_start":
		s.onToolStart(raw, tid)
	case "tool_execution_end":
		s.onToolEnd(raw, tid)
	case "message_end":
		s.onMessageEnd(raw, tid)
	case "agent_settled":
		s.onSettled(raw, tid)
	case "extension_ui_request":
		s.onUIRequest(raw, tid)
	}
}

// onMessageUpdate emits an assistant message event of message mid: a text or thinking
// delta, a tool call starting, or an error.
func (s *piSession) onMessageUpdate(raw []byte, tid, mid string) {
	var ev struct {
		AssistantMessageEvent struct {
			Type     string `json:"type"`
			Delta    string `json:"delta"`
			ID       string `json:"id"`
			ToolName string `json:"toolName"`
			Error    string `json:"error"`
		} `json:"assistantMessageEvent"`
	}
	if unmarshal(raw, &ev) != nil {
		return
	}
	ae := ev.AssistantMessageEvent
	switch ae.Type {
	case "text_delta":
		if ae.Delta != "" {
			s.emit(protocol.AgentChatEvent{Kind: protocol.EventMessageDelta, TurnID: tid, MessageID: mid, Text: ae.Delta})
		}
	case "thinking_delta":
		if ae.Delta != "" {
			s.emit(protocol.AgentChatEvent{Kind: protocol.EventThoughtDelta, TurnID: tid, MessageID: mid, Text: ae.Delta})
		}
	case "toolcall_start":
		if ae.ID != "" {
			s.emit(protocol.AgentChatEvent{
				Kind:   protocol.EventToolCall,
				TurnID: tid,
				ToolCall: &protocol.AgentToolCall{
					ID:     ae.ID,
					Title:  ae.ToolName,
					Kind:   piToolKind(ae.ToolName),
					Status: protocol.ToolPending,
				},
			})
		}
	case "error":
		if ae.Error != "" {
			ce := s.classifyErr(errors.New(ae.Error))
			s.emit(protocol.AgentChatEvent{Kind: protocol.EventError, TurnID: tid, Error: ce})
		}
	}
}

// onToolStart emits a tool call that started running, with its input.
func (s *piSession) onToolStart(raw []byte, tid string) {
	var ev struct {
		ToolCallID string         `json:"toolCallId"`
		ToolName   string         `json:"toolName"`
		Args       jsontext.Value `json:"args"`
	}
	if unmarshal(raw, &ev) != nil {
		return
	}
	s.emit(protocol.AgentChatEvent{
		Kind:   protocol.EventToolCall,
		TurnID: tid,
		ToolCall: &protocol.AgentToolCall{
			ID:     ev.ToolCallID,
			Title:  ev.ToolName,
			Kind:   piToolKind(ev.ToolName),
			Status: protocol.ToolRunning,
			Input:  string(ev.Args),
		},
	})
}

// onToolEnd emits a tool call that finished, completed or failed, with its text output.
func (s *piSession) onToolEnd(raw []byte, tid string) {
	var ev struct {
		ToolCallID string `json:"toolCallId"`
		ToolName   string `json:"toolName"`
		IsError    bool   `json:"isError"`
		Result     struct {
			Content []struct {
				Type string `json:"type"`
				Text string `json:"text"`
			} `json:"content"`
		} `json:"result"`
	}
	if unmarshal(raw, &ev) != nil {
		return
	}
	status := protocol.ToolCompleted
	if ev.IsError {
		status = protocol.ToolFailed
	}
	var out strings.Builder
	for _, c := range ev.Result.Content {
		if c.Text != "" {
			if out.Len() > 0 {
				out.WriteByte('\n')
			}
			out.WriteString(c.Text)
		}
	}
	s.emit(protocol.AgentChatEvent{
		Kind:   protocol.EventToolCall,
		TurnID: tid,
		ToolCall: &protocol.AgentToolCall{
			ID:     ev.ToolCallID,
			Title:  ev.ToolName,
			Kind:   piToolKind(ev.ToolName),
			Status: status,
			Output: textutil.EllipsizeBytes(out.String(), acpToolTextMax),
		},
	})
}

// onMessageEnd marks a user message as a steer Pi took in, and adds an assistant
// message's usage to the turn's.
func (s *piSession) onMessageEnd(raw []byte, tid string) {
	var ev struct {
		Message struct {
			Role    string         `json:"role"`
			Content jsontext.Value `json:"content"`
			Usage   *struct {
				Input      int64 `json:"input"`
				Output     int64 `json:"output"`
				CacheRead  int64 `json:"cacheRead"`
				CacheWrite int64 `json:"cacheWrite"`
				Cost       *struct {
					Total float64 `json:"total"`
				} `json:"cost"`
			} `json:"usage"`
		} `json:"message"`
	}
	if unmarshal(raw, &ev) != nil {
		return
	}
	if ev.Message.Role == "user" {
		s.steerHeard(tid, piMessageText(ev.Message.Content))
	}
	if ev.Message.Usage != nil {
		u := ev.Message.Usage
		s.mu.Lock()
		s.turnUsage.InputTokens += u.Input
		s.turnUsage.OutputTokens += u.Output
		s.turnUsage.CacheReadTokens += u.CacheRead
		s.turnUsage.CacheCreateTokens += u.CacheWrite
		if u.Cost != nil {
			s.turnUsage.CostUSD += u.Cost.Total
		}
		s.mu.Unlock()
	}
}

// onSettled ends the turn: it clears the turn, then emits its usage (if any) and its
// end, cancelled when Pi aborted the run.
func (s *piSession) onSettled(raw []byte, tid string) {
	var ev struct {
		Aborted bool `json:"aborted"`
	}
	_ = unmarshal(raw, &ev)
	s.mu.Lock()
	u := s.turnUsage
	s.turnID = ""
	s.turnUsage = protocol.AgentTokenUsage{}
	s.steers = nil // never taken in: the run is over
	s.mu.Unlock()
	if u.InputTokens > 0 || u.OutputTokens > 0 || u.CostUSD > 0 {
		s.emit(protocol.AgentChatEvent{Kind: protocol.EventUsage, TurnID: tid, Usage: &u})
	}
	stop := protocol.StopEndTurn
	if ev.Aborted {
		stop = protocol.StopCanceled
	}
	s.emit(protocol.AgentChatEvent{Kind: protocol.EventTurnEnd, TurnID: tid, StopReason: stop})
}

// onUIRequest turns an extension's dialog into an elicitation awaiting the user's
// answer, a notify into a notice, and ignores Pi's own terminal UI updates.
func (s *piSession) onUIRequest(raw []byte, tid string) {
	var ev struct {
		ID          string     `json:"id"`
		Method      piUIMethod `json:"method"`
		Title       string     `json:"title"`
		Message     string     `json:"message"`
		Placeholder string     `json:"placeholder"`
		Prefill     string     `json:"prefill"`
		Options     []string   `json:"options"`
	}
	if unmarshal(raw, &ev) != nil || ev.ID == "" {
		return
	}
	el := &protocol.AgentElicitation{
		ID:    ev.ID,
		Kind:  protocol.ElicitQuestion,
		Title: cmp.Or(ev.Title, "Pi asks"),
	}
	switch ev.Method {
	case piUISelect:
		for _, o := range ev.Options {
			el.Options = append(el.Options, protocol.AgentElicitationOption{ID: o, Label: o})
		}
	case piUIConfirm:
		el.Detail = ev.Message
		el.Options = []protocol.AgentElicitationOption{{ID: piConfirmYes, Label: "Yes"}, {ID: piConfirmNo, Label: "No"}}
	case piUIInput:
		el.Detail = ev.Placeholder
		el.AllowText = true
	case piUIEditor:
		el.Detail = ev.Prefill
		el.AllowText = true
	case piUINotify:
		// A message for the user, answered by nothing.
		if strings.TrimSpace(ev.Message) != "" {
			s.emit(protocol.AgentChatEvent{Kind: protocol.EventNotice, TurnID: tid, Text: ev.Message})
		}
		return
	case piUISetStatus, piUISetWidget, piUISetTitle, piUISetEditorText:
		return // Pi's own terminal UI; nothing to ask or show
	default:
		return // a method this Pi release added: not a dialog Syre can answer
	}
	s.mu.Lock()
	s.pendingUI[ev.ID] = ev.Method
	s.mu.Unlock()
	s.emit(protocol.AgentChatEvent{Kind: protocol.EventElicitation, TurnID: tid, Elicitation: el})
}

// piUIMethod is an extension_ui_request's method (Pi's RpcExtensionUIRequest). The first
// four are dialogs waiting for an extension_ui_response; the rest ask nothing.
type piUIMethod string

const (
	piUISelect        piUIMethod = "select"
	piUIConfirm       piUIMethod = "confirm"
	piUIInput         piUIMethod = "input"
	piUIEditor        piUIMethod = "editor"
	piUINotify        piUIMethod = "notify"
	piUISetStatus     piUIMethod = "setStatus"
	piUISetWidget     piUIMethod = "setWidget"
	piUISetTitle      piUIMethod = "setTitle"
	piUISetEditorText piUIMethod = "set_editor_text"
)

// The option ids of a confirm dialog.
const (
	piConfirmYes = "yes"
	piConfirmNo  = "no"
)

// processExited reports a Pi process that exited while it was the session's (not one
// Close, a restart, or startProcess let go): an exit error, which ends any running turn
// and makes the manager resume the session on the next message.
func (s *piSession) processExited(c *piRPCClient) {
	s.mu.Lock()
	if s.closed || s.cli != c {
		s.mu.Unlock()
		return
	}
	proc := s.proc
	tid := s.turnID
	s.cli, s.proc = nil, nil
	s.turnID = ""
	s.turnUsage = protocol.AgentTokenUsage{}
	clear(s.pendingUI)
	s.steers = nil
	mdl := s.model
	s.mu.Unlock()
	s.emit(protocol.AgentChatEvent{Kind: protocol.EventError, TurnID: tid, Error: piExitError(proc, mdl)})
}

// piExitError describes a Pi process that is gone: its exit code and the last line of
// its stderr, secrets redacted.
func piExitError(proc *Proc, model string) *protocol.AgentChatError {
	code := -1
	stderr := ""
	if proc != nil {
		select {
		case <-proc.Done():
			code = proc.ExitCode()
		case <-time.After(2 * time.Second):
		}
		stderr = redact.Secrets(proc.StderrTail(2000), proc.Secrets()...)
	}
	ce := &protocol.AgentChatError{Kind: protocol.ErrKindExit, ExitCode: &code, Stderr: stderr, Retryable: true}
	if code >= 0 {
		ce.Message = fmt.Sprintf("Pi exited with code %d", code)
	} else {
		ce.Message = "Pi exited unexpectedly"
	}
	if line := lastLine(stderr); line != "" {
		ce.Message += ": " + line
	}
	enrichBillingError(ce, "pi", model, stderr)
	return ce
}

// startErr classifies a failure to start Pi: not installed, or the exit or error that
// stopped it before it answered.
func (s *piSession) startErr(proc *Proc, err error) error {
	select {
	case <-proc.Done():
		ce := piExitError(proc, "")
		return fmt.Errorf("pi get_state: %s: %w", ce.Message, err)
	default:
		return fmt.Errorf("pi get_state: %w", err)
	}
}

func (s *piSession) classifyErr(err error) *protocol.AgentChatError {
	msg := err.Error()
	s.mu.Lock()
	proc := s.proc
	s.mu.Unlock()
	if proc != nil {
		msg = redact.Secrets(msg, proc.Secrets()...)
	}
	kind := digest.ClassifyText(msg)
	if kind == "" {
		kind = protocol.ErrKindOther
	}
	ce := &protocol.AgentChatError{
		Kind:      kind,
		Message:   msg,
		Retryable: kind == protocol.ErrKindRateLimit,
	}
	s.mu.Lock()
	mdl := s.model
	s.mu.Unlock()
	enrichBillingError(ce, "pi", mdl, msg)
	return ce
}

// piMessageText is a message's text: its content string, or its text blocks joined.
func piMessageText(raw jsontext.Value) string {
	var s string
	if unmarshal(raw, &s) == nil {
		return s
	}
	var blocks []struct {
		Type string `json:"type"`
		Text string `json:"text"`
	}
	if unmarshal(raw, &blocks) != nil {
		return ""
	}
	var parts []string
	for _, b := range blocks {
		if b.Type == "text" {
			parts = append(parts, b.Text)
		}
	}
	return strings.Join(parts, "\n")
}

func splitProviderModel(v string) (provider, id string) {
	if p, rest, ok := strings.Cut(strings.TrimSpace(v), "/"); ok {
		return p, rest
	}
	return "", strings.TrimSpace(v)
}

func piToolKind(name string) protocol.ToolCallKind {
	switch strings.ToLower(name) {
	case "read", "ls":
		return protocol.ToolRead
	case "edit", "write":
		return protocol.ToolEdit
	case "bash":
		return protocol.ToolExecute
	case "grep", "find":
		return protocol.ToolSearch
	default:
		return protocol.ToolOther
	}
}

// piEncodeImages encodes the image attachments Pi takes inline; others are the rest
// (files of other types, and images too large or unreadable), for Pi to read from disk.
func piEncodeImages(paths []string) (out []map[string]string, others []string) {
	for _, p := range paths {
		mt := mime.TypeByExtension(filepath.Ext(p))
		if !strings.HasPrefix(mt, "image/") {
			others = append(others, p)
			continue
		}
		data, err := os.ReadFile(p)
		if err != nil || len(data) == 0 || len(data) > acpAttachMax {
			others = append(others, p)
			continue
		}
		out = append(out, map[string]string{
			"type":     "image",
			"data":     base64.StdEncoding.EncodeToString(data),
			"mimeType": mt,
		})
	}
	return out, others
}

// errPiClosed is a call on a Pi process whose output has ended.
var errPiClosed = errors.New("pi rpc connection closed")

// --- Pi JSONL RPC client ----------------------------------------------------------------

type piRPCResponse struct {
	ID      string         `json:"id"`
	Type    string         `json:"type"`
	Command string         `json:"command"`
	Success bool           `json:"success"`
	Error   string         `json:"error"`
	Data    jsontext.Value `json:"data"`
}

type piRPCClient struct {
	proc    *Proc
	onEvent func([]byte)
	// onExit runs once the process's stdout ends, after pending calls failed.
	onExit func(*piRPCClient)

	writeMu sync.Mutex
	mu      sync.Mutex
	pending map[string]chan piRPCResponse
	closed  bool
	seq     atomic.Int64
}

func newPiRPCClient(proc *Proc, onEvent func([]byte), onExit func(*piRPCClient)) *piRPCClient {
	c := &piRPCClient{
		proc:    proc,
		onEvent: onEvent,
		onExit:  onExit,
		pending: map[string]chan piRPCResponse{},
	}
	go c.readLoop()
	return c
}

func (c *piRPCClient) readLoop() {
	// Split strictly on LF ('\n') per Pi RPC framing rules (never U+2028/U+2029).
	lr := newLineReader(c.proc.Stdout, maxProtocolLine)
	for lr.Scan() {
		line := lr.Bytes()
		var head struct {
			Type string `json:"type"`
			ID   string `json:"id"`
		}
		if unmarshal(line, &head) == nil && head.Type == "response" && head.ID != "" {
			var resp piRPCResponse
			if unmarshal(line, &resp) == nil {
				c.mu.Lock()
				ch := c.pending[resp.ID]
				delete(c.pending, resp.ID)
				c.mu.Unlock()
				if ch != nil {
					ch <- resp
				}
			}
		} else if c.onEvent != nil {
			c.onEvent(line)
		}
	}
	// EOF or a broken pipe: the process is gone. Wake pending callers.
	c.failPending()
	if c.onExit != nil {
		c.onExit(c)
	}
}

func (c *piRPCClient) failPending() {
	c.mu.Lock()
	c.closed = true
	for id, ch := range c.pending {
		close(ch)
		delete(c.pending, id)
	}
	c.mu.Unlock()
}

func (c *piRPCClient) isClosed() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.closed
}

func (c *piRPCClient) sendRaw(obj map[string]any) error {
	raw, err := marshalLine(obj)
	if err != nil {
		return err
	}
	raw = append(raw, '\n')
	c.writeMu.Lock()
	defer c.writeMu.Unlock()
	_, err = c.proc.Stdin.Write(raw)
	return err
}

func (c *piRPCClient) call(ctx context.Context, command string, params map[string]any, out any) error {
	ctx, cancel := context.WithTimeout(ctx, piRPCTimeout)
	defer cancel()
	id := fmt.Sprintf("syre-%d", c.seq.Add(1))
	ch := make(chan piRPCResponse, 1)
	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		return errPiClosed
	}
	c.pending[id] = ch
	c.mu.Unlock()

	msg := make(map[string]any, len(params)+2)
	for k, v := range params {
		msg[k] = v
	}
	msg["id"] = id
	msg["type"] = command
	if err := c.sendRaw(msg); err != nil {
		c.mu.Lock()
		delete(c.pending, id)
		c.mu.Unlock()
		return err
	}

	select {
	case resp, ok := <-ch:
		if !ok {
			return fmt.Errorf("awaiting %s: %w", command, errPiClosed)
		}
		if !resp.Success {
			return errors.New(cmp.Or(resp.Error, "pi command "+command+" failed"))
		}
		if out != nil && len(resp.Data) > 0 {
			if err := unmarshal(resp.Data, out); err != nil {
				return fmt.Errorf("decode pi %s response: %w", command, err)
			}
		}
		return nil
	case <-ctx.Done():
		c.mu.Lock()
		delete(c.pending, id)
		c.mu.Unlock()
		return fmt.Errorf("awaiting pi %s: %w", command, ctx.Err())
	}
}

func (c *piRPCClient) close() {
	c.writeMu.Lock()
	if c.proc != nil && c.proc.Stdin != nil {
		_ = c.proc.Stdin.Close()
	}
	c.writeMu.Unlock()
}
