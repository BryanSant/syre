package worker

import (
	"cmp"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/worker/chat"
	"github.com/BryanSant/syre/internal/worker/procs"
	"github.com/BryanSant/syre/internal/worker/shells"
)

// Observed session Adopt & Chat Release on the daemon (SYR-JN03G, SYR-HY0DX).

const (
	defaultAdoptStopGrace = 5 * time.Second
	maxAdoptStopGrace     = 30 * time.Second
	adoptLockWait         = 2 * time.Second
)

// adoptKiller is replaced in tests so Adopt tests never signal real OS processes.
var adoptKiller = shells.OSKiller

// adoptProcTable is replaced in tests to simulate process table lookups.
var adoptProcTable = readProcTable

// AdoptEligibleAgent reports whether agent supports adopting an observed CLI session
// into a managed Syre Agent Chat by resuming its AgentSessionID.
func AdoptEligibleAgent(agent string) (bool, string) {
	switch strings.ToLower(strings.TrimSpace(agent)) {
	case "claude", "codex", "grok", "agy", "copilot", "muse", "mock":
		return true, ""
	case "cursor":
		return false, "Cursor CLI chats use a separate store from Cursor ACP and cannot be adopted yet."
	default:
		return false, fmt.Sprintf("%s does not support adopting observed sessions.", cmp.Or(agent, "This agent"))
	}
}

// IsIDEClient reports whether an observed session's client_name belongs to an IDE or
// desktop host whose process Syre must never signal or terminate.
func IsIDEClient(client string) bool {
	c := strings.ToLower(strings.TrimSpace(client))
	if c == "" {
		return false
	}
	return strings.HasPrefix(c, "vscode") ||
		strings.Contains(c, "desktop") ||
		strings.Contains(c, "cowork") ||
		strings.Contains(c, "ide")
}

// InspectForAdopt performs a fresh poll and returns the live PID, lock, status, and
// active-job counts for extID.
func (o *observedSessions) InspectForAdopt(ctx context.Context, extID string) protocol.ObservedAdoptResult {
	if o == nil {
		return protocol.ObservedAdoptResult{ExternalID: extID}
	}
	o.Poll(ctx)
	o.mu.Lock()
	defer o.mu.Unlock()
	res := protocol.ObservedAdoptResult{ExternalID: extID}
	if known, ok := o.known[extID]; ok {
		res.Agent = known.Agent
		res.Account = known.Account
		res.Cwd = known.Cwd
		res.Model = known.Model
		res.Client = known.Client
	}
	if st := o.findState(extID); st != nil {
		res.Agent = cmp.Or(st.p.Agent, res.Agent)
		res.Account = cmp.Or(st.p.Account, res.Account)
		res.Cwd = cmp.Or(st.p.Cwd, res.Cwd)
		res.Model = cmp.Or(st.p.Model, res.Model)
		res.Client = cmp.Or(st.p.Client, res.Client)
		res.Live = st.live
		res.PID = st.pid
		res.Status = st.p.Status
		if st.live && st.pid == 0 {
			res.LockHeld = true
		}
	} else {
		res.Status = protocol.ChatStatusDone
	}
	if sj := o.jobs[extID]; sj != nil {
		active := 0
		for _, id := range sj.order {
			if j := sj.jobs[id]; j != nil && !j.job.Finished() {
				active++
			}
		}
		if sj.shells.Busy > 0 {
			active += sj.shells.Busy
		}
		res.ActiveJobs = active
	}
	res.CanStop = res.Live && res.PID > 0 && !IsIDEClient(res.Client)
	return res
}

