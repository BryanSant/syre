package chat

// Probe: capabilities of an ACP account without sending a prompt. initialize + session/new
// in a scratch directory give the version, auth methods, models with efforts and modes;
// the probe session is closed (session/close where supported) and the files it left in
// the CLI's home are removed. Results are cached for acpProbeTTL.

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json/jsontext"
	"errors"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/scratch"
)

type acpProbeEntry struct {
	mu  sync.Mutex
	at  time.Time
	res protocol.AgentAccount
}

func probeKey(acct Account) string {
	h := sha256.New()
	h.Write([]byte(acct.ID + "\x00" + acct.Binary + "\x00" + strings.Join(acct.ArgsPrefix, "\x01")))
	keys := make([]string, 0, len(acct.Env))
	for k := range acct.Env {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		h.Write([]byte("\x00" + k + "=" + acct.Env[k]))
	}
	return hex.EncodeToString(h.Sum(nil))
}

// Probe reports the account's capabilities (cached for a few minutes; concurrent probes of
// one account share a single run).
func (e *acpEngine) Probe(ctx context.Context, acct Account) protocol.AgentAccount {
	key := probeKey(acct)
	e.probeMu.Lock()
	ent := e.probes[key]
	if ent == nil {
		ent = &acpProbeEntry{}
		e.probes[key] = ent
	}
	e.probeMu.Unlock()

	ent.mu.Lock()
	defer ent.mu.Unlock()
	ttl := acpProbeTTL
	if accountKeychainLogin(acct) {
		// Each probe starts the CLI, which reads its login from the Keychain (SYR-SXR52).
		ttl = acpKeychainProbeTTL
	}
	if !ent.at.IsZero() && time.Since(ent.at) < ttl {
		return e.withUsage(ctx, acct, key, ent.res)
	}
	res := e.probe(ctx, acct)
	// Only healthy results are cached: a logged-out or failing account is re-probed on the
	// next call, so a fresh login shows up immediately.
	if ctx.Err() == nil && res.Auth.State == protocol.AuthOK {
		ent.at, ent.res = time.Now(), res
	} else {
		ent.at = time.Time{}
	}
	return e.withUsage(ctx, acct, key, res)
}

func (e *acpEngine) baseAccount(acct Account) protocol.AgentAccount {
	label := acct.Label
	if label == "" {
		label = e.ad.Label
	}
	id := acct.ID
	if id == "" {
		id = e.ad.Agent
	}
	return protocol.AgentAccount{
		ID: id, Agent: e.ad.Agent, Label: label,
		Auth:            protocol.AgentAuthStatus{State: protocol.AuthUnknown},
		Approvals:       e.ad.modes(),
		DefaultApproval: e.ad.DefaultApproval,
		UsageNote:       e.ad.UsageNote,
		ChatSupported:   true,
		Fork:            e.ad.ForkMethod != "",
		CheckedAt:       time.Now(),
	}
}

