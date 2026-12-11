package chat

// claudeEngine drives Claude Code through its SDK protocol: one persistent
//
//	claude -p --input-format stream-json --output-format stream-json --verbose
//	       --include-partial-messages --permission-prompt-tool stdio ...
//
// process per chat. User turns are written to stdin as stream-json `user` lines; control
// requests (initialize, set_model, set_permission_mode, interrupt, get_usage) go the same
// way and are answered with `control_response` lines. With `--permission-prompt-tool
// stdio` the CLI asks the host for permission with a `control_request` of subtype
// `can_use_tool`, answered by a `control_response` carrying {behavior: allow|deny}.

import (
	"cmp"
	"context"
	"encoding/base64"
	"encoding/json/jsontext"
	"errors"
	"fmt"
	"mime"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/BryanSant/syre/internal/gitutil"
	"github.com/BryanSant/syre/internal/ids"
	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/scratch"
	"github.com/BryanSant/syre/internal/textutil"
	"github.com/BryanSant/syre/internal/worker/digest"
	"github.com/BryanSant/syre/internal/worker/proctree"
)

const (
	claudeInitTimeout = 90 * time.Second
	claudeCtlTimeout  = 30 * time.Second
	claudeCancelGrace = 15 * time.Second
	claudeInputMax    = 2000
	claudeOutputMax   = 4000
)

// claudeDropEnv are inherited variables that must not leak into a child claude: nested
// session markers (syred may itself run inside Claude Code) and an API key that would
// silently replace the subscription login.
var claudeDropEnv = []string{
	"ANTHROPIC_API_KEY", "CLAUDECODE", "CLAUDE_CODE_ENTRYPOINT", "CLAUDE_CODE_SESSION_ID",
	"CLAUDE_CODE_CHILD_SESSION", "CLAUDE_CODE_SESSION_ATTENDED", "CLAUDE_PID",
	"CLAUDE_CODE_CHILD_NOTES_DIR", "CLAUDE_CODE_MESSAGING_SOCKET", "CLAUDE_CODE_MESSAGING_TOKEN",
	"CLAUDE_CODE_EXECPATH", "CLAUDE_EFFORT", "CLAUDE_CODE_SSE_PORT",
}

// claudeEngine implements Engine for the claude CLI (any account).
type claudeEngine struct {
	launch      ccLauncher
	run         ccRunner
	tokenReader func(ctx context.Context, acct Account) (string, error)
	httpClient  *http.Client
	usageURL    string
	now         func() time.Time
	initTimeout time.Duration
	cancelGrace time.Duration
	probeDir    string
	// trace, when set (tests), sees every raw line: dir ">" to the CLI, "<" from it.
	trace func(dir string, line []byte)

	usageMu    sync.Mutex
	usageCache map[string]claudeUsageEntry
}

// NewClaudeEngine returns the engine for the claude CLI.
func NewClaudeEngine() Engine { return newClaudeEngine() }

func newClaudeEngine() *claudeEngine {
	return &claudeEngine{
		launch:      ccExecLaunch,
		run:         ccExecRun,
		tokenReader: claudeReadOAuthToken,
		httpClient:  &http.Client{Timeout: 15 * time.Second},
		usageURL:    claudeUsageURL,
		now:         time.Now,
		initTimeout: claudeInitTimeout,
		cancelGrace: claudeCancelGrace,
		probeDir:    os.TempDir(),
		usageCache:  map[string]claudeUsageEntry{},
	}
}

func (e *claudeEngine) Agent() string { return "claude" }

func (e *claudeEngine) binary(acct Account) string {
	if acct.Binary != "" {
		return acct.Binary
	}
	return "claude"
}

// env is the child environment for an account.
func (e *claudeEngine) env(acct Account) []string {
	drop := append([]string(nil), claudeDropEnv...)
	if _, ok := acct.Env["CLAUDE_CONFIG_DIR"]; ok {
		// A separate config dir is a separate account: never inherit the daemon's token.
		drop = append(drop, "CLAUDE_CODE_OAUTH_TOKEN")
	}
	return ccBuildEnv(acct.Env, drop)
}

func (e *claudeEngine) spec(acct Account, dir string, args ...string) ccSpec {
	return ccSpec{
		Binary: e.binary(acct),
		Args:   append(append([]string(nil), acct.ArgsPrefix...), args...),
		Env:    e.env(acct),
		Dir:    dir,
	}
}

// --- Open -----------------------------------------------------------------------------

func (e *claudeEngine) Open(ctx context.Context, acct Account, opts protocol.AgentChatOpen, emit Emit) (Session, error) {
	if st := e.authStatus(ctx, acct); st.State == protocol.AuthLoggedOut {
		cerr := &protocol.AgentChatError{
			Kind:    protocol.ErrKindAuth,
			Message: fmt.Sprintf("%s is not signed in", claudeLabel(acct)),
		}
		emit(protocol.AgentChatEvent{Kind: protocol.EventError, Error: cerr})
		return nil, errors.New(cerr.Message)
	}

	acct = claudeWithMCPTimeout(acct, opts.MCPServers)
	acct = accountWithGitBash(acct, "claude", opts.UseGitBash)
	s := &claudeSession{
		eng:     e,
		acct:    acct,
		opts:    opts,
		emit:    emit,
		model:   opts.Model,
		effort:  opts.Effort,
		mode:    claudeModeID(opts.ApprovalMode),
		pending: map[string]*claudePending{},
		waiters: map[string]chan claudeCtlResult{},
		stop:    make(chan struct{}),
	}
	resumeLost := false
	if opts.AgentSessionID != "" && claudeTranscriptExists(acct, opts.Cwd, opts.AgentSessionID) {
		s.sessionID = opts.AgentSessionID
		s.hasTranscript = true
	} else if opts.AgentSessionID == "" && opts.ForkFrom != "" {
		// A fork: a new session (our id) that starts as a copy of ForkFrom's conversation
		// (--resume ForkFrom --fork-session --session-id new). The original is untouched.
		if !claudeTranscriptExists(acct, opts.Cwd, opts.ForkFrom) {
			cerr := &protocol.AgentChatError{Kind: protocol.ErrKindOther, Message: "The session to fork isn't stored in " + claudeLabel(acct) + " for " + opts.Cwd + "."}
			emit(protocol.AgentChatEvent{Kind: protocol.EventError, Error: cerr})
			return nil, errors.New(cerr.Message)
		}
		s.forkFrom = opts.ForkFrom
		s.sessionID = ids.UUID()
	} else {
		// No stored conversation to resume in this account (e.g. the chat moved from
		// another Claude account, or the transcript was deleted): start a new one rather
		// than failing with "No conversation found".
		resumeLost = opts.AgentSessionID != ""
		s.sessionID = ids.UUID()
	}
	if resumeLost {
		// The new conversation has none of the chat: its first prompt replays it.
		s.lost.mark()
		emit(protocol.AgentChatEvent{Kind: protocol.EventStatus, Status: protocol.ChatStatusStarting,
			Text: "The previous conversation isn't available in " + claudeLabel(acct) + "; starting a new conversation."})
	}
	if err := s.ensureProc(ctx); err != nil {
		s.emitStartError(err)
		_ = s.Close()
		return nil, err
	}
	s.mu.Lock()
	ready := protocol.AgentChatEvent{
		Kind:           protocol.EventSessionReady,
		AgentSessionID: s.sessionID,
		Model:          s.model,
		Effort:         s.effort,
		ApprovalMode:   s.mode,
	}
	s.mu.Unlock()
	emit(ready)
	return s, nil
}

func claudeLabel(acct Account) string {
	if acct.Label != "" {
		return acct.Label
	}
	if acct.ID != "" {
		return acct.ID
	}
	return "Claude"
}

// --- Session --------------------------------------------------------------------------

type claudePending struct {
	id          string
	kind        protocol.ElicitationKind
	toolName    string
	input       jsontext.Value
	suggestions jsontext.Value
	questions   []claudeQuestion
}

type claudeCtlResult struct {
	ok       bool
	response jsontext.Value
	err      string
}

type claudeTurn struct {
	id        string
	cancelled bool
	errored   bool
	// history is the lostContext token of the replay the prompt carries (0: none).
	history int
	// apiErrorText is the text of the turn's last API error message: what a failed
	// result or exit is classified by. The assistant's own replies never are (a reply
	// that mentions a model or a rate limit is not an error).
	apiErrorText string
	curMsgID     string
	msgText      map[string]string
	tools        map[string]*protocol.AgentToolCall
	// subOf maps a sub-agent's tool_use id to the parent's Task/Agent tool_use id, so its
	// result and permission prompts are attributed to that sub-agent.
	subOf map[string]string
	// edits are the running edit-kind calls whose files are snapshotted on their result.
	edits map[string]*claudeEdit
}

type claudeSession struct {
	eng  *claudeEngine
	acct Account
	opts protocol.AgentChatOpen
	emit Emit

	lifeMu sync.Mutex // serializes process (re)starts

	writeMu sync.Mutex // serializes stdin writes

	ctlMu   sync.Mutex
	waiters map[string]chan claudeCtlResult
	reqSeq  atomic.Int64

	mu             sync.Mutex
	proc           ccProcess
	procGen        int
	model          string
	effort         string
	mode           protocol.ApprovalMode
	launchedEffort string
	launchedMode   protocol.ApprovalMode
	needRestart    string // non-empty: restart before the next turn (reason)
	sessionID      string
	hasTranscript  bool // the CLI has stored the session: restart with --resume
	// resumeUnconfirmed is the session the running process was started to resume
	// (--resume) until claude reports it (system init): a process that exits before
	// that saying it has no such conversation was refused the resume (forgetSession).
	resumeUnconfirmed string
	// lost: the conversation is a new one, started because the chat's own could not be
	// resumed; its first prompt replays the chat.
	lost     lostContext
	forkFrom string // start as a fork of this session (until our own is stored)
	turn     *claudeTurn
	pending  map[string]*claudePending
	// agentTasks maps claude's task ids of running sub-agents to their Task tool_use id
	// (task events; background sub-agents outlive the turn).
	agentTasks map[string]string
	// shellTasks maps claude's task ids of running background shells to their Bash
	// tool_use id (SYR-5N1G2).
	shellTasks     map[string]string
	lastRejected   *protocol.AgentRateLimit
	mcpFile        string
	suspended      bool // process tree frozen by the user
	closed         bool
	retainedStderr string // stderr tail captured when the process is closed
	stop           chan struct{}
	stopOnce       sync.Once
}

func (s *claudeSession) AgentSessionID() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.sessionID
}

// StderrTail is the redacted engine stderr. A closed session returns the tail
// captured when the process exited.
func (s *claudeSession) StderrTail(max int) string {
	s.mu.Lock()
	proc, saved, env := s.proc, s.retainedStderr, s.acct.Env
	s.mu.Unlock()
	return ccStderrTail(proc, saved, env, max)
}