// handleObservedAdopt inspects an observed session and, when safe or forced on a
// standalone CLI PID, stops the process (if live), waits for lock release, and marks
// the session managed so Syre can resume it exclusively.
func (d *Daemon) handleObservedAdopt(ctx context.Context, req protocol.ObservedAdoptRequest) protocol.ObservedAdoptResult {
	obs := d.observed()
	res := protocol.ObservedAdoptResult{ExternalID: req.ExternalID, Agent: req.Agent}
	if obs != nil {
		res = obs.InspectForAdopt(ctx, req.ExternalID)
		if res.Agent == "" {
			res.Agent = req.Agent
		}
	}
	if ok, why := AdoptEligibleAgent(res.Agent); !ok {
		res.OK = false
		res.Reason = why
		return res
	}
	if !res.Live && !res.LockHeld {
		if obs != nil {
			obs.MarkManaged(res.Agent, req.ExternalID)
		}
		res.OK = true
		return res
	}
	if !req.ForceStop {
		res.OK = false
		switch {
		case IsIDEClient(res.Client):
			res.CanStop = false
			res.Reason = fmt.Sprintf("This session is open in %s. Close it there first, then click Adopt.", res.Client)
		case !res.CanStop:
			res.Reason = "This session is still locked by another process whose PID could not be identified. Close it in its app or terminal first, then click Adopt."
		case res.Status == protocol.ChatStatusWorking || res.Status == protocol.ChatStatusNeedsYou || res.ActiveJobs > 0:
			res.Reason = fmt.Sprintf("This session is currently active (PID %d).", res.PID)
		default:
			res.Reason = fmt.Sprintf("This session is still open in a terminal process (PID %d).", res.PID)
		}
		return res
	}
	if !res.CanStop {
		res.OK = false
		if IsIDEClient(res.Client) {
			res.Reason = fmt.Sprintf("This session is open in %s. Close it there first, then click Adopt.", res.Client)
		} else {
			res.Reason = "Close this session in its app or terminal first, then click Adopt."
		}
		return res
	}
	grace := time.Duration(req.StopGraceS) * time.Second
	if grace <= 0 {
		grace = defaultAdoptStopGrace
	}
	if grace > maxAdoptStopGrace {
		grace = maxAdoptStopGrace
	}
	pid := res.PID
	if err := stopObservedPID(ctx, pid, grace, adoptKiller()); err != nil {
		res.OK = false
		res.Reason = err.Error()
		return res
	}
	// Wait briefly for any exclusive session lock (agy flock, copilot hold, muse lock)
	// to clear once the CLI process exits.
	if obs != nil {
		deadline := time.Now().Add(adoptLockWait)
		for {
			check := obs.InspectForAdopt(ctx, req.ExternalID)
			if !check.Live && !check.LockHeld {
				res.Live, res.LockHeld, res.PID = false, false, 0
				break
			}
			if time.Now().After(deadline) || ctx.Err() != nil {
				res.OK = false
				res.Live, res.LockHeld, res.PID = check.Live, check.LockHeld, check.PID
				res.Reason = fmt.Sprintf("Stopped PID %d, but the session lock did not clear in time. Try adopting again in a moment.", pid)
				return res
			}
			time.Sleep(100 * time.Millisecond)
		}
		obs.MarkManaged(res.Agent, req.ExternalID)
	}
	res.OK = true
	res.StoppedPID = pid
	return res
}

// stopObservedPID gracefully terminates a standalone CLI process (never PID <= 1, never
// syred or any ancestor of syred) and waits for exit, escalating to Kill after grace.
func stopObservedPID(ctx context.Context, pid int, grace time.Duration, killer shells.Killer) error {
	if pid <= 1 {
		return fmt.Errorf("refusing to stop PID %d", pid)
	}
	list, err := adoptProcTable()
	if err != nil {
		return fmt.Errorf("cannot inspect running processes: %w", err)
	}
	byPID := make(map[int]procs.Proc, len(list))
	for _, pr := range list {
		byPID[pr.PID] = pr
	}
	target, ok := byPID[pid]
	if !ok {
		return nil // already exited
	}
	self := os.Getpid()
	for cur, i := self, 0; cur > 1 && i < 64; i++ {
		if cur == pid {
			return fmt.Errorf("refusing to stop syred or its ancestor (PID %d)", pid)
		}
		cur = byPID[cur].PPID
	}
	if err := killer.Terminate(pid); err != nil {
		// Process may have exited between snapshot and signal.
		if !adoptProcAlive(pid, target.Start) {
			return nil
		}
		return fmt.Errorf("stop CLI process (PID %d): %w", pid, err)
	}
	deadline := time.Now().Add(grace)
	for time.Now().Before(deadline) {
		if !adoptProcAlive(pid, target.Start) {
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(100 * time.Millisecond):
		}
	}
	if err := killer.Kill(pid); err != nil {
		if !adoptProcAlive(pid, target.Start) {
			return nil
		}
		return fmt.Errorf("force-stop CLI process (PID %d): %w", pid, err)
	}
	killDeadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(killDeadline) {
		if !adoptProcAlive(pid, target.Start) {
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(100 * time.Millisecond):
		}
	}
	return fmt.Errorf("CLI process (PID %d) did not exit", pid)
}