func (e *acpEngine) probe(ctx context.Context, acct Account) protocol.AgentAccount {
	out := e.baseAccount(acct)
	defer pruneNewProbeDirs(acct)()

	// Optional cheap CLI status check, in parallel with the ACP handshake.
	type status struct {
		state         protocol.AuthState
		email, detail string
	}
	var stCh chan status
	if e.ad.statusCheck != nil {
		stCh = make(chan status, 1)
		go func() {
			st, em, d := e.ad.statusCheck(ctx, acct)
			stCh <- status{st, em, d}
		}()
	}

	// Agents whose initialize carries no version get it from --version.
	var verCh chan string
	if len(e.ad.VersionArgs) > 0 {
		verCh = make(chan string, 1)
		go func() {
			v, _, _ := RunQuick(ctx, e.binary(acct), append(append([]string{}, acct.ArgsPrefix...), e.ad.VersionArgs...), acct.Env, 10*time.Second)
			verCh <- strings.TrimSpace(strings.SplitN(strings.TrimSpace(v), "\n", 2)[0])
		}()
	}

	res, init, err := e.probeACP(ctx, acct)
	if init != nil {
		out.Version = init.version()
		out.Fork = out.Fork || init.AgentCapabilities.SessionCapabilities.Fork.set
		e.recordTerminalAuth(acct, init)
	}
	if verCh != nil {
		if v := <-verCh; out.Version == "" && len(v) < 80 {
			out.Version = v
		}
	}
	if err == nil {
		out.Auth = protocol.AgentAuthStatus{State: protocol.AuthOK}
		e.fillFromSession(&out, res)
	} else {
		ce := errContext{ad: e.ad, acct: acct, init: init, phase: "probe"}.classifyPlain(err)
		switch ce.Kind {
		case protocol.ErrKindAuth:
			out.Auth = protocol.AgentAuthStatus{State: protocol.AuthLoggedOut, Detail: ce.Message}
		case protocol.ErrKindNotFound:
			out.Auth = protocol.AgentAuthStatus{State: protocol.AuthUnknown, Detail: ce.Message}
			out.ChatSupported = false
		case protocol.ErrKindUsageLimit, protocol.ErrKindRateLimit, protocol.ErrKindExit, protocol.ErrKindModel,
			protocol.ErrKindTimeout, protocol.ErrKindProtocol, protocol.ErrKindOther, protocol.ErrKindOOM,
			protocol.ErrKindDiskFull, protocol.ErrKindMissingTool, protocol.ErrKindVerify,
			protocol.ErrKindAgentError, protocol.ErrKindCanceled, protocol.ErrKindLost, protocol.ErrKindConflict,
			protocol.ErrKindStalled, protocol.ErrKindMemoryPressureShed, protocol.ErrKindMigration, protocol.ErrKindPrepare,
			protocol.FailureHostMemoryFull, "":
			out.Auth = protocol.AgentAuthStatus{State: protocol.AuthUnknown, Detail: ce.Message}
		}
		if len(e.ad.FallbackModels) > 0 {
			out.Models, out.ModelsSource = e.ad.FallbackModels, protocol.ModelsFallback
		}
	}
	if stCh != nil {
		st := <-stCh
		switch {
		case st.state == protocol.AuthLoggedOut && out.Auth.State != protocol.AuthLoggedOut:
			// The CLI says logged out; a session/new that still worked means a cached
			// credential is about to fail. Trust the explicit status.
			out.Auth = protocol.AgentAuthStatus{State: protocol.AuthLoggedOut, Detail: cmp.Or(st.detail, "Not logged in")}
		case st.state == protocol.AuthOK && out.Auth.State == protocol.AuthUnknown:
			out.Auth.State = protocol.AuthOK
		}
		if out.Auth.State == protocol.AuthOK && st.email != "" {
			out.Auth.Email = st.email
		}
	}
	if out.Auth.State == protocol.AuthOK && out.Auth.Method == "" {
		out.Auth.Method = protocol.AuthOAuth
	}
	out.CheckedAt = time.Now()
	return out
}

// fillFromSession maps models, the default model and plan details from session/new.
func (e *acpEngine) fillFromSession(out *protocol.AgentAccount, res *acpSessionResult) {
	cat := buildCatalog(res)
	if len(cat.Entries) > 0 {
		out.Models, out.ModelsSource, out.DefaultModel = cat.Models(), protocol.ModelsDiscovered, cat.CurrentModel
	} else if len(e.ad.FallbackModels) > 0 {
		out.Models, out.ModelsSource = e.ad.FallbackModels, protocol.ModelsFallback
		for _, m := range e.ad.FallbackModels {
			if m.IsDefault {
				out.DefaultModel = m.ID
			}
		}
	}
	// agy reports the subscription tier in session/new _meta.antigravity.tier.name.
	var meta struct {
		Antigravity struct {
			Tier struct {
				Name string `json:"name"`
			} `json:"tier"`
		} `json:"antigravity"`
	}
	if len(res.Meta) > 0 && unmarshal(res.Meta, &meta) == nil && meta.Antigravity.Tier.Name != "" {
		out.Plan = meta.Antigravity.Tier.Name
	}
}