// args builds the CLI argv (after the account's ArgsPrefix). Caller holds s.mu.
func (s *claudeSession) argsLocked() ([]string, error) {
	args := []string{
		"-p", "--input-format", "stream-json", "--output-format", "stream-json",
		"--verbose", "--include-partial-messages", "--permission-prompt-tool", "stdio",
	}
	if s.model != "" {
		args = append(args, "--model", s.model)
	}
	if s.effort != "" {
		args = append(args, "--effort", s.effort)
	}
	args = append(args, "--permission-mode", claudeCLIMode(s.mode))
	if s.opts.FleetTools {
		// An Orchestrator chat (restrictOrchestrator) has no tool that runs or changes
		// anything here; what is left that asks (in Ask) is refused in handleControlRequest.
		args = append(args, "--disallowedTools", claudeOrchestratorDisallowed)
	}
	if len(s.opts.MCPServers) > 0 {
		if s.mcpFile == "" {
			path, err := claudeWriteMCPConfig(s.opts.MCPServers)
			if err != nil {
				return nil, err
			}
			s.mcpFile = path
		}
		args = append(args, "--mcp-config", s.mcpFile)
		// Syre's own servers (ask_user, fleet tools) are trusted: never ask the user
		// for permission to ask the user a question.
		for _, srv := range s.opts.MCPServers {
			if name := strings.TrimSpace(srv.Name); name != "" {
				args = append(args, "--allowedTools", "mcp__"+name)
			}
		}
	}
	if s.opts.SystemPrompt != "" {
		args = append(args, "--append-system-prompt", s.opts.SystemPrompt)
	}
	if s.opts.SkillPluginDir != "" {
		// Syre's skills for this chat (skills.go), as a session-only plugin.
		args = append(args, "--plugin-dir", s.opts.SkillPluginDir)
	}
	switch {
	case s.hasTranscript:
		args = append(args, "--resume", s.sessionID)
	case s.forkFrom != "":
		args = append(args, "--resume", s.forkFrom, "--fork-session", "--session-id", s.sessionID)
	default:
		args = append(args, "--session-id", s.sessionID)
	}
	return args, nil
}

// claudeWithMCPTimeout raises claude's MCP tool-call timeout for Syre's servers. Its
// HTTP MCP client otherwise aborts a call that sends nothing back for 60 s (the
// first-byte budget is max(MCP_TOOL_TIMEOUT or the server's "timeout", 60 s)), which
// ended ask_user while the user was still reading the question.
func claudeWithMCPTimeout(acct Account, servers []protocol.AgentMCPServer) Account {
	secs := 0
	for _, srv := range servers {
		secs = max(secs, srv.ToolTimeoutSeconds)
	}
	if secs <= 0 {
		return acct
	}
	env := make(map[string]string, len(acct.Env)+1)
	for k, v := range acct.Env {
		env[k] = v
	}
	if _, ok := env["MCP_TOOL_TIMEOUT"]; !ok {
		env["MCP_TOOL_TIMEOUT"] = strconv.Itoa(secs * 1000)
	}
	acct.Env = env
	return acct
}

// claudeMCPConfig renders MCP servers as claude's --mcp-config JSON (HTTP servers).
func claudeMCPConfig(servers []protocol.AgentMCPServer) ([]byte, error) {
	type srv struct {
		Type    string            `json:"type"`
		URL     string            `json:"url"`
		Headers map[string]string `json:"headers,omitempty"`
		// Timeout is claude's per-server tool-call timeout in milliseconds.
		Timeout int `json:"timeout,omitzero"`
	}
	m := map[string]srv{}
	for _, s := range servers {
		m[s.Name] = srv{Type: "http", URL: s.URL, Headers: s.Headers, Timeout: s.ToolTimeoutSeconds * 1000}
	}
	return marshalLine(map[string]any{"mcpServers": m})
}

// claudeWriteMCPConfig writes the MCP config to a private temp file (the headers carry
// bearer tokens, which must not appear in argv where `ps` can see them).
func claudeWriteMCPConfig(servers []protocol.AgentMCPServer) (string, error) {
	data, err := claudeMCPConfig(servers)
	if err != nil {
		return "", err
	}
	return writePrivateMCPConfig(data)
}

// writePrivateMCPConfig writes an MCP config to a temp file only the user can read and
// returns its path.
func writePrivateMCPConfig(data []byte) (string, error) {
	f, err := scratch.CreateTemp("syre-mcp-*.json")
	if err != nil {
		return "", err
	}
	defer func() { _ = f.Close() }()
	if err := f.Chmod(0o600); err != nil && !errors.Is(err, errors.ErrUnsupported) {
		_ = os.Remove(f.Name())
		return "", err
	}
	if _, err := f.Write(data); err != nil {
		_ = os.Remove(f.Name())
		return "", err
	}
	return f.Name(), nil
}

// ensureProc starts the CLI process if it is not running (or must restart), and runs
// the initialize handshake.
func (s *claudeSession) ensureProc(ctx context.Context) error {
	s.lifeMu.Lock()
	defer s.lifeMu.Unlock()

	resumed, err := s.startProc(ctx)
	var se *claudeStartError
	if resumed != "" && errors.As(err, &se) && claudeResumeRefused(se.stderr) {
		// claude has no such conversation any more (its transcript went since this
		// session last ran): a new one, whose first prompt replays the chat.
		s.forgetSession(resumed)
		_, err = s.startProc(ctx)
	}
	return err
}

// claudeResumeRefused reports whether a claude process's stderr says it was asked to
// resume a conversation it does not have ("No conversation found with session ID: …").
func claudeResumeRefused(stderr string) bool {
	return strings.Contains(strings.ToLower(stderr), "no conversation found")
}

// forgetSession replaces conversation sid, which claude refused to resume, with a new
// one that has none of the chat, and says so. It does nothing when sid is not the
// conversation still waiting for claude's word (it was forgotten already).
func (s *claudeSession) forgetSession(sid string) {
	s.mu.Lock()
	if sid == "" || s.resumeUnconfirmed != sid || s.sessionID != sid {
		s.mu.Unlock()
		return
	}
	s.sessionID, s.hasTranscript, s.resumeUnconfirmed = ids.UUID(), false, ""
	s.mu.Unlock()
	s.lost.mark()
	s.emit(protocol.AgentChatEvent{Kind: protocol.EventStatus, Status: protocol.ChatStatusStarting,
		Text: "Could not resume the previous Claude session (" + claudeLabel(s.acct) + " has no such conversation); starting a new one."})
}

// startProc is ensureProc's one attempt: resumed is the conversation the process was
// started to resume ("" when it started a new one or a fork). Requires lifeMu.
func (s *claudeSession) startProc(ctx context.Context) (resumed string, err error) {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return "", errors.New("session closed")
	}
	if s.proc != nil && s.needRestart == "" {
		s.mu.Unlock()
		return "", nil
	}
	old := s.proc
	s.proc = nil
	s.procGen++
	gen := s.procGen
	var orphans claudeOrphans
	if old != nil {
		orphans = s.takeOrphansLocked()
	}
	s.needRestart = ""
	args, err := s.argsLocked()
	s.resumeUnconfirmed = ""
	if s.hasTranscript {
		resumed, s.resumeUnconfirmed = s.sessionID, s.sessionID
	}
	s.launchedEffort, s.launchedMode = s.effort, s.mode
	cwd := s.opts.Cwd
	s.mu.Unlock()
	if old != nil {
		old.Kill()
		s.endOrphans(orphans)
	}
	if err != nil {
		return resumed, err
	}

	spec := s.eng.spec(s.acct, cwd, args...)
	spec.Guard = chatGuard(s.opts)
	proc, err := s.eng.launch(ctx, spec)
	if err != nil {
		return resumed, &claudeStartError{notFound: IsNotInstalled(err) || strings.Contains(err.Error(), "executable file not found"), err: err}
	}
	s.mu.Lock()
	s.proc = proc
	s.mu.Unlock()
	go s.readLoop(proc, gen)

	ictx, cancel := context.WithTimeout(ctx, s.eng.initTimeout)
	defer cancel()
	res, err := s.control(ictx, map[string]any{"subtype": "initialize"})
	if err != nil {
		proc.Kill()
		code, stderr := proc.Wait()
		s.mu.Lock()
		if s.proc == proc {
			s.proc = nil // gone: the next attempt starts another
		}
		s.mu.Unlock()
		return resumed, &claudeStartError{exitCode: &code, stderr: stderr, err: err}
	}
	var init struct {
		Mode string `json:"current_permission_mode"`
	}
	_ = unmarshal(res, &init)
	if init.Mode != "" {
		s.mu.Lock()
		if s.mode != protocol.ApprovalModeFullAccess {
			s.mode = claudeFromCLIMode(init.Mode)
		}
		s.mu.Unlock()
	}
	return resumed, nil
}

type claudeStartError struct {
	notFound bool
	exitCode *int
	stderr   string
	err      error
}

func (e *claudeStartError) Error() string { return "claude failed to start: " + e.err.Error() }
func (e *claudeStartError) Unwrap() error { return e.err }

func (s *claudeSession) emitStartError(err error) {
	cerr := &protocol.AgentChatError{Kind: protocol.ErrKindOther, Message: err.Error()}
	var se *claudeStartError
	if errors.As(err, &se) {
		stderr := ccRedact(ccTailLines(se.stderr, 20, 2000), s.acct.Env)
		switch {
		case se.notFound:
			cerr = &protocol.AgentChatError{Kind: protocol.ErrKindNotFound, Message: "claude is not installed on this machine (https://docs.claude.com/en/docs/claude-code/setup)"}
		default:
			kind, retry := claudeClassify(stderr, 0)
			if kind == protocol.ErrKindOther {
				kind = protocol.ErrKindExit
			}
			cerr = &protocol.AgentChatError{Kind: kind, Message: "claude failed to start", ExitCode: se.exitCode, Stderr: stderr, Retryable: retry}
			if se.exitCode != nil && *se.exitCode >= 0 {
				cerr.Message = fmt.Sprintf("claude exited with code %d during startup", *se.exitCode)
			}
		}
	}
	s.emit(protocol.AgentChatEvent{Kind: protocol.EventError, Error: cerr})
}

// write sends one JSON line to the CLI.
func (s *claudeSession) write(v any) error {
	data, err := marshalLine(v)
	if err != nil {
		return err
	}
	s.mu.Lock()
	proc := s.proc
	s.mu.Unlock()
	if proc == nil {
		return errors.New("claude is not running")
	}
	if s.eng.trace != nil {
		s.eng.trace(">", data)
	}
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	_, err = proc.Stdin().Write(append(data, '\n'))
	return err
}

