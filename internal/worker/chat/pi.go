package chat

// piEngine drives Pi (`pi --mode rpc`, verified against Pi 1.8.0) over its native
// bidirectional JSONL RPC protocol on stdin/stdout.
//
// Bare Pi core has no built-in interactive Ask/Auto approval gate: Plan mode enforces
// read-only execution via `--tools read,grep,find,ls`, and Full access uses default tools.
// Syre only advertises those two modes for Pi, and fleet placement filters Pi out whenever
// a chat or task requests Ask or Auto.

import (
	"bufio"
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json/jsontext"
	"errors"
	"fmt"
	"io"
	"mime"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/worker/digest"
	"github.com/BryanSant/syre/internal/worker/launch"
	"github.com/BryanSant/syre/internal/worker/redact"
)

const (
	piPlanTools    = "read,grep,find,ls"
	piProbeTimeout = 30 * time.Second
	piRPCTimeout   = 30 * time.Second
	piKillGrace    = 3 * time.Second
)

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
		Label:           cmpOrString(acct.Label, "Pi"),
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

	cli := newPiRPCClient(proc, nil)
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
				DisplayName:   cmpOrString(m.Name, id),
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
		eng:      e,
		acct:     acct,
		opts:     opts,
		emit:     emit,
		approval: approval,
		model:    strings.TrimSpace(opts.Model),
		effort:   strings.TrimSpace(opts.Effort),
		sessionID: strings.TrimSpace(opts.AgentSessionID),
		pendingUI: map[string]struct{}{},
	}
	if err := s.startProcess(ctx); err != nil {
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
	pendingUI map[string]struct{}
}