// probeACP runs initialize + session/new in a scratch dir and tears everything down: the
// agent's process tree, then its session files, then the dir, on every return path. What
// a syred stopped mid-probe leaves, the next syred's scratch.Own removes.
func (e *acpEngine) probeACP(ctx context.Context, acct Account) (*acpSessionResult, *acpInitResult, error) {
	dir, err := scratch.MkdirTemp(acpProbePrefix + e.ad.Agent + "-")
	if err != nil {
		return nil, nil, err
	}
	defer os.RemoveAll(dir)
	defer e.ad.removeProbeDirs(acct, dir)

	// Mark probe subprocesses as managed so global user hooks (e.g. Claude/Grok Stop hooks)
	// never record capability probes as external user sessions.
	probeAcct := acct
	probeEnv := make(map[string]string, len(acct.Env)+1)
	for k, v := range acct.Env {
		probeEnv[k] = v
	}
	probeEnv["SYRE_TASK_ID"] = "syre-probe"
	probeAcct.Env = probeEnv

	// Agent requests during a probe (none expected) are refused.
	var self atomic.Pointer[acpConn]
	conn, err := e.start(ctx, probeAcct, dir, acpLaunch{}, nil, func(method string, id jsontext.Value, _ jsontext.Value) {
		if c := self.Load(); c != nil && id != nil {
			_ = c.rpc.ReplyError(id, rpcMethodNotFound, "Method not found: "+method)
		}
	})
	if conn == nil {
		return nil, nil, err
	}
	self.Store(conn)
	// Before the directory goes (deferred above): a process of the agent's tree that
	// still runs may hold files in it.
	defer conn.killTree()
	if err != nil {
		return nil, &conn.init, &probeErr{err: err, conn: conn}
	}
	sctx, cancel := context.WithTimeout(ctx, acpSessionTimeout)
	defer cancel()
	var res acpSessionResult
	if err := conn.rpc.Call(sctx, "session/new", map[string]any{"cwd": dir, "mcpServers": []any{}}, &res); err != nil {
		return nil, &conn.init, &probeErr{err: err, conn: conn}
	}
	if res.SessionID != "" {
		if conn.init.AgentCapabilities.SessionCapabilities.Close.set {
			cctx, ccancel := context.WithTimeout(ctx, 5*time.Second)
			_ = conn.rpc.Call(cctx, "session/close", map[string]any{"sessionId": res.SessionID}, nil)
			ccancel()
		}
		conn.killTree()
		e.ad.removeSessionFiles(acct, res.SessionID, dir)
		_ = e.ad.deleteSession(ctx, acct, res.SessionID, dir) // best effort, as removeSessionFiles is
	}
	return &res, &conn.init, nil
}

// probeErr keeps the process so classification can read its exit code and stderr.
type probeErr struct {
	err  error
	conn *acpConn
}

func (p *probeErr) Error() string { return p.err.Error() }
func (p *probeErr) Unwrap() error { return p.err }

// classifyPlain classifies a probe error, using the probe process when available.
func (ec errContext) classifyPlain(err error) *protocol.AgentChatError {
	var pe *probeErr
	if errors.As(err, &pe) && pe.conn != nil {
		ec.proc = pe.conn.proc
		return ec.classify(pe.err)
	}
	return ec.classify(err)
}

// recordTerminalAuth stores the safe login subcommand arguments advertised by an ACP
// agent's _meta["terminal-auth"] when the advertised command matches the account's own
// binary (never an arbitrary program).
func (e *acpEngine) recordTerminalAuth(acct Account, init *acpInitResult) {
	if init == nil {
		return
	}
	wantBase := filepath.Base(e.binary(acct))
	for _, m := range init.AuthMethods {
		cmd, args, ok := m.terminalAuthParts()
		if !ok || len(args) == 0 {
			continue
		}
		if wantBase != "" && filepath.Base(cmd) != wantBase {
			continue
		}
		cp := append([]string(nil), args...)
		e.probeMu.Lock()
		if e.terminalAuth == nil {
			e.terminalAuth = map[string][]string{}
		}
		e.terminalAuth[probeKey(acct)] = cp
		e.probeMu.Unlock()
		return
	}
}

// TerminalAuthArgs returns the login arguments advertised via ACP _meta["terminal-auth"]
// during the most recent probe of acct, if any.
func (e *acpEngine) TerminalAuthArgs(acct Account) ([]string, bool) {
	e.probeMu.Lock()
	defer e.probeMu.Unlock()
	args, ok := e.terminalAuth[probeKey(acct)]
	if !ok || len(args) == 0 {
		return nil, false
	}
	return append([]string(nil), args...), true
}

// ForceDeviceCodeArgs returns args with --web-flow removed and --device-code appended
// if not already present (used for Copilot login).
func ForceDeviceCodeArgs(args []string) []string {
	out := make([]string, 0, len(args)+1)
	hasDeviceCode := false
	for _, a := range args {
		if a == "--web-flow" {
			continue
		}
		if a == "--device-code" {
			hasDeviceCode = true
		}
		out = append(out, a)
	}
	if !hasDeviceCode {
		out = append(out, "--device-code")
	}
	return out
}