// control sends a control request and waits for its response.
func (s *claudeSession) control(ctx context.Context, req map[string]any) (jsontext.Value, error) {
	id := fmt.Sprintf("syre-%d", s.reqSeq.Add(1))
	ch := make(chan claudeCtlResult, 1)
	s.ctlMu.Lock()
	s.waiters[id] = ch
	s.ctlMu.Unlock()
	defer func() {
		s.ctlMu.Lock()
		delete(s.waiters, id)
		s.ctlMu.Unlock()
	}()
	if err := s.write(map[string]any{"type": "control_request", "request_id": id, "request": req}); err != nil {
		return nil, err
	}
	select {
	case r, ok := <-ch:
		if !ok {
			return nil, errors.New("claude exited")
		}
		if !r.ok {
			return nil, errors.New(r.err)
		}
		return r.response, nil
	case <-ctx.Done():
		return nil, fmt.Errorf("claude did not answer %v: %w", req["subtype"], ctx.Err())
	}
}

func (s *claudeSession) failWaiters() {
	s.ctlMu.Lock()
	defer s.ctlMu.Unlock()
	for id, ch := range s.waiters {
		close(ch)
		delete(s.waiters, id)
	}
}

// Prompt starts a turn.
func (s *claudeSession) Prompt(ctx context.Context, p protocol.AgentChatPrompt) error {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return errors.New("session closed")
	}
	if s.turn != nil {
		s.mu.Unlock()
		return errors.New("a turn is already running")
	}
	restart := s.needRestart
	s.mu.Unlock()
	if restart != "" {
		s.emit(protocol.AgentChatEvent{Kind: protocol.EventStatus, TurnID: p.TurnID, Status: protocol.ChatStatusStarting, Text: "Restarting claude (" + restart + "); the conversation is resumed"})
	}
	if err := s.ensureProc(ctx); err != nil {
		s.emitStartError(err)
		return err
	}
	// After any restart: a conversation that had to be started anew gets the chat's
	// with this prompt.
	history, token := s.lost.history(ctx, s.opts.EngineHistory, p.TurnID, "Claude", s.emit)
	text := withHistory(history, p.Text)
	content := make([]map[string]any, 0, 1+len(p.Attachments))
	var otherFiles []string
	for _, path := range p.Attachments {
		if block, ok := claudeImageBlock(path); ok {
			content = append(content, block)
		} else {
			otherFiles = append(otherFiles, path)
		}
	}
	text = withAttachedFiles(text, otherFiles)
	if text != "" || len(content) == 0 {
		content = append([]map[string]any{{"type": "text", "text": text}}, content...)
	}
	s.mu.Lock()
	if s.turn != nil {
		s.mu.Unlock()
		return errors.New("a turn is already running")
	}
	s.turn = &claudeTurn{id: p.TurnID, history: token, msgText: map[string]string{}, tools: map[string]*protocol.AgentToolCall{}, subOf: map[string]string{}}
	s.lastRejected = nil
	s.mu.Unlock()
	msg := map[string]any{
		"type":               "user",
		"session_id":         "",
		"parent_tool_use_id": nil,
		"message": map[string]any{
			"role":    "user",
			"content": content,
		},
	}
	if err := s.write(msg); err != nil {
		s.mu.Lock()
		s.turn = nil
		s.mu.Unlock()
		return fmt.Errorf("send prompt to claude: %w", err)
	}
	return nil
}

// claudeImageBlock builds an Anthropic base64 image content block for a local image
// attachment within protocol.ChatImageMax (5 MiB). Non-images or oversized files return
// ok=false so the caller falls back to passing the disk path in text (SYR-XA8SV).
func claudeImageBlock(path string) (map[string]any, bool) {
	st, err := os.Stat(path)
	if err != nil || st.IsDir() || st.Size() <= 0 || st.Size() > protocol.ChatImageMax {
		return nil, false
	}
	b, err := os.ReadFile(path)
	if err != nil || len(b) == 0 || int64(len(b)) > protocol.ChatImageMax {
		return nil, false
	}
	mt := strings.Split(http.DetectContentType(b), ";")[0]
	switch mt {
	case "image/png", "image/jpeg", "image/gif", "image/webp":
	default:
		extMT := strings.Split(mime.TypeByExtension(strings.ToLower(filepath.Ext(path))), ";")[0]
		switch extMT {
		case "image/png", "image/jpeg", "image/gif", "image/webp":
			mt = extMT
		default:
			return nil, false
		}
	}
	return map[string]any{
		"type": "image",
		"source": map[string]any{
			"type":       "base64",
			"media_type": mt,
			"data":       base64.StdEncoding.EncodeToString(b),
		},
	}, true
}

// Respond answers a pending permission or question elicitation.
func (s *claudeSession) Respond(_ context.Context, r protocol.AgentChatRespond) error {
	s.mu.Lock()
	p := s.pending[r.ElicitationID]
	if p == nil {
		s.mu.Unlock()
		return fmt.Errorf("no pending elicitation %q", r.ElicitationID)
	}
	// An answer that matches none of the offered options is a client bug, not a
	// rejection: keep the request pending instead of silently denying the tool call.
	if err := claudeValidateAnswer(p, r); err != nil {
		s.mu.Unlock()
		return err
	}
	delete(s.pending, r.ElicitationID)
	turnID := ""
	if s.turn != nil {
		turnID = s.turn.id
	}
	s.mu.Unlock()
	// Report the resolution before answering: once Claude has the answer it may
	// finish the turn at once, and the resolution must not follow turn_end.
	s.emit(protocol.AgentChatEvent{
		Kind:        protocol.EventElicitationOK,
		TurnID:      turnID,
		Text:        r.OptionID,
		Elicitation: &protocol.AgentElicitation{ID: p.id, Kind: p.kind},
	})
	resp := claudePermissionAnswer(p, r)
	return s.write(map[string]any{
		"type": "control_response",
		"response": map[string]any{
			"subtype":    "success",
			"request_id": p.id,
			"response":   resp,
		},
	})
}

// claudeValidateAnswer checks the user's choice against what the elicitation offered.
func claudeValidateAnswer(p *claudePending, r protocol.AgentChatRespond) error {
	if p.kind == protocol.ElicitQuestion {
		if r.OptionID == "" || r.OptionID == "reject" || strings.TrimSpace(r.Text) != "" {
			return nil
		}
		if _, ok := claudeChosenOption(p, r.OptionID); ok {
			return nil
		}
		return fmt.Errorf("unknown option %q for question %s", r.OptionID, p.id)
	}
	switch r.OptionID {
	case "allow_once", "allow", "allow_always", "reject", "reject_once", "reject_always":
		return nil
	}
	return fmt.Errorf("unknown option %q for permission request %s (want allow_once, allow_always or reject)", r.OptionID, p.id)
}

// claudeChosenOption is the label of the option optionID names. A question elicitation
// offers the first question's options (the others are listed in its detail).
func claudeChosenOption(p *claudePending, optionID string) (string, bool) {
	if len(p.questions) == 0 {
		return "", false
	}
	for i, o := range p.questions[0].Options {
		if optionID == fmt.Sprintf("opt_%d", i) {
			return o.Label, true
		}
	}
	return "", false
}

// claudePermissionAnswer builds the can_use_tool response for the user's choice.
func claudePermissionAnswer(p *claudePending, r protocol.AgentChatRespond) map[string]any {
	input := p.input
	if len(input) == 0 {
		input = jsontext.Value("{}")
	}
	if p.kind == protocol.ElicitQuestion {
		if r.OptionID == "reject" {
			return map[string]any{"behavior": "deny", "message": "The user dismissed the question."}
		}
		var in map[string]any
		_ = unmarshal(input, &in)
		if in == nil {
			in = map[string]any{}
		}
		answers := map[string]string{}
		if text := strings.TrimSpace(r.Text); text != "" {
			// One free-form reply, written with every question in view, answers them all.
			for _, q := range p.questions {
				answers[q.Question] = text
			}
		} else if label, ok := claudeChosenOption(p, r.OptionID); ok {
			// The options offered are the first question's: the choice answers that one.
			answers[p.questions[0].Question] = label
		}
		in["answers"] = answers
		return map[string]any{"behavior": "allow", "updatedInput": in}
	}
	switch r.OptionID {
	case "allow_always":
		var perms any
		if len(p.suggestions) > 0 && string(p.suggestions) != "null" {
			perms = p.suggestions
		} else {
			perms = []map[string]any{{
				"type":        "addRules",
				"rules":       []map[string]any{{"toolName": p.toolName}},
				"behavior":    "allow",
				"destination": "session",
			}}
		}
		return map[string]any{"behavior": "allow", "updatedInput": input, "updatedPermissions": perms}
	case "allow_once", "allow":
		return map[string]any{"behavior": "allow", "updatedInput": input}
	default:
		msg := "The user rejected this action."
		if t := strings.TrimSpace(r.Text); t != "" {
			msg += " They said: " + t
		}
		return map[string]any{"behavior": "deny", "message": msg}
	}
}

func (s *claudeSession) turnID() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.turn != nil {
		return s.turn.id
	}
	return ""
}

// Control changes model / effort / approval mode, or cancels the running turn.
func (s *claudeSession) Control(ctx context.Context, c protocol.AgentChatControl) error {
	if c.Cancel {
		if err := s.cancel(ctx); err != nil {
			return err
		}
	}
	var notes []string
	if c.Model != "" {
		s.mu.Lock()
		running := s.proc != nil
		s.mu.Unlock()
		if running {
			cctx, cancel := context.WithTimeout(ctx, claudeCtlTimeout)
			_, err := s.control(cctx, map[string]any{"subtype": "set_model", "model": c.Model})
			cancel()
			if err != nil {
				return fmt.Errorf("set model %q: %w", c.Model, err)
			}
		}
		s.mu.Lock()
		s.model = c.Model
		s.mu.Unlock()
	}
	if c.Effort != "" {
		s.mu.Lock()
		changed := c.Effort != s.effort
		s.effort = c.Effort
		if changed && s.proc != nil && c.Effort != s.launchedEffort {
			s.needRestart = "effort " + c.Effort
			notes = append(notes, "Effort "+c.Effort+" applies from the next message (claude restarts with the conversation resumed)")
		}
		s.mu.Unlock()
	}
	if c.ApprovalMode != "" {
		mode := claudeModeID(c.ApprovalMode)
		s.mu.Lock()
		running := s.proc != nil
		launchedBypass := s.launchedMode == protocol.ApprovalModeFullAccess
		s.mu.Unlock()
		switch {
		case !running:
			s.mu.Lock()
			s.mode = mode
			s.mu.Unlock()
		case mode == protocol.ApprovalModeFullAccess && !launchedBypass:
			// The CLI refuses a live switch into bypass unless it was launched with it.
			s.mu.Lock()
			s.mode = mode
			s.needRestart = "approval mode " + string(mode)
			s.mu.Unlock()
			notes = append(notes, "Full access applies from the next message (claude restarts with the conversation resumed)")
		default:
			cctx, cancel := context.WithTimeout(ctx, claudeCtlTimeout)
			_, err := s.control(cctx, map[string]any{"subtype": "set_permission_mode", "mode": claudeCLIMode(mode)})
			cancel()
			if err != nil {
				return fmt.Errorf("set approval mode %q: %w", mode, err)
			}
			s.mu.Lock()
			s.mode = mode
			s.mu.Unlock()
		}
	}
	for _, n := range notes {
		s.emit(protocol.AgentChatEvent{Kind: protocol.EventStatus, TurnID: s.turnID(), Text: n})
	}
	return nil
}