func adoptProcAlive(pid int, start time.Time) bool {
	list, err := adoptProcTable()
	if err != nil {
		return true
	}
	for _, p := range list {
		if p.PID == pid {
			return start.IsZero() || p.Start.Equal(start) || p.Start.Sub(start).Abs() < time.Second
		}
	}
	return false
}

// handleChatRelease closes the chat's headless engine (waiting for process exit and lock
// release), unmarks the session from observed ManagedSet, and builds CLI resume hints.
func (d *Daemon) handleChatRelease(ctx context.Context, req protocol.AgentChatReleaseRequest) protocol.AgentChatReleaseResult {
	res := protocol.AgentChatReleaseResult{
		SessionID: req.AgentSessionID,
		Cwd:       req.Cwd,
	}
	if !req.HintOnly && d.chat != nil && req.ChatID != "" {
		grace := time.Duration(protocol.NormalizeStopGraceS(req.GraceS)) * time.Second
		if err := d.chat.CloseChatWait(ctx, req.ChatID, req.CancelTurn, grace); err != nil {
			res.Error = "failed to close agent engine: " + err.Error()
			return res
		}
		d.activity.Forget("chat:" + req.ChatID)
		d.shells.Forget("chat:" + req.ChatID)
	}
	if !req.HintOnly && req.AgentSessionID != "" {
		if obs := d.observed(); obs != nil {
			obs.UnmarkManaged(req.Agent, req.AgentSessionID)
		}
	}
	var acct chat.Account
	if d.accounts != nil {
		if a, err := d.accounts.Resolve(req.Agent, req.AccountID); err == nil {
			acct = a
		}
	}
	res.CLICommand, res.Env = BuildCLIResumeHint(req.Agent, acct, req.AgentSessionID, req.Cwd)
	res.OK = true
	return res
}

// BuildCLIResumeHint builds a single copyable CLI command and non-secret profile env
// map for continuing sessionID in a terminal. Agents without a verified CLI resume flag
// return an empty command (the UI still shows session_id and workdir).
func BuildCLIResumeHint(agent string, acct chat.Account, sessionID, cwd string) (string, map[string]string) {
	sessionID = strings.TrimSpace(sessionID)
	if sessionID == "" {
		return "", nil
	}
	agent = strings.ToLower(strings.TrimSpace(agent))
	bin := resumeBinary(agent, acct)
	var args string
	var envKeys []string
	switch agent {
	case "claude":
		args = bin + " --resume " + shellQuote(sessionID)
		envKeys = []string{"CLAUDE_CONFIG_DIR"}
	case "codex":
		args = bin + " resume " + shellQuote(sessionID)
		envKeys = []string{"CODEX_HOME"}
	case "grok":
		args = bin + " -r " + shellQuote(sessionID)
		envKeys = []string{"GROK_HOME"}
	case "agy":
		args = bin + " -c " + shellQuote(sessionID)
		envKeys = []string{"HOME"}
	case "copilot":
		args = bin + " --resume " + shellQuote(sessionID)
		envKeys = []string{"COPILOT_HOME"}
	case "cursor":
		args = bin + " --resume " + shellQuote(sessionID)
		envKeys = []string{"CURSOR_CONFIG_DIR"}
	default:
		// muse and unknown agents have no verified CLI resume flag; return empty command
		// so the caller still displays the generic session_id and cwd.
		return "", nil
	}
	var env map[string]string
	var envParts []string
	if !acct.IsDefault && len(acct.Env) > 0 {
		for _, k := range envKeys {
			if v := strings.TrimSpace(acct.Env[k]); v != "" {
				if env == nil {
					env = map[string]string{}
				}
				env[k] = v
				envParts = append(envParts, k+"="+shellQuote(v))
			}
		}
	}
	cmd := args
	if len(envParts) > 0 {
		cmd = strings.Join(envParts, " ") + " " + cmd
	}
	if dir := strings.TrimSpace(cwd); dir != "" {
		cmd = "cd " + shellQuote(dir) + " && " + cmd
	}
	return cmd, env
}

func resumeBinary(agent string, acct chat.Account) string {
	if acct.Binary != "" {
		b := filepath.Base(acct.Binary)
		b = strings.TrimSuffix(b, filepath.Ext(b))
		if b != "" {
			return b
		}
	}
	switch agent {
	case "cursor":
		return "cursor-agent"
	default:
		return agent
	}
}