func (s *piSession) buildArgs(sessionID string) []string {
	args := append([]string{}, s.acct.ArgsPrefix...)
	args = append(args, "--mode", "rpc")
	if s.approval == protocol.ApprovalModePlan {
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

func (s *piSession) writeMCPConfig() (map[string]string, error) {
	if len(s.opts.MCPServers) == 0 {
		return nil, nil
	}
	agentDir := strings.TrimSpace(s.acct.Env["PI_CODING_AGENT_DIR"])
	if agentDir == "" {
		dir, err := os.MkdirTemp("", "syre-pi-agent-*")
		if err != nil {
			return nil, err
		}
		agentDir = dir
		s.mcpFile = dir
	}
	if err := os.MkdirAll(agentDir, 0o700); err != nil {
		return nil, err
	}
	type piMCPServer struct {
		URL      string            `json:"url"`
		Headers  map[string]string `json:"headers,omitempty"`
		Timeout  int               `json:"timeout,omitzero"`
		Exposure string            `json:"exposure,omitempty"`
	}
	servers := map[string]piMCPServer{}
	for _, srv := range s.opts.MCPServers {
		timeout := srv.ToolTimeoutSeconds
		if timeout <= 0 {
			timeout = 2400
		}
		servers[srv.Name] = piMCPServer{
			URL:      srv.URL,
			Headers:  srv.Headers,
			Timeout:  timeout,
			Exposure: "direct",
		}
	}
	raw, err := marshalLine(map[string]any{"mcpServers": servers})
	if err != nil {
		return nil, err
	}
	if err := os.WriteFile(filepath.Join(agentDir, "mcp.json"), raw, 0o600); err != nil {
		return nil, err
	}
	if strings.TrimSpace(s.acct.Env["PI_CODING_AGENT_DIR"]) == "" {
		return map[string]string{"PI_CODING_AGENT_DIR": agentDir}, nil
	}
	return nil, nil
}

func (s *piSession) startProcess(ctx context.Context) error {
	extraEnv, err := s.writeMCPConfig()
	if err != nil {
		return err
	}
	env := s.acct.Env
	if len(extraEnv) > 0 {
		merged := make(map[string]string, len(s.acct.Env)+len(extraEnv))
		for k, v := range s.acct.Env {
			merged[k] = v
		}
		for k, v := range extraEnv {
			merged[k] = v
		}
		env = merged
	}
	var gs *launch.Spec
	if s.opts.Container != nil {
		gs = &launch.Spec{}
	}
	args := s.buildArgs(s.sessionID)
	proc, err := StartProc(ProcSpec{
		Binary: s.eng.binary(s.acct),
		Args:   args,
		Dir:    s.opts.Cwd,
		Env:    env,
		Guard:  gs,
	})
	if err != nil {
		return err
	}
	cli := newPiRPCClient(proc, s.handleEvent)
	s.mu.Lock()
	s.proc = proc
	s.cli = cli
	s.mu.Unlock()

	var state struct {
		SessionID     string      `json:"sessionId"`
		Model         piModelInfo `json:"model"`
		ThinkingLevel string      `json:"thinkingLevel"`
	}
	sctx, cancel := context.WithTimeout(ctx, piRPCTimeout)
	defer cancel()
	if err := cli.call(sctx, "get_state", nil, &state); err != nil {
		cli.close()
		proc.Kill(piKillGrace)
		return fmt.Errorf("pi get_state: %w", err)
	}
	s.mu.Lock()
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
	if s.closed || s.cli == nil {
		s.mu.Unlock()
		return errors.New("pi session closed")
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

	params := map[string]any{
		"message": p.Text,
	}
	if imgs := piEncodeImages(p.Attachments); len(imgs) > 0 {
		params["images"] = imgs
	}
	var resp struct {
		Disposition string `json:"disposition"`
	}
	if err := cli.call(ctx, "prompt", params, &resp); err != nil {
		s.mu.Lock()
		s.turnID = ""
		s.mu.Unlock()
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

// Steer delivers a message into a running turn via Pi's native `streamingBehavior: "steer"`.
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
	tid := s.turnID
	cli := s.cli
	s.mu.Unlock()

	params := map[string]any{
		"message":           p.Text,
		"streamingBehavior": "steer",
	}
	if err := cli.call(ctx, "prompt", params, nil); err != nil {
		return err
	}
	if p.SteerID != "" {
		s.emit(protocol.AgentChatEvent{
			Kind:      protocol.EventSteerHeard,
			TurnID:    tid,
			MessageID: p.SteerID,
		})
	}
	return nil
}

func (s *piSession) Respond(ctx context.Context, r protocol.AgentChatRespond) error {
	s.mu.Lock()
	cli := s.cli
	_, ok := s.pendingUI[r.ElicitationID]
	if ok {
		delete(s.pendingUI, r.ElicitationID)
	}
	s.mu.Unlock()
	if cli == nil || !ok {
		return nil
	}
	val := r.OptionID
	if val == "" {
		val = r.Text
	}
	return cli.sendRaw(map[string]any{
		"type":  "extension_ui_response",
		"id":    r.ElicitationID,
		"value": val,
	})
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
		if changed {
			s.approval = ap
		}
		s.mu.Unlock()
		if changed {
			if oldCli != nil {
				oldCli.close()
			}
			if oldProc != nil {
				oldProc.Kill(piKillGrace)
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

	case "tool_execution_start":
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

	case "tool_execution_end":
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
				Output: truncateBytes(out.String(), acpToolTextMax),
			},
		})

	case "message_end":
		var ev struct {
			Message struct {
				Role  string `json:"role"`
				Usage *struct {
					Input       int64 `json:"input"`
					Output      int64 `json:"output"`
					CacheRead   int64 `json:"cacheRead"`
					CacheWrite  int64 `json:"cacheWrite"`
					Cost        *struct {
						Total float64 `json:"total"`
					} `json:"cost"`
				} `json:"usage"`
			} `json:"message"`
		}
		if unmarshal(raw, &ev) == nil && ev.Message.Usage != nil {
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

	case "agent_settled":
		var ev struct {
			Aborted bool `json:"aborted"`
		}
		_ = unmarshal(raw, &ev)
		s.mu.Lock()
		u := s.turnUsage
		s.turnID = ""
		s.turnUsage = protocol.AgentTokenUsage{}
		s.mu.Unlock()
		if u.InputTokens > 0 || u.OutputTokens > 0 || u.CostUSD > 0 {
			s.emit(protocol.AgentChatEvent{Kind: protocol.EventUsage, TurnID: tid, Usage: &u})
		}
		stop := protocol.StopEndTurn
		if ev.Aborted {
			stop = protocol.StopCancelled
		}
		s.emit(protocol.AgentChatEvent{Kind: protocol.EventTurnEnd, TurnID: tid, StopReason: stop})

	case "extension_ui_request":
		var ev struct {
			ID      string   `json:"id"`
			Method  string   `json:"method"`
			Title   string   `json:"title"`
			Message string   `json:"message"`
			Options []string `json:"options"`
		}
		if unmarshal(raw, &ev) != nil || ev.ID == "" {
			return
		}
		s.mu.Lock()
		s.pendingUI[ev.ID] = struct{}{}
		s.mu.Unlock()
		var opts []protocol.AgentElicitationOption
		for _, o := range ev.Options {
			opts = append(opts, protocol.AgentElicitationOption{ID: o, Label: o})
		}
		s.emit(protocol.AgentChatEvent{
			Kind:   protocol.EventElicitation,
			TurnID: tid,
			Elicitation: &protocol.AgentElicitation{
				ID:      ev.ID,
				Kind:    protocol.ElicitQuestion,
				Title:   cmpOrString(ev.Title, "Pi input requested"),
				Detail:  ev.Message,
				Options: opts,
			},
		})
	}
}

func (s *piSession) classifyErr(err error) *protocol.AgentChatError {
	msg := err.Error()
	if s.proc != nil {
		msg = redact.Secrets(msg, s.proc.Secrets()...)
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

func piEncodeImages(paths []string) []map[string]string {
	var out []map[string]string
	for _, p := range paths {
		mt := mime.TypeByExtension(filepath.Ext(p))
		if !strings.HasPrefix(mt, "image/") {
			continue
		}
		data, err := os.ReadFile(p)
		if err != nil || len(data) == 0 || len(data) > acpAttachMax {
			continue
		}
		out = append(out, map[string]string{
			"type":     "image",
			"data":     base64.StdEncoding.EncodeToString(data),
			"mimeType": mt,
		})
	}
	return out
}

func truncateBytes(s string, maxLen int) string {
	if len(s) <= maxLen {
		return s
	}
	return s[:maxLen] + "…"
}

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

	writeMu sync.Mutex
	mu      sync.Mutex
	pending map[string]chan piRPCResponse
	closed  bool
	seq     atomic.Int64
}

func newPiRPCClient(proc *Proc, onEvent func([]byte)) *piRPCClient {
	c := &piRPCClient{
		proc:    proc,
		onEvent: onEvent,
		pending: map[string]chan piRPCResponse{},
	}
	go c.readLoop()
	return c
}

func (c *piRPCClient) readLoop() {
	r := bufio.NewReaderSize(c.proc.Stdout, 64*1024)
	for {
		// Split strictly on LF ('\n') per Pi RPC framing rules (never U+2028/U+2029).
		line, err := r.ReadBytes('\n')
		line = bytes.TrimSuffix(line, []byte{'\n'})
		line = bytes.TrimSuffix(line, []byte{'\r'})
		if len(bytes.TrimSpace(line)) > 0 {
			line = validUTF8(line)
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
		if err != nil {
			if !errors.Is(err, io.EOF) {
				// Process closed or pipe broken; wake any pending callers.
			}
			c.failPending()
			return
		}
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
	id := fmt.Sprintf("syre-%d", c.seq.Add(1))
	ch := make(chan piRPCResponse, 1)
	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		return errors.New("pi rpc connection closed")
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
			return errors.New("pi rpc connection closed while awaiting " + command)
		}
		if !resp.Success {
			return errors.New(cmpOrString(resp.Error, "pi command "+command+" failed"))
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
		return ctx.Err()
	}
}

func (c *piRPCClient) close() {
	c.writeMu.Lock()
	if c.proc != nil && c.proc.Stdin != nil {
		_ = c.proc.Stdin.Close()
	}
	c.writeMu.Unlock()
}