// cancel interrupts the running turn. Pending permission prompts are denied.
func (s *claudeSession) cancel(ctx context.Context) error {
	s.mu.Lock()
	t := s.turn
	if t == nil || s.proc == nil {
		s.mu.Unlock()
		return nil
	}
	t.cancelled = true
	pend := s.pending
	s.pending = map[string]*claudePending{}
	gen := s.procGen
	s.mu.Unlock()
	for _, p := range pend {
		_ = s.write(map[string]any{
			"type": "control_response",
			"response": map[string]any{
				"subtype": "success", "request_id": p.id,
				"response": map[string]any{"behavior": "deny", "message": "The user cancelled the turn.", "interrupt": true},
			},
		})
		s.emit(protocol.AgentChatEvent{Kind: protocol.EventElicitationOK, TurnID: t.id, Text: "canceled", Elicitation: &protocol.AgentElicitation{ID: p.id, Kind: p.kind}})
	}
	cctx, cancel := context.WithTimeout(ctx, claudeCtlTimeout)
	_, err := s.control(cctx, map[string]any{"subtype": "interrupt"})
	cancel()
	// If the CLI does not wind the turn down, kill it; the next prompt resumes.
	go func() {
		select {
		case <-time.After(s.eng.cancelGrace):
		case <-s.stop:
			return
		}
		s.mu.Lock()
		stuck := s.turn == t && s.procGen == gen && s.proc != nil
		var proc ccProcess
		var orphans claudeOrphans
		if stuck {
			proc = s.proc
			s.proc = nil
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
		return fmt.Errorf("interrupt claude: %w", err)
	}
	return nil
}

// Close terminates the process and waits for it.
func (s *claudeSession) Close() error {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return nil
	}
	s.closed = true
	proc := s.proc
	s.proc = nil
	s.procGen++
	mcp := s.mcpFile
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
	s.failWaiters()
	if mcp != "" {
		_ = os.Remove(mcp)
	}
	return nil
}

// --- Reading the stream ---------------------------------------------------------------

type claudeLine struct {
	Type            string         `json:"type"`
	Subtype         string         `json:"subtype"`
	SessionID       string         `json:"session_id"`
	RequestID       string         `json:"request_id"`
	Request         jsontext.Value `json:"request"`
	Response        jsontext.Value `json:"response"`
	Event           jsontext.Value `json:"event"`
	Message         jsontext.Value `json:"message"`
	ToolUseResult   jsontext.Value `json:"tool_use_result"` // a user line's structured tool result: ClaudeAgentResult for an Agent call
	MCPMeta         jsontext.Value `json:"mcpMeta"`         // MCP server metadata (e.g. claude-artifacts url/title)
	ParentToolUseID *string        `json:"parent_tool_use_id"`
	// Raw is the whole line (system lines only: task events are decoded from it).
	Raw            jsontext.Value `json:"-"`
	Model          string         `json:"model"`
	PermissionMode string         `json:"permissionMode"`

	IsError        bool                 `json:"is_error"`
	Result         string               `json:"result"`
	TerminalReason string               `json:"terminal_reason"`
	StopReason     *string              `json:"stop_reason"`
	Usage          *claudeUsageJSON     `json:"usage"`
	TotalCostUSD   float64              `json:"total_cost_usd"`
	APIErrorStatus *int                 `json:"api_error_status"`
	Errors         []string             `json:"errors"`
	RateLimitInfo  *claudeRateLimitInfo `json:"rate_limit_info"`

	// assistant: synthetic message carrying an API error (e.g. usage limit text)
	IsAPIErrorMessage bool   `json:"is_api_error_message"`
	APIError          string `json:"api_error"`

	// system api_retry
	Attempt     int  `json:"attempt"`
	ErrorStatus *int `json:"error_status"`

	// ai-title / custom-title
	AITitle     string `json:"aiTitle"`
	CustomTitle string `json:"customTitle"`
	Title       string `json:"title"`
}

type claudeUsageJSON struct {
	InputTokens       int64 `json:"input_tokens"`
	OutputTokens      int64 `json:"output_tokens"`
	CacheReadTokens   int64 `json:"cache_read_input_tokens"`
	CacheCreateTokens int64 `json:"cache_creation_input_tokens"`
}

type claudeRateLimitInfo struct {
	Status         string                       `json:"status"`
	ResetsAt       float64                      `json:"resetsAt"`
	RateLimitType  string                       `json:"rateLimitType"`
	Utilization    *float64                     `json:"utilization"`
	IsUsingOverage bool                         `json:"isUsingOverage"`
	UnifiedWindows map[string]claudeUnifiedWind `json:"unifiedWindows"`
}

type claudeUnifiedWind struct {
	Utilization *float64 `json:"utilization"`
	ResetsAt    float64  `json:"resetsAt"`
	Status      string   `json:"status"`
}

type claudeImageSource struct {
	Type      string `json:"type"`
	MediaType string `json:"media_type"`
	Data      string `json:"data"`
	URL       string `json:"url"`
}

type claudeContentBlock struct {
	Type      string             `json:"type"`
	Text      string             `json:"text"`
	ID        string             `json:"id"`
	Name      string             `json:"name"`
	Input     jsontext.Value     `json:"input"`
	ToolUseID string             `json:"tool_use_id"`
	Content   jsontext.Value     `json:"content"`
	IsError   bool               `json:"is_error"`
	ToolName  string             `json:"tool_name"` // tool_reference blocks (ToolSearch results)
	Source    *claudeImageSource `json:"source"`    // image blocks
}

type claudeMessage struct {
	ID      string         `json:"id"`
	Model   string         `json:"model"`
	Content jsontext.Value `json:"content"`
}

func (m claudeMessage) blocks() []claudeContentBlock {
	var bs []claudeContentBlock
	if err := unmarshal(m.Content, &bs); err == nil {
		return bs
	}
	var text string
	if err := unmarshal(m.Content, &text); err == nil && text != "" {
		return []claudeContentBlock{{Type: "text", Text: text}}
	}
	return nil
}

func (s *claudeSession) readLoop(proc ccProcess, gen int) {
	sc := ccLineReader(proc.Stdout())
	for sc.Scan() {
		line := sc.Bytes()
		if len(line) == 0 {
			continue
		}
		if s.eng.trace != nil {
			s.eng.trace("<", line)
		}
		var l claudeLine
		if err := unmarshal(line, &l); err != nil {
			continue // non-JSON noise
		}
		if l.Type == "system" {
			l.Raw = append(jsontext.Value(nil), line...)
		}
		s.mu.Lock()
		current := gen == s.procGen
		s.mu.Unlock()
		if !current {
			continue
		}
		s.handle(&l)
	}
	code, stderr := proc.Wait()
	s.handleExit(gen, code, stderr)
}

func (s *claudeSession) handle(l *claudeLine) {
	switch l.Type {
	case "control_response":
		var r struct {
			Subtype   string         `json:"subtype"`
			RequestID string         `json:"request_id"`
			Response  jsontext.Value `json:"response"`
			Error     string         `json:"error"`
		}
		if unmarshal(l.Response, &r) != nil {
			return
		}
		s.ctlMu.Lock()
		ch := s.waiters[r.RequestID]
		s.ctlMu.Unlock()
		if ch != nil {
			select {
			case ch <- claudeCtlResult{ok: r.Subtype == "success", response: r.Response, err: r.Error}:
			default:
			}
		}
	case "control_request":
		s.handleControlRequest(l)
	case "control_cancel_request":
		s.mu.Lock()
		p := s.pending[l.RequestID]
		delete(s.pending, l.RequestID)
		tid := ""
		if s.turn != nil {
			tid = s.turn.id
		}
		s.mu.Unlock()
		if p != nil {
			s.emit(protocol.AgentChatEvent{Kind: protocol.EventElicitationOK, TurnID: tid, Text: "canceled", Elicitation: &protocol.AgentElicitation{ID: p.id, Kind: p.kind}})
		}
	case "system":
		s.handleSystem(l)
	case "stream_event":
		s.handleStreamEvent(l)
	case "assistant":
		s.handleAssistant(l)
	case "user":
		s.handleUser(l)
	case "result":
		s.handleResult(l)
	case "rate_limit_event":
		s.handleRateLimit(l)
	case "ai-title", "custom-title":
		if title := strings.TrimSpace(cmp.Or(l.CustomTitle, l.AITitle, l.Title)); title != "" {
			s.emit(protocol.AgentChatEvent{Kind: protocol.EventTitle, TurnID: s.turnID(), Text: textutil.EllipsizeBytes(title, 200)})
		}
	}
}

func (s *claudeSession) handleSystem(l *claudeLine) {
	switch l.Subtype {
	case "init":
		s.mu.Lock()
		changed := l.SessionID != "" && l.SessionID != s.sessionID
		if l.SessionID != "" {
			s.sessionID = l.SessionID
		}
		s.hasTranscript = true
		s.resumeUnconfirmed = "" // claude has the conversation
		if l.PermissionMode != "" {
			s.mode = claudeFromCLIMode(l.PermissionMode)
		}
		ev := protocol.AgentChatEvent{Kind: protocol.EventSessionReady, AgentSessionID: s.sessionID, Model: l.Model, Effort: s.effort, ApprovalMode: s.mode}
		if s.turn != nil {
			ev.TurnID = s.turn.id
		}
		s.mu.Unlock()
		if changed {
			s.emit(ev)
		}
	case "status":
		if l.PermissionMode != "" {
			s.mu.Lock()
			s.mode = claudeFromCLIMode(l.PermissionMode)
			s.mu.Unlock()
		}
	case "task_started", "task_progress", "task_updated", "task_notification":
		s.handleTaskEvent(l)
	case "api_retry":
		msg := "claude is retrying the request"
		if l.ErrorStatus != nil {
			msg = fmt.Sprintf("claude is retrying the request (HTTP %d, attempt %d)", *l.ErrorStatus, l.Attempt)
		}
		s.emit(protocol.AgentChatEvent{Kind: protocol.EventStatus, TurnID: s.turnID(), Status: protocol.ChatStatusWorking, Text: msg})
	}
}

// handleTaskEvent maps claude's own task events. Sub-agents (task_type local_agent) become
// EventSubagent: they carry the sub-agent's description, say whether it runs in the
// background (outliving its Task call and the turn), what it does meanwhile, and when it
// ends. Background shells (local_bash) become EventJob (SYR-5N1G2): started with their
// command, ended with their status, exit code and output file when claude says.
func (s *claudeSession) handleTaskEvent(l *claudeLine) {
	var ev struct {
		TaskID       string `json:"task_id"`
		ToolUseID    string `json:"tool_use_id"`
		TaskType     string `json:"task_type"`
		SubagentType string `json:"subagent_type"`
		Description  string `json:"description"`
		Background   bool   `json:"is_backgrounded"`
		Status       string `json:"status"`
		Summary      string `json:"summary"`
		OutputFile   string `json:"output_file"`
		Patch        struct {
			Status     string `json:"status"`
			Background bool   `json:"is_backgrounded"`
		} `json:"patch"`
	}
	if unmarshal(l.Raw, &ev) != nil || ev.TaskID == "" {
		return
	}
	s.mu.Lock()
	if s.agentTasks == nil {
		s.agentTasks = map[string]string{}
	}
	if s.shellTasks == nil {
		s.shellTasks = map[string]string{}
	}
	tid := ""
	if s.turn != nil {
		tid = s.turn.id
	}
	st := cmp.Or(ev.Status, ev.Patch.Status)
	if l.Subtype == "task_started" && ev.TaskType == "local_bash" || l.Subtype != "task_started" && s.shellTasks[ev.TaskID] != "" {
		job := s.shellTaskJob(l.Subtype, ev.TaskID, ev.ToolUseID, ev.Description, st, ev.Summary, ev.OutputFile)
		s.mu.Unlock()
		if job != nil {
			s.emit(protocol.AgentChatEvent{Kind: protocol.EventJob, TurnID: tid, Job: job})
		}
		return
	}
	id := ev.ToolUseID
	if id == "" {
		id = s.agentTasks[ev.TaskID]
	}
	sa := &protocol.AgentSubagent{ID: id}
	switch l.Subtype {
	case "task_started":
		if ev.TaskType != "local_agent" && ev.SubagentType == "" {
			s.mu.Unlock()
			return
		}
		s.agentTasks[ev.TaskID] = id
		sa.Status, sa.Title, sa.TaskID, sa.AgentType, sa.Background = protocol.SubagentRunning, ev.Description, ev.TaskID, ev.SubagentType, ev.Background
	case "task_progress":
		if _, ok := s.agentTasks[ev.TaskID]; !ok {
			s.mu.Unlock()
			return
		}
		sa.Status = protocol.SubagentRunning
		if s.turn == nil {
			// After the turn its lines aren't followed: claude's progress line says what it does.
			sa.Label = ev.Description
		}
	default: // task_updated, task_notification
		if _, ok := s.agentTasks[ev.TaskID]; !ok {
			s.mu.Unlock()
			return
		}
		if taskEnded(st) {
			delete(s.agentTasks, ev.TaskID)
			sa.Status = protocol.SubagentDone
		} else if l.Subtype == "task_updated" && (ev.Background || ev.Patch.Background) {
			sa.Status, sa.TaskID, sa.Background = protocol.SubagentRunning, ev.TaskID, true
		} else {
			s.mu.Unlock()
			return
		}
	}
	s.mu.Unlock()
	if sa.ID == "" {
		return
	}
	s.emit(protocol.AgentChatEvent{Kind: protocol.EventSubagent, TurnID: tid, Subagent: sa})
}

// taskEnded reports a claude task status that ends the task.
func taskEnded(st string) bool {
	switch st {
	case "completed", "failed", "killed", "cancelled", "stopped":
		return true
	}
	return false
}

// claudeExitCode finds the exit code in a task's summary ("… failed with exit code 1").
var claudeExitCode = regexp.MustCompile(`exit code (-?\d+)`)

// shellTaskJob is the job step of a background shell's task event (s.mu held); nil when
// it changes nothing.
func (s *claudeSession) shellTaskJob(subtype, taskID, toolUseID, desc, status, summary, outputFile string) *protocol.AgentJob {
	id := toolUseID
	if id == "" {
		id = s.shellTasks[taskID]
	}
	switch {
	case subtype == "task_started":
		s.shellTasks[taskID] = cmp.Or(id, taskID)
		return &protocol.AgentJob{ToolCallID: id, TaskID: taskID, Kind: protocol.JobShell, Command: textutil.EllipsizeBytes(desc, 2000),
			Background: true, Status: protocol.JobRunning, OutputFile: outputFile}
	case !taskEnded(status):
		if outputFile != "" {
			return &protocol.AgentJob{ToolCallID: id, TaskID: taskID, OutputFile: outputFile}
		}
		return nil
	}
	delete(s.shellTasks, taskID)
	j := &protocol.AgentJob{ToolCallID: id, TaskID: taskID, OutputFile: outputFile}
	if m := claudeExitCode.FindStringSubmatch(summary); m != nil {
		if n, err := strconv.Atoi(m[1]); err == nil {
			j.ExitCode = &n
		}
	}
	switch {
	case status == "killed" || status == "cancelled" || status == "stopped":
		j.Status = protocol.JobKilled
	case status == "failed" || j.ExitCode != nil && *j.ExitCode != 0:
		j.Status = protocol.JobFailed
	default:
		j.Status = protocol.JobDone
	}
	return j
}

func (s *claudeSession) handleStreamEvent(l *claudeLine) {
	parent := ""
	if l.ParentToolUseID != nil {
		parent = *l.ParentToolUseID
	}
	var ev struct {
		Type    string `json:"type"`
		Message struct {
			ID string `json:"id"`
		} `json:"message"`
		Delta struct {
			Type     string `json:"type"`
			Text     string `json:"text"`
			Thinking string `json:"thinking"`
		} `json:"delta"`
	}
	if unmarshal(l.Event, &ev) != nil {
		return
	}
	s.mu.Lock()
	t := s.turn
	if t == nil {
		s.mu.Unlock()
		return
	}
	if ev.Type == "message_start" && parent == "" {
		t.curMsgID = ev.Message.ID
	}
	tid, mid := t.id, t.curMsgID
	s.mu.Unlock()
	if parent != "" {
		// A sub-agent's stream: only its live state needs it (the manager keeps it out of
		// the transcript), so it carries no message id.
		mid = ""
	}
	if ev.Type != "content_block_delta" {
		return
	}
	switch ev.Delta.Type {
	case "text_delta":
		if ev.Delta.Text != "" {
			s.emit(protocol.AgentChatEvent{Kind: protocol.EventMessageDelta, TurnID: tid, MessageID: mid, ParentToolCallID: parent, Text: ev.Delta.Text})
		}
	case "thinking_delta":
		if ev.Delta.Thinking != "" {
			s.emit(protocol.AgentChatEvent{Kind: protocol.EventThoughtDelta, TurnID: tid, MessageID: mid, ParentToolCallID: parent, Text: ev.Delta.Thinking})
		}
	}
}

func (s *claudeSession) handleAssistant(l *claudeLine) {
	var m claudeMessage
	if unmarshal(l.Message, &m) != nil {
		return
	}
	parent := ""
	if l.ParentToolUseID != nil {
		parent = *l.ParentToolUseID
	}
	sub := parent != ""
	// Read the files of edit calls now, before the CLI runs them (SYR-4BX4X).
	var edits map[string]*claudeEdit
	for _, b := range m.blocks() {
		if b.Type != "tool_use" {
			continue
		}
		if e := claudeEditStart(b.Name, b.Input, s.opts.Cwd); e != nil {
			if edits == nil {
				edits = map[string]*claudeEdit{}
			}
			edits[b.ID] = e
		}
	}
	var events []protocol.AgentChatEvent
	s.mu.Lock()
	t := s.turn
	if t == nil {
		s.mu.Unlock()
		return
	}
	for id, e := range edits {
		if t.edits == nil {
			t.edits = map[string]*claudeEdit{}
		}
		t.edits[id] = e
	}
	textAdded := false
	for _, b := range m.blocks() {
		switch b.Type {
		case "text":
			if sub && b.Text != "" {
				// The sub-agent finished a message: back to its own model (live state only).
				events = append(events, protocol.AgentChatEvent{Kind: protocol.EventMessage, TurnID: t.id, ParentToolCallID: parent})
				continue
			}
			if b.Text == "" {
				continue
			}
			if l.IsAPIErrorMessage {
				t.apiErrorText = b.Text // reported by the result as an error, not as a reply
				continue
			}
			t.msgText[m.ID] += b.Text
			textAdded = true
		case "tool_use":
			if b.Name == "TodoWrite" {
				if plan := claudePlan(b.Input); plan != nil {
					events = append(events, protocol.AgentChatEvent{Kind: protocol.EventPlan, TurnID: t.id, Plan: plan})
				}
			}
			tc := claudeToolCall(b.ID, b.Name, b.Input)
			tc.Status = protocol.ToolRunning
			SetFullInput(tc, string(b.Input), claudeInputMax, s.redact)
			t.tools[b.ID] = tc
			if sub {
				t.subOf[b.ID] = parent
			}
			cp := *tc
			// The full input goes once, with the call's start.
			tc.FullInput, tc.FullInputTruncated = "", false
			events = append(events, protocol.AgentChatEvent{Kind: protocol.EventToolCall, TurnID: t.id, ParentToolCallID: parent, ToolCall: &cp})
		}
	}
	if textAdded {
		events = append([]protocol.AgentChatEvent{{Kind: protocol.EventMessage, TurnID: t.id, MessageID: m.ID, Text: t.msgText[m.ID]}}, events...)
	}
	s.mu.Unlock()
	for _, ev := range events {
		s.emit(ev)
	}
}

func (s *claudeSession) handleUser(l *claudeLine) {
	var m claudeMessage
	if unmarshal(l.Message, &m) != nil {
		return
	}
	var events []protocol.AgentChatEvent
	var snaps []pendingSnap
	s.mu.Lock()
	t := s.turn
	if t == nil {
		s.mu.Unlock()
		return
	}
	blocks := m.blocks()
	var mcpMeta jsontext.Value
	if len(l.MCPMeta) > 0 {
		resultCount := 0
		for _, b := range blocks {
			if b.Type == "tool_result" {
				resultCount++
			}
		}
		if resultCount == 1 {
			mcpMeta = l.MCPMeta
		}
	}
	for _, b := range blocks {
		if b.Type != "tool_result" {
			continue
		}
		tc := t.tools[b.ToolUseID]
		if tc == nil {
			tc = &protocol.AgentToolCall{ID: b.ToolUseID, Name: "tool"}
		}
		tc.Status = protocol.ToolCompleted
		if b.IsError {
			tc.Status = protocol.ToolFailed
		}
		rawText, imgs := claudeToolResult(b.Content, tc.Paths, s.opts.Cwd, true)
		if !b.IsError {
			if links := ClaudeToolLinks(tc.Name, b.Content, mcpMeta); len(links) > 0 {
				tc.Links = MergeLinks(tc.Links, links...)
			}
		}
		if tc.Kind == protocol.ToolExecute || tc.Name == "tool" {
			if code, ok := claudeToolExitCode(rawText); ok {
				tc.ExitCode = &code
				if code != 0 {
					tc.Status = protocol.ToolFailed
				}
			}
		}
		tc.Output = textutil.EllipsizeBytes(ccRedact(rawText, s.acct.Env), claudeOutputMax)
		if len(imgs) > 0 {
			tc.Images = mergeImages(tc.Images, imgs...)
		}
		if tc.Name == "Agent" || tc.Name == "Task" {
			if sa := claudeAsyncSubagent(b.ToolUseID, l.ToolUseResult); sa != nil {
				if sa.TaskID != "" {
					if s.agentTasks == nil {
						s.agentTasks = map[string]string{}
					}
					s.agentTasks[sa.TaskID] = b.ToolUseID
				}
				events = append(events, protocol.AgentChatEvent{Kind: protocol.EventSubagent, TurnID: t.id, Subagent: sa})
			}
		}
		delete(t.tools, b.ToolUseID)
		parent := t.subOf[b.ToolUseID]
		delete(t.subOf, b.ToolUseID)
		cp := *tc
		if e := t.edits[b.ToolUseID]; e != nil {
			delete(t.edits, b.ToolUseID)
			if !b.IsError {
				snaps = append(snaps, pendingSnap{len(events), e})
			}
		}
		events = append(events, protocol.AgentChatEvent{Kind: protocol.EventToolCall, TurnID: t.id, ParentToolCallID: parent, ToolCall: &cp})
	}
	s.mu.Unlock()
	for _, p := range snaps {
		events[p.i].ToolCall.Files = p.e.files(s.redact)
	}
	for _, ev := range events {
		s.emit(ev)
	}
}

// claudeAsyncSubagent is the running background sub-agent an Agent (Task) call's result
// launched (ClaudeAgentResult.Async), nil for any other result. It is emitted before the
// call's completed tool card: activity.Chat ends a sub-agent with its call unless it
// already knows the sub-agent runs in the background.
func claudeAsyncSubagent(toolUseID string, result jsontext.Value) *protocol.AgentSubagent {
	var res ClaudeAgentResult
	if len(result) == 0 || unmarshal(result, &res) != nil || !res.Async() {
		return nil
	}
	return &protocol.AgentSubagent{
		ID:         toolUseID,
		TaskID:     res.AgentID,
		Title:      res.Description,
		Status:     protocol.SubagentRunning,
		Background: true,
	}
}

// pendingSnap is an edit whose files are read once the session lock is released.
type pendingSnap struct {
	i int // index of its event
	e *claudeEdit
}

// redact removes the account's secrets and token-looking strings from s.
func (s *claudeSession) redact(v string) string { return ccRedact(v, s.acct.Env) }

// claudeExitCodeRe matches Claude Bash's leading "Exit code N" line (optionally wrapped
// in <tool_use_error>).
var claudeExitCodeRe = regexp.MustCompile(`^(?:<tool_use_error>\s*)?Exit code (-?\d+)(?:\r?\n|$)`)

func claudeToolExitCode(text string) (int, bool) {
	m := claudeExitCodeRe.FindStringSubmatch(strings.TrimLeft(text, " \t\r\n"))
	if m == nil {
		return 0, false
	}
	n, err := strconv.Atoi(m[1])
	return n, err == nil
}

// claudeToolResultText flattens a tool_result content (string or content blocks).
func claudeToolResultText(raw jsontext.Value) string {
	text, _ := claudeToolResult(raw, nil, "", false)
	return text
}

// claudeToolResult extracts text and image references from a tool_result content.
// When a path from paths lies inside cwd, only the path reference is emitted (no bytes).
// Otherwise, when allowInline is true and the block carries base64 data, the image bytes
// are attached for the hub to strip and cache (up to protocol.ChatImageMax).
func claudeToolResult(raw jsontext.Value, paths []string, cwd string, allowInline bool) (string, []protocol.AgentImage) {
	var str string
	if unmarshal(raw, &str) == nil {
		return str, nil
	}
	var bs []claudeContentBlock
	if unmarshal(raw, &bs) != nil {
		return "", nil
	}
	var parts []string
	var imgs []protocol.AgentImage
	imgIdx := 0
	for _, b := range bs {
		switch b.Type {
		case "text":
			parts = append(parts, b.Text)
		case "image":
			path := ""
			if imgIdx < len(paths) {
				path = paths[imgIdx]
			}
			imgIdx++
			mt, data := "", ""
			if b.Source != nil {
				mt = b.Source.MediaType
				if b.Source.Type == "base64" {
					data = b.Source.Data
				}
			}
			inline := allowInline
			if path != "" && cwd != "" && gitutil.PathContains(cwd, path) {
				inline = false // file is inside the session folder: fetch via worker
			}
			if img, ok := inlineImageRef(mt, data, "", path, inline); ok {
				imgs = mergeImages(imgs, img)
			} else {
				parts = append(parts, "[image]")
			}
		case "tool_reference":
			if b.ToolName != "" {
				parts = append(parts, b.ToolName)
			}
		}
	}
	return strings.Join(parts, "\n"), imgs
}

// claudeFailingTerminal lists result terminal_reason values that mean the turn failed.
var claudeFailingTerminal = map[string]bool{
	"blocking_limit": true, "rapid_refill_breaker": true, "prompt_too_long": true,
	"image_error": true, "model_error": true, "api_error": true,
	"malformed_tool_use_exhausted": true, "budget_exhausted": true,
	"structured_output_retry_exhausted": true, "tool_deferred_unavailable": true,
	"turn_setup_failed": true,
}

func (s *claudeSession) handleResult(l *claudeLine) {
	s.mu.Lock()
	t := s.turn
	s.turn = nil
	s.hasTranscript = true
	for id, p := range s.pending { // a finished turn cannot answer prompts any more
		_ = p
		delete(s.pending, id)
	}
	rejected := s.lastRejected
	s.mu.Unlock()

	tid := ""
	cancelled, errored := false, false
	apiErrorText := ""
	if t != nil {
		tid, cancelled, errored, apiErrorText = t.id, t.cancelled, t.errored, t.apiErrorText
	}
	if l.Usage != nil {
		s.emit(protocol.AgentChatEvent{Kind: protocol.EventUsage, TurnID: tid, Usage: &protocol.AgentTokenUsage{
			InputTokens:       l.Usage.InputTokens,
			OutputTokens:      l.Usage.OutputTokens,
			CacheReadTokens:   l.Usage.CacheReadTokens,
			CacheCreateTokens: l.Usage.CacheCreateTokens,
			CostUSD:           l.TotalCostUSD,
		}})
	}
	if t == nil {
		// No turn of Syre's ran (one claude ran on its own, or a turn already ended): there
		// is nothing to end, and a turn end would end the chat's last turn a second time.
		return
	}
	if cancelled || l.TerminalReason == "aborted_streaming" || l.TerminalReason == "aborted_tools" {
		s.lost.settle(t.history) // claude took the prompt before it was stopped
		s.emit(protocol.AgentChatEvent{Kind: protocol.EventTurnEnd, TurnID: tid, StopReason: protocol.StopCanceled})
		return
	}
	failed := l.IsError || (l.Subtype != "" && l.Subtype != "success") || claudeFailingTerminal[l.TerminalReason]
	if !failed {
		// claude took the prompt, and with it the chat's conversation when it carried it.
		s.lost.settle(t.history)
		stop := protocol.StopEndTurn
		if l.StopReason != nil {
			stop = StopReasonOf(*l.StopReason)
		}
		if l.TerminalReason == "max_turns" {
			stop = protocol.StopMaxTurns
		}
		s.emit(protocol.AgentChatEvent{Kind: protocol.EventTurnEnd, TurnID: tid, StopReason: stop})
		return
	}
	if errored {
		return // already reported (e.g. a rejected rate_limit_event)
	}
	s.emit(protocol.AgentChatEvent{Kind: protocol.EventError, TurnID: tid, Error: s.resultError(l, apiErrorText, rejected)})
}

// resultError classifies a failed result.
func (s *claudeSession) resultError(l *claudeLine, apiErrorText string, rejected *protocol.AgentRateLimit) *protocol.AgentChatError {
	text := strings.TrimSpace(strings.Join(append([]string{l.Result}, l.Errors...), "\n"))
	if text == "" {
		text = apiErrorText
	}
	status := 0
	if l.APIErrorStatus != nil {
		status = *l.APIErrorStatus
	}
	kind, retry := claudeClassify(text+" "+l.TerminalReason+" "+l.APIError, status)
	if l.TerminalReason == "blocking_limit" && kind == protocol.ErrKindOther {
		kind = protocol.ErrKindUsageLimit
	}
	msg := textutil.EllipsizeBytes(ccRedact(text, s.acct.Env), 1000)
	if msg == "" {
		msg = "claude reported an error"
		if l.TerminalReason != "" {
			msg += " (" + l.TerminalReason + ")"
		}
	}
	cerr := &protocol.AgentChatError{Kind: kind, Message: msg, Retryable: retry}
	switch kind {
	case protocol.ErrKindAuth:
	case protocol.ErrKindUsageLimit:
		if rejected != nil {
			cerr.Window, cerr.ResetsAt = rejected.Window, rejected.ResetsAt
		} else if ts := claudeParseResetEpoch(text); ts != nil {
			cerr.ResetsAt = ts
		}
		detail := cerr.Message
		cerr.Message = claudeUsageMessage(claudeLabel(s.acct), cerr.Window, cerr.ResetsAt)
		if detail != "" {
			cerr.Message += " (claude: " + detail + ")"
		}
	case protocol.ErrKindRateLimit, protocol.ErrKindExit, protocol.ErrKindNotFound, protocol.ErrKindModel,
		protocol.ErrKindTimeout, protocol.ErrKindProtocol, protocol.ErrKindOther, protocol.ErrKindOOM,
		protocol.ErrKindDiskFull, protocol.ErrKindMissingTool, protocol.ErrKindVerify,
		protocol.ErrKindAgentError, protocol.ErrKindCanceled, protocol.ErrKindLost, protocol.ErrKindConflict,
		protocol.ErrKindStalled, protocol.ErrKindMemoryPressureShed, protocol.ErrKindMigration, protocol.ErrKindPrepare,
		protocol.FailureHostMemoryFull:
	}
	return cerr
}

func (s *claudeSession) handleRateLimit(l *claudeLine) {
	info := l.RateLimitInfo
	if info == nil {
		return
	}
	limits := claudeRateLimits(info)
	s.eng.recordStreamLimits(s.acct.ID, limits)
	tid := s.turnID()
	for i := range limits {
		rl := limits[i]
		s.emit(protocol.AgentChatEvent{Kind: protocol.EventRateLimit, TurnID: tid, RateLimit: &rl})
	}
	if info.Status != "rejected" || info.IsUsingOverage {
		return
	}
	window := info.RateLimitType
	var resets *time.Time
	if info.ResetsAt > 0 {
		ts := time.Unix(int64(info.ResetsAt), 0).UTC()
		resets = &ts
	}
	s.mu.Lock()
	s.lastRejected = &protocol.AgentRateLimit{Window: window, ResetsAt: resets, State: protocol.RateLimitExhausted}
	t := s.turn
	report := t != nil && !t.errored
	if report {
		t.errored = true
	}
	s.mu.Unlock()
	if !report {
		return
	}
	msg := claudeUsageMessage(claudeLabel(s.acct), window, resets)
	s.emit(protocol.AgentChatEvent{Kind: protocol.EventError, TurnID: tid, Error: &protocol.AgentChatError{
		Kind: protocol.ErrKindUsageLimit, Message: msg, Window: window, ResetsAt: resets,
	}})
}

// claudeRateLimits converts a rate_limit_event into windows.
func claudeRateLimits(info *claudeRateLimitInfo) []protocol.AgentRateLimit {
	var out []protocol.AgentRateLimit
	conv := func(window string, util *float64, resetsAt float64, status string) protocol.AgentRateLimit {
		rl := protocol.AgentRateLimit{Window: window, State: claudeLimitState(status)}
		if util != nil {
			pct := *util
			if pct <= 1 {
				pct *= 100
			}
			rl.UsedPercent = pct
		}
		if resetsAt > 0 {
			ts := time.Unix(int64(resetsAt), 0).UTC()
			rl.ResetsAt = &ts
		}
		return rl
	}
	if len(info.UnifiedWindows) > 0 {
		names := make([]string, 0, len(info.UnifiedWindows))
		for n := range info.UnifiedWindows {
			names = append(names, n)
		}
		sort.Strings(names)
		for _, n := range names {
			w := info.UnifiedWindows[n]
			st := w.Status
			if st == "" && n == info.RateLimitType {
				st = info.Status
			}
			out = append(out, conv(n, w.Utilization, w.ResetsAt, st))
		}
		return out
	}
	if info.RateLimitType != "" {
		out = append(out, conv(info.RateLimitType, info.Utilization, info.ResetsAt, info.Status))
	}
	return out
}

func claudeLimitState(status string) protocol.RateLimitState {
	switch status {
	case "allowed":
		return protocol.RateLimitOK
	case "allowed_warning":
		return protocol.RateLimitWarning
	case "rejected":
		return protocol.RateLimitExhausted
	}
	return ""
}

// claudeWindowLabel names a usage window for messages: "weekly", "5-hour", ...
func claudeWindowLabel(w string) string {
	switch w {
	case "five_hour":
		return "5-hour"
	case "seven_day":
		return "weekly"
	case "seven_day_opus":
		return "weekly Opus"
	case "seven_day_sonnet":
		return "weekly Sonnet"
	case "":
		return ""
	}
	return strings.ReplaceAll(w, "_", " ")
}

// claudeUsageMessage is the actionable usage_limit text, e.g.
// "Claude 2 is out of weekly usage until 2026-11-26 23:59 UTC".
func claudeUsageMessage(label, window string, resets *time.Time) string {
	msg := label + " is out of usage"
	if w := claudeWindowLabel(window); w != "" {
		msg = label + " is out of " + w + " usage"
	}
	if resets != nil {
		msg += " until " + resets.UTC().Format("2006-01-02 15:04 MST")
	}
	return msg + "; wait for the reset or use another account."
}

func (s *claudeSession) handleControlRequest(l *claudeLine) {
	var req struct {
		Subtype       string         `json:"subtype"`
		ToolName      string         `json:"tool_name"`
		DisplayName   string         `json:"display_name"`
		Title         string         `json:"title"`
		Description   string         `json:"description"`
		Input         jsontext.Value `json:"input"`
		Suggestions   jsontext.Value `json:"permission_suggestions"`
		BlockedPath   string         `json:"blocked_path"`
		DecisionRsn   string         `json:"decision_reason"`
		ToolUseID     string         `json:"tool_use_id"`
		ActionSummary string         `json:"action_description"`
	}
	if unmarshal(l.Request, &req) != nil {
		return
	}
	if req.Subtype != "can_use_tool" {
		_ = s.write(map[string]any{
			"type": "control_response",
			"response": map[string]any{
				"subtype": "error", "request_id": l.RequestID,
				"error": "syre does not support control request " + req.Subtype,
			},
		})
		return
	}
	tc := claudeToolCall(req.ToolUseID, req.ToolName, req.Input)
	tc.Status = protocol.ToolPending
	p := &claudePending{id: l.RequestID, kind: protocol.ElicitPermission, toolName: req.ToolName, input: req.Input, suggestions: req.Suggestions}
	el := &protocol.AgentElicitation{ID: l.RequestID, Kind: protocol.ElicitPermission, ToolCall: tc}
	if req.ToolName == "AskUserQuestion" {
		if qs := claudeQuestions(req.Input); len(qs) > 0 {
			p.kind = protocol.ElicitQuestion
			p.questions = qs
			el.Kind = protocol.ElicitQuestion
			el.ToolCall = nil
			el.Title = qs[0].Question
			el.AllowText = true
			for i, o := range qs[0].Options {
				el.Options = append(el.Options, protocol.AgentElicitationOption{ID: fmt.Sprintf("opt_%d", i), Label: o.Label, Kind: protocol.OptionChoice})
			}
			if len(qs) > 1 {
				var more []string
				for _, q := range qs[1:] {
					more = append(more, q.Question)
				}
				el.Detail = "Also asked: " + strings.Join(more, " / ")
			}
		}
	}
	if el.Kind == protocol.ElicitPermission {
		if s.opts.FleetTools && !strings.HasPrefix(req.ToolName, "mcp__") {
			_ = s.write(map[string]any{
				"type": "control_response",
				"response": map[string]any{
					"subtype":    "success",
					"request_id": l.RequestID,
					"response": map[string]any{
						"behavior": "deny",
						"message":  orchestratorLocalToolRefusal,
					},
				},
			})
			return
		}
		s.mu.Lock()
		mode := s.mode
		s.mu.Unlock()
		dec, autoOK := workdirAutoApproves(&s.opts, mode, tc, req.Input)
		if protocol.IsFullAccessApproval(mode) || autoOK {
			input := req.Input
			if len(input) == 0 {
				input = jsontext.Value("{}")
			}
			_ = s.write(map[string]any{
				"type": "control_response",
				"response": map[string]any{
					"subtype":    "success",
					"request_id": l.RequestID,
					"response":   map[string]any{"behavior": "allow", "updatedInput": input},
				},
			})
			return
		}
		el.HardStop = dec.HardStop
		el.HardStopReason = dec.HardStopReason
		name := req.DisplayName
		if name == "" {
			name = req.ToolName
		}
		summary := ""
		for _, d := range []string{req.ActionSummary, req.Description, req.Title} {
			if d != "" && d != tc.Title {
				summary = d
				break
			}
		}
		var notes []string
		if req.DecisionRsn != "" {
			notes = append(notes, req.DecisionRsn)
		}
		if req.BlockedPath != "" {
			notes = append(notes, "Outside workspace: "+req.BlockedPath)
		}
		el.Title = tc.Title
		if el.Title == "" {
			el.Title = name
		}
		el.Permission = &protocol.AgentPermission{
			Summary: textutil.EllipsizeBytes(summary, 300),
			Tool:    name,
			Note:    textutil.EllipsizeBytes(strings.Join(notes, " · "), 300),
		}
		el.Options = []protocol.AgentElicitationOption{
			{ID: "allow_once", Label: "Allow", Kind: protocol.OptionAllowOnce},
			{ID: "allow_always", Label: "Always allow", Kind: protocol.OptionAllowAlways},
			{ID: "reject", Label: "Deny", Kind: protocol.OptionRejectOnce},
		}
		protocol.NormalizePermission(el)
	}
	s.mu.Lock()
	s.pending[l.RequestID] = p
	tid, parent := "", ""
	if s.turn != nil {
		tid = s.turn.id
		parent = s.turn.subOf[req.ToolUseID]
	}
	s.mu.Unlock()
	s.emit(protocol.AgentChatEvent{Kind: protocol.EventElicitation, TurnID: tid, ParentToolCallID: parent, Elicitation: el})
}

type claudeQuestion struct {
	Question string `json:"question"`
	Header   string `json:"header"`
	Options  []struct {
		Label       string `json:"label"`
		Description string `json:"description"`
	} `json:"options"`
}

func claudeQuestions(input jsontext.Value) []claudeQuestion {
	var in struct {
		Questions []claudeQuestion `json:"questions"`
	}
	_ = unmarshal(input, &in)
	return in.Questions
}

// claudeOrphans are the sub-agents and background shells of a claude process that is
// gone: they died with it.
type claudeOrphans struct {
	agents []string          // Task tool_use ids
	shells map[string]string // claude task id -> Bash tool_use id
}

// takeOrphansLocked hands over the running sub-agents and background shells of the
// process being dropped. Every path that drops a process (an exit, or a kill of
// Syre's) takes them, so none stays "running". Caller holds s.mu.
func (s *claudeSession) takeOrphansLocked() claudeOrphans {
	o := claudeOrphans{agents: make([]string, 0, len(s.agentTasks)), shells: s.shellTasks}
	for _, id := range s.agentTasks {
		o.agents = append(o.agents, id)
	}
	s.agentTasks, s.shellTasks = nil, nil
	return o
}

// endOrphans reports the end of the orphans' sub-agents (background ones included) and
// background shells (as far as claude tracked them).
func (s *claudeSession) endOrphans(o claudeOrphans) {
	for _, id := range o.agents {
		s.emit(protocol.AgentChatEvent{Kind: protocol.EventSubagent, Subagent: &protocol.AgentSubagent{ID: id, Status: protocol.SubagentDone}})
	}
	for task, id := range o.shells {
		s.emit(protocol.AgentChatEvent{Kind: protocol.EventJob, Job: &protocol.AgentJob{ToolCallID: id, TaskID: task, Status: protocol.JobKilled}})
	}
}

func (s *claudeSession) handleExit(gen, code int, stderr string) {
	s.mu.Lock()
	if gen != s.procGen {
		s.mu.Unlock()
		return // a process we replaced or killed on purpose
	}
	s.proc = nil
	t := s.turn
	s.turn = nil
	s.pending = map[string]*claudePending{}
	closed := s.closed
	rejected := s.lastRejected
	orphans := s.takeOrphansLocked()
	refused := ""
	if claudeResumeRefused(stderr) {
		refused = s.resumeUnconfirmed
	}
	s.mu.Unlock()
	s.failWaiters()
	s.endOrphans(orphans)
	if !closed {
		// A process that was refused its resume: the next prompt starts a new
		// conversation, and replays the chat into it.
		s.forgetSession(refused)
	}
	if closed || t == nil {
		return // idle exit: the next Prompt restarts with --resume
	}
	if t.cancelled {
		s.emit(protocol.AgentChatEvent{Kind: protocol.EventTurnEnd, TurnID: t.id, StopReason: protocol.StopCanceled})
		return
	}
	if t.errored {
		return
	}
	tail := ccRedact(ccTailLines(stderr, 20, 2000), s.acct.Env)
	kind, retry := claudeClassify(tail+"\n"+t.apiErrorText, 0)
	cerr := &protocol.AgentChatError{Kind: kind, Message: fmt.Sprintf("claude exited with code %d", code), ExitCode: &code, Stderr: tail, Retryable: retry}
	switch kind {
	case protocol.ErrKindOther:
		cerr.Kind = protocol.ErrKindExit
		if first := strings.TrimSpace(ccTailLines(tail, 1, 300)); first != "" {
			cerr.Message += ": " + first
		}
	case protocol.ErrKindAuth:
	case protocol.ErrKindUsageLimit:
		if rejected != nil {
			cerr.Window, cerr.ResetsAt = rejected.Window, rejected.ResetsAt
		}
	case protocol.ErrKindRateLimit, protocol.ErrKindExit, protocol.ErrKindNotFound, protocol.ErrKindModel,
		protocol.ErrKindTimeout, protocol.ErrKindProtocol, protocol.ErrKindOOM, protocol.ErrKindDiskFull,
		protocol.ErrKindMissingTool, protocol.ErrKindVerify, protocol.ErrKindAgentError,
		protocol.ErrKindCanceled, protocol.ErrKindLost, protocol.ErrKindConflict, protocol.ErrKindStalled,
		protocol.ErrKindMemoryPressureShed, protocol.ErrKindMigration, protocol.ErrKindPrepare, protocol.FailureHostMemoryFull:
	}
	s.emit(protocol.AgentChatEvent{Kind: protocol.EventError, TurnID: t.id, Error: cerr})
}

// --- Classification ---------------------------------------------------------------------

// claudeClassify maps error text (and an HTTP status when known) to an error kind.
func claudeClassify(text string, status int) (kind protocol.ErrorKind, retryable bool) {
	if status == 401 || status == 403 {
		return protocol.ErrKindAuth, false
	}
	if k := digest.ClassifyText(text); k != "" {
		return k, k == protocol.ErrKindRateLimit
	}
	switch status {
	case 429, 529, 503:
		return protocol.ErrKindRateLimit, true
	case 404:
		return protocol.ErrKindModel, false
	}
	t := strings.ToLower(text)
	if strings.Contains(t, "please run /login") || strings.Contains(t, "run claude auth login") {
		return protocol.ErrKindAuth, false
	}
	return protocol.ErrKindOther, false
}

// claudeParseResetEpoch extracts a "…|<epoch>" reset time from the legacy
// "Claude AI usage limit reached|1700000000" text.
func claudeParseResetEpoch(text string) *time.Time {
	i := strings.LastIndexByte(text, '|')
	if i < 0 {
		return nil
	}
	n, err := strconv.ParseInt(strings.TrimSpace(text[i+1:]), 10, 64)
	if err != nil || n < 1_000_000_000 {
		return nil
	}
	ts := time.Unix(n, 0).UTC()
	return &ts
}

// --- Tool calls --------------------------------------------------------------------------

func claudeToolCall(id, name string, input jsontext.Value) *protocol.AgentToolCall {
	var in map[string]any
	_ = unmarshal(input, &in)
	str := func(k string) string {
		if v, ok := in[k].(string); ok {
			return v
		}
		return ""
	}
	tc := &protocol.AgentToolCall{ID: id, Name: name, Kind: protocol.ToolOther, Input: TruncateJSON(string(input), claudeInputMax)}
	firstLine := func(s string) string {
		s = strings.TrimSpace(s)
		if i := strings.IndexByte(s, '\n'); i >= 0 {
			s = s[:i] + " …"
		}
		return textutil.EllipsizeBytes(s, 200)
	}
	path := str("file_path")
	if path == "" {
		path = str("notebook_path")
	}
	if path != "" {
		tc.Paths = []string{path}
	}
	switch name {
	case "Bash", "PowerShell":
		tc.Kind, tc.Title = protocol.ToolExecute, "Run: "+firstLine(str("command"))
	case "Read":
		tc.Kind, tc.Title = protocol.ToolRead, "Read: "+path
	case "Write":
		tc.Kind, tc.Title = protocol.ToolEdit, "Write: "+path
	case "Edit", "MultiEdit", "NotebookEdit":
		tc.Kind, tc.Title = protocol.ToolEdit, "Edit: "+path
	case "Glob", "Grep":
		tc.Kind, tc.Title = protocol.ToolSearch, "Search: "+firstLine(str("pattern"))
		if p := str("path"); p != "" {
			tc.Paths = []string{p}
		}
	case "WebFetch":
		tc.Kind, tc.Title = protocol.ToolFetch, "Fetch: "+str("url")
	case "WebSearch":
		tc.Kind, tc.Title = protocol.ToolFetch, "Search the web: "+firstLine(str("query"))
	case "Task", "Agent":
		tc.Kind, tc.Title = protocol.ToolThink, "Agent: "+firstLine(str("description"))
	case "TodoWrite":
		tc.Kind, tc.Title = protocol.ToolThink, "Update plan"
	default:
		if strings.HasPrefix(name, "mcp__") {
			parts := strings.SplitN(strings.TrimPrefix(name, "mcp__"), "__", 2)
			if len(parts) == 2 {
				if parts[0] == "claude-artifacts" {
					if title := firstLine(str("title")); title != "" {
						tc.Title = "Artifact: " + title
					}
				}
				if tc.Title == "" {
					tc.Title = parts[0] + ": " + parts[1]
				}
			}
		}
		if tc.Title == "" {
			tc.Title = name
		}
	}
	return tc
}

func claudePlan(input jsontext.Value) []protocol.AgentPlanItem {
	var in struct {
		Todos []struct {
			Content string `json:"content"`
			Status  string `json:"status"`
		} `json:"todos"`
	}
	if unmarshal(input, &in) != nil || len(in.Todos) == 0 {
		return nil
	}
	out := make([]protocol.AgentPlanItem, 0, len(in.Todos))
	for _, t := range in.Todos {
		out = append(out, protocol.AgentPlanItem{Text: t.Content, Status: PlanStatus(t.Status)})
	}
	return out
}

// --- Approval modes -------------------------------------------------------------------

// claudeModeID normalizes a Syre approval mode id into one of the four canonical
// Syre modes ("plan", "ask", "auto", "full-access"), defaulting to "auto".
func claudeModeID(id protocol.ApprovalMode) protocol.ApprovalMode {
	return protocol.NormalizeApprovalMode(id)
}

// claudeFromCLIMode maps a permission mode reported by the claude CLI back to
// its canonical Syre approval mode.
func claudeFromCLIMode(cliMode string) protocol.ApprovalMode {
	switch strings.ToLower(strings.TrimSpace(cliMode)) {
	case "plan":
		return protocol.ApprovalModePlan
	case "default", "ask":
		return protocol.ApprovalModeAsk
	case "bypasspermissions", "full-access":
		return protocol.ApprovalModeFullAccess
	case "auto", "acceptedits", "dontask":
		return protocol.ApprovalModeAuto
	default:
		return protocol.NormalizeApprovalMode(protocol.ApprovalMode(cliMode))
	}
}

// claudeOrchestratorDisallowed are the Claude tools an Orchestrator chat is started
// without: those that run a command or write a file on its machine.
const claudeOrchestratorDisallowed = "Bash,PowerShell,Edit,MultiEdit,Write,NotebookEdit"

// claudeCLIMode maps a canonical Syre approval mode id to claude's --permission-mode value.
func claudeCLIMode(id protocol.ApprovalMode) string {
	switch protocol.NormalizeApprovalMode(id) {
	case protocol.ApprovalModePlan:
		return "plan"
	case protocol.ApprovalModeAsk:
		return "default"
	case protocol.ApprovalModeFullAccess:
		return "bypassPermissions"
	case protocol.ApprovalModeAuto:
	}
	return "auto"
}

// claudeApprovalModes are Syre's four canonical approval modes for Claude, risk-ordered.
func claudeApprovalModes() []protocol.AgentApprovalMode {
	return []protocol.AgentApprovalMode{
		{ID: protocol.ApprovalModePlan, Label: "Plan", Description: "Read-only planning and exploration; no file edits or mutating commands.", Risk: 1, Icon: protocol.ApprovalIconEye},
		{ID: protocol.ApprovalModeAsk, Label: "Ask", Description: "Strict human gate: asks before file edits and commands.", Risk: 2, Icon: protocol.ApprovalIconShield},
		{ID: protocol.ApprovalModeAuto, Label: "Auto", Description: "Claude's built-in auto mode: approves routine actions and asks on risky ones.", Risk: 3, Icon: protocol.ApprovalIconShieldCheck},
		{ID: protocol.ApprovalModeFullAccess, Label: "Full access", Description: "Auto-approve every tool request without asking.", Risk: 4, Icon: protocol.ApprovalIconShieldAlert},
	}
}

// claudeScratchName is the project directory name claude uses for a cwd (exported for
// tests that clean up transcripts).
// claudeTranscriptExists reports whether the account has a stored conversation
// sessionID for cwd (claude keeps them in <config dir>/projects/<encoded cwd>/<id>.jsonl).
// When the location can't be determined it assumes the transcript exists (resume as before).
func claudeTranscriptExists(acct Account, cwd, sessionID string) bool {
	path := claudeTranscriptPath(acct, cwd, sessionID)
	if path == "" {
		return true
	}
	_, err := os.Stat(path)
	return err == nil
}

// claudeTranscriptPath is where the account stores conversation sessionID for cwd
// ("" when it can't be determined).
func claudeTranscriptPath(acct Account, cwd, sessionID string) string {
	if cwd == "" || sessionID == "" {
		return ""
	}
	cfg := acct.Env["CLAUDE_CONFIG_DIR"]
	if cfg == "" {
		cfg = os.Getenv("CLAUDE_CONFIG_DIR")
	}
	if cfg == "" {
		home, err := os.UserHomeDir()
		if err != nil || home == "" {
			return ""
		}
		cfg = filepath.Join(home, ".claude")
	}
	return filepath.Join(cfg, "projects", claudeProjectDirName(cwd), sessionID+".jsonl")
}

// Discard deletes a forked side-conversation session's stored transcript (Discarder),
// so it doesn't linger in claude --resume. Only forks are ever discarded.
func (e *claudeEngine) Discard(acct Account, opts protocol.AgentChatOpen, agentSessionID string) error {
	if opts.ForkFrom == "" || agentSessionID == "" || agentSessionID == opts.ForkFrom {
		return nil
	}
	path := claudeTranscriptPath(acct, opts.Cwd, agentSessionID)
	if path == "" {
		return nil
	}
	if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return nil
}

func claudeProjectDirName(cwd string) string {
	if r, err := filepath.EvalSymlinks(cwd); err == nil {
		cwd = r
	}
	var b strings.Builder
	for _, r := range cwd {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') {
			b.WriteRune(r)
		} else {
			b.WriteByte('-')
		}
	}
	return b.String()
}

// ProcessID is the claude process id, 0 while none runs (ProcessIDer).
func (s *claudeSession) ProcessID() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	if p, ok := s.proc.(interface{ pid() int }); ok {
		return p.pid()
	}
	return 0
}

// Suspend freezes the claude process tree (Suspender).
func (s *claudeSession) Suspend() error {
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

// Resume thaws the claude process tree (Suspender).
func (s *claudeSession) Resume() error {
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
