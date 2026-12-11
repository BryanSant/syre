package observe

import (
	"bytes"
	"context"
	"encoding/json/jsontext"
	"errors"
	"html"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/textutil"
	"github.com/BryanSant/syre/internal/worker/chat"
	"github.com/BryanSant/syre/internal/worker/shells"
)

// ClaudeDir is one claude account's config dir (~/.claude, or a CLAUDE_CONFIG_DIR such
// as ~/.claude2). Account names it ("claude2"); "" for the default account.
type ClaudeDir struct {
	Account string
	Dir     string
}

// ProcTable reads the process table (shells.OSSource() satisfies it).
type ProcTable interface {
	Snapshot() ([]shells.Proc, error)
	Details(p *shells.Proc)
}

// ClaudeSource observes claude sessions from every account's config dir:
//
//   - projects/<cwd-slug>/<session-id>.jsonl is the transcript: one JSON record per line
//     (user prompts and tool results, assistant content blocks, system markers).
//   - sessions/<pid>.json is written by each running interactive claude: its session id,
//     cwd and live status (busy, idle, or waiting with what it waits for). It gives the
//     status the transcript can't (a permission prompt writes no record) and the PID.
//
// Transcripts of sub-agents (projects/<slug>/<id>/subagents/...) are not sessions of
// their own and are not listed.
type ClaudeSource struct {
	// Dirs lists the config dirs to watch; it is called on every discovery, so accounts
	// added later are picked up.
	Dirs func() []ClaudeDir
	// Procs checks that a sessions/<pid>.json still belongs to a running process and
	// gives its ancestry; nil ignores those files (status then comes from the records).
	Procs ProcTable
	// ProcTTL overrides procTableTTL and ListEvery claudeListEvery (negative: snapshot
	// and list on every discovery).
	ProcTTL, ListEvery time.Duration

	mu    sync.Mutex
	cwds  *lru[string, string]                             // transcript path → cwd from its records
	tools *lru[string, map[string]*protocol.AgentToolCall] // transcript path → in-flight tool calls by id
	live  map[string]string                                // sessions a live pid file reported at the last discovery → transcript
	// left lists, by config dir, the pid files no running process owns, with their mtime.
	left map[string]map[string]time.Time

	listed map[string]*listing // by config dir
	// pending is the pending call read for each transcript whose session waits at a
	// permission prompt, with what it was read from (claude_pending.go).
	pending map[string]claudePendingRead

	table   map[int]shells.Proc // the last process snapshot
	tableAt time.Time
}

// procTableTTL is how long a process snapshot is reused. A PID not in it forces a new
// one, so a new session's process is seen at once; an exit (when claude doesn't remove
// its file) is seen within the TTL.
const procTableTTL = 10 * time.Second

// Agent implements Source.
func (c *ClaudeSource) Agent() string { return "claude" }

// claudePidFile is claude's sessions/<pid>.json (the fields used here).
type claudePidFile struct {
	PID         int    `json:"pid"`
	SessionID   string `json:"sessionId"`
	Cwd         string `json:"cwd"`
	StartedAt   int64  `json:"startedAt"` // unix ms
	Status      string `json:"status"`    // busy, shell, idle, waiting
	WaitingFor  string `json:"waitingFor"`
	JobID       string `json:"jobId"`
	ParkedJobID string `json:"parkedJobId"`
	// Name is claude's own name for the session ("ka-7e"): what it shows and what
	// other claude sessions address it by.
	Name string `json:"name"`

	ancestors []int
}

// pidReuseSlack is how much later than the session's start its process may have
// started; a process started later is a reused PID, not the session's.
const pidReuseSlack = 30 * time.Second

// Discover implements Source.
func (c *ClaudeSource) Discover(_ context.Context, since time.Time) ([]Session, error) {
	if c.Dirs == nil {
		return nil, nil
	}
	c.mu.Lock()
	prevLive := c.live
	c.mu.Unlock()
	nowLive := map[string]string{}
	nowPending := map[string]claudePendingRead{}
	var out []Session
	seen := map[string]bool{}
	for _, d := range c.Dirs() {
		if d.Dir == "" || seen[d.Dir] {
			continue
		}
		seen[d.Dir] = true
		live := c.livePidFiles(d.Dir)
		// Map live background sessions by their short jobId so a parked interactive
		// session's parkedJobId resolves directly to the continuation's session id.
		byJobID := map[string]string{}
		for id, pf := range live {
			if pf.JobID != "" {
				byJobID[pf.JobID] = id
			}
		}
		continuedTarget := func(id string, pf claudePidFile) string {
			if pf.ParkedJobID == "" {
				return ""
			}
			if target := byJobID[pf.ParkedJobID]; target != "" && target != id {
				return target
			}
			return ""
		}
		// A claude that publishes live status writes sessions/ at start: there, a session
		// no running process publishes is over, whatever its records say.
		publishes := c.Procs != nil && isDir(filepath.Join(d.Dir, "sessions"))
		prefix := "claude/" + d.Account + "/"
		emitted := map[string]bool{}
		for _, path := range c.candidates(d, live, prevLive) {
			id := strings.TrimSuffix(filepath.Base(path), ".jsonl")
			key := prefix + id
			pf, isLive := live[id]
			_, wasLive := prevLive[key]
			info, err := os.Stat(path)
			if err != nil || !info.Mode().IsRegular() {
				continue
			}
			if info.ModTime().Before(since) && !isLive && !wasLive {
				continue
			}
			emitted[key] = true
			s := Session{Agent: "claude", Store: StoreClaude, Account: d.Account, ID: id, Path: path,
				Size: info.Size(), ModTime: info.ModTime()}
			switch {
			case isLive:
				nowLive[key] = path
				s.PID, s.Cwd, s.Name = pf.PID, pf.Cwd, pf.Name
				s.Status, s.Waiting = claudeLiveStatus(pf.Status), pf.WaitingFor
				s.Pending = c.pendingCall(s, nowPending)
				s.Ancestors = pf.ancestors
				s.ContinuedIn = continuedTarget(id, pf)
			case wasLive, publishes:
				s.Status = protocol.ChatStatusDone // its process exited
			}
			if s.Cwd == "" {
				s.Cwd = c.cwdOf(path)
			}
			out = append(out, s)
		}
		// claude writes a session's transcript with its first prompt, but publishes the
		// session in sessions/<pid>.json as soon as it starts (and again after /clear, with
		// the new session's id). One with no transcript yet is reported live without a
		// Path (nothing to read), so the Work Pipeline shows its "New session" row at once;
		// nowLive keeps it with "" for a path.
		for id, pf := range live {
			key := prefix + id
			if emitted[key] {
				continue
			}
			emitted[key] = true
			nowLive[key] = ""
			var mod time.Time
			if pf.StartedAt > 0 {
				mod = time.UnixMilli(pf.StartedAt)
			}
			out = append(out, Session{
				Agent:       "claude",
				Store:       StoreClaude,
				Account:     d.Account,
				ID:          id,
				PID:         pf.PID,
				Cwd:         pf.Cwd,
				Name:        pf.Name,
				Status:      claudeLiveStatus(pf.Status),
				Waiting:     pf.WaitingFor,
				Ancestors:   pf.ancestors,
				Alive:       true,
				ContinuedIn: continuedTarget(id, pf),
				ModTime:     mod,
			})
		}
		// One that ended (or was cleared again) before its first prompt is reported done.
		for key, path := range prevLive {
			if path != "" || !strings.HasPrefix(key, prefix) || emitted[key] {
				continue
			}
			id := strings.TrimPrefix(key, prefix)
			out = append(out, Session{
				Agent:   "claude",
				Store:   StoreClaude,
				Account: d.Account,
				ID:      id,
				Status:  protocol.ChatStatusDone,
			})
		}
	}
	c.mu.Lock()
	c.live, c.pending = nowLive, nowPending
	c.mu.Unlock()
	return out, nil
}

// Listing every project dir is the costly part of discovery, so it runs every
// claudeListEvery; the polls between stat only the transcripts written within
// claudeRecentKeep of the last listing and those live pid files point at. A session
// with a pid file is seen at once; one without (an older claude) within claudeListEvery.
const (
	claudeListEvery  = 10 * time.Second
	claudeRecentKeep = 30 * time.Minute
)

// candidates lists the transcripts of d worth a stat on this poll.
func (c *ClaudeSource) candidates(d ClaudeDir, live map[string]claudePidFile, prevLive map[string]string) []string {
	set, full := startCandidates(&c.mu, &c.listed, d.Dir, c.ListEvery, claudeListEvery, func() []string {
		files, _ := filepath.Glob(filepath.Join(d.Dir, "projects", "*", "*.jsonl"))
		return files
	})
	if full {
		return set.out
	}
	for _, pf := range live {
		set.add(c.transcriptOf(d.Dir, pf))
	}
	set.addAlive(prevLive, "claude/"+d.Account+"/")
	return set.out
}

// transcriptOf finds the transcript a live pid file's session writes: under its cwd's
// project dir, else under any (a session resumed from another directory).
func (c *ClaudeSource) transcriptOf(dir string, pf claudePidFile) string {
	if pf.Cwd != "" {
		p := filepath.Join(dir, "projects", claudeProjectDir(pf.Cwd), pf.SessionID+".jsonl")
		if _, err := os.Stat(p); err == nil {
			return p
		}
	}
	m, _ := filepath.Glob(filepath.Join(dir, "projects", "*", pf.SessionID+".jsonl"))
	if len(m) > 0 {
		return m[0]
	}
	return ""
}

// claudeProjectDir is the project dir name claude derives from a cwd: every character
// but ASCII letters and digits becomes '-'.
func claudeProjectDir(cwd string) string {
	if r, err := filepath.EvalSymlinks(cwd); err == nil {
		cwd = r
	}
	var b strings.Builder
	for _, r := range cwd {
		if r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' {
			b.WriteRune(r)
		} else {
			b.WriteByte('-')
		}
	}
	return b.String()
}

func isDir(path string) bool {
	info, err := os.Stat(path)
	return err == nil && info.IsDir()
}

// claudeLiveStatus maps a sessions/<pid>.json status to a chat status.
func claudeLiveStatus(s string) protocol.ChatStatus {
	switch s {
	case "busy", "shell": // shell: a shell command runs in the session
		return protocol.ChatStatusWorking
	case "waiting":
		return protocol.ChatStatusAwaitingDecision
	default:
		return protocol.ChatStatusIdle
	}
}

// procTable returns the process table by PID: the cached snapshot while it is fresh,
// else a new one (nil without Procs or on failure).
func (c *ClaudeSource) procTable(fresh bool) map[int]shells.Proc {
	if c.Procs == nil {
		return nil
	}
	c.mu.Lock()
	table, at := c.table, c.tableAt
	c.mu.Unlock()
	ttl := c.ProcTTL
	if ttl == 0 {
		ttl = procTableTTL
	}
	if !fresh && table != nil && time.Since(at) < ttl {
		return table
	}
	list, err := c.Procs.Snapshot()
	if err != nil {
		return nil
	}
	m := make(map[int]shells.Proc, len(list))
	for _, p := range list {
		m[p.PID] = p
	}
	c.mu.Lock()
	c.table, c.tableAt = m, time.Now()
	c.mu.Unlock()
	return m
}

// livePidFiles reads dir/sessions/*.json and keeps those whose process still runs, by
// session id.
func (c *ClaudeSource) livePidFiles(dir string) map[string]claudePidFile {
	if c.Procs == nil {
		return nil
	}
	files, _ := filepath.Glob(filepath.Join(dir, "sessions", "*.json"))
	if len(files) == 0 {
		return nil
	}
	type pidFile struct {
		claudePidFile
		path string
		mod  time.Time
	}
	var pfs []pidFile
	procs := c.procTable(false)
	fresh := false
	c.mu.Lock()
	left := c.left[dir]
	c.mu.Unlock()
	nowLeft := map[string]time.Time{}
	for _, f := range files {
		info, err := os.Stat(f)
		if err != nil {
			continue
		}
		if at, ok := left[f]; ok && at.Equal(info.ModTime()) {
			nowLeft[f] = at // left behind, unchanged since: not read again
			continue
		}
		raw, err := os.ReadFile(f)
		if err != nil {
			continue
		}
		var pf claudePidFile
		if unmarshal(raw, &pf) != nil || pf.PID <= 0 || pf.SessionID == "" {
			continue
		}
		if _, known := procs[pf.PID]; !known && procs != nil && !fresh {
			procs, fresh = c.procTable(true), true // a process newer than the snapshot
		}
		pfs = append(pfs, pidFile{pf, f, info.ModTime()})
	}
	if procs == nil {
		return nil
	}
	out := map[string]claudePidFile{}
	for _, e := range pfs {
		pf := e.claudePidFile
		p, ok := procs[pf.PID]
		if !ok || p.Zombie {
			// A file left by a process that died without cleaning up (a claude killed,
			// as on Windows): remembered, so it doesn't force a process listing on every
			// discovery. A new process reusing the PID writes the file again.
			if fresh || p.Zombie {
				nowLeft[e.path] = e.mod
			}
			continue
		}
		if p.Start.IsZero() {
			c.Procs.Details(&p)
		}
		if pf.StartedAt > 0 && !p.Start.IsZero() && p.Start.After(time.UnixMilli(pf.StartedAt).Add(pidReuseSlack)) {
			continue // the PID now belongs to a newer process
		}
		if prev, dup := out[pf.SessionID]; dup && prev.StartedAt > pf.StartedAt {
			continue
		}
		pf.ancestors = ancestors(procs, pf.PID)
		out[pf.SessionID] = pf
	}
	c.mu.Lock()
	if c.left == nil {
		c.left = map[string]map[string]time.Time{}
	}
	c.left[dir] = nowLeft
	c.mu.Unlock()
	return out
}

// ancestors lists pid's parent chain, nearest first.
func ancestors(procs map[int]shells.Proc, pid int) []int {
	var out []int
	for range 64 {
		p, ok := procs[pid]
		if !ok || p.PPID <= 0 || p.PPID == pid {
			break
		}
		out = append(out, p.PPID)
		pid = p.PPID
	}
	return out
}

// cwdHeadMax bounds how much of a transcript's head is scanned for its cwd.
const cwdHeadMax = 256 << 10

// cwdOf returns the cwd the transcript's records carry (cached per path; "" if none
// yet: the next discovery looks again).
func (c *ClaudeSource) cwdOf(path string) string {
	c.mu.Lock()
	cwd, ok := c.cwds.get(path)
	c.mu.Unlock()
	if ok {
		return cwd
	}
	f, err := os.Open(path)
	if err != nil {
		return ""
	}
	defer f.Close()
	head, _ := io.ReadAll(io.LimitReader(f, cwdHeadMax))
	for line := range bytes.Lines(head) {
		if !bytes.Contains(line, []byte(`"cwd"`)) {
			continue
		}
		var r struct {
			Cwd string `json:"cwd"`
		}
		if unmarshal(line, &r) == nil && r.Cwd != "" {
			cwd = r.Cwd
			break
		}
	}
	if cwd == "" {
		return ""
	}
	c.mu.Lock()
	if c.cwds == nil {
		c.cwds = newLRU[string, string](4096)
	}
	c.cwds.put(path, cwd)
	c.mu.Unlock()
	return cwd
}

// claudeReadMax bounds one Read; a longer backlog is read over several polls.
const claudeReadMax = 4 << 20

// claudeToolsMax bounds how many unfinished tool calls are kept for one transcript
// (an interrupted turn leaves calls with no result).
const claudeToolsMax = 256

func (c *ClaudeSource) takeTools(path string, reset bool) map[string]*protocol.AgentToolCall {
	c.mu.Lock()
	defer c.mu.Unlock()
	if reset {
		c.tools.delete(path)
		return map[string]*protocol.AgentToolCall{}
	}
	m := c.tools.value(path)
	c.tools.delete(path)
	if m == nil {
		return map[string]*protocol.AgentToolCall{}
	}
	return m
}

func (c *ClaudeSource) putTools(path string, tools map[string]*protocol.AgentToolCall) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if len(tools) == 0 || len(tools) > claudeToolsMax {
		c.tools.delete(path)
		return
	}
	if c.tools == nil {
		c.tools = newLRU[string, map[string]*protocol.AgentToolCall](4096)
	}
	c.tools.put(path, tools)
}

// Read implements Source.
func (c *ClaudeSource) Read(_ context.Context, s Session, offset int64) ([]protocol.AgentChatEvent, int64, error) {
	if s.Path == "" {
		return nil, offset, nil // no transcript yet (see Discover)
	}
	chunk, next, err := readRecords(s.Path, offset, claudeReadMax)
	if err != nil || len(chunk) == 0 {
		return nil, next, err
	}
	tools := c.takeTools(s.Path, offset == 0)
	evs := claudeEvents(s.ID, chunk, false, tools)
	c.putTools(s.Path, tools)
	return evs, next, nil
}

// readRecords reads complete lines of path from offset, at most max bytes, and returns
// them with the offset after the last one. A line still being written is left for the
// next call; a single line longer than max is skipped.
func readRecords(path string, offset int64, max int) ([]byte, int64, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, offset, err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return nil, offset, err
	}
	unread := info.Size() - offset
	if unread <= 0 {
		return nil, offset, nil
	}
	if _, err := f.Seek(offset, io.SeekStart); err != nil {
		return nil, offset, err
	}
	buf := make([]byte, min(int64(max), unread))
	n, err := io.ReadFull(f, buf)
	if err != nil && !errors.Is(err, io.ErrUnexpectedEOF) && !errors.Is(err, io.EOF) {
		return nil, offset, err
	}
	buf = buf[:n]
	if end := bytes.LastIndexByte(buf, '\n'); end >= 0 {
		return buf[:end+1], offset + int64(end+1), nil
	}
	if n < max {
		return nil, offset, nil // a partial record: wait for its newline
	}
	// One record longer than max: skip to the end of it.
	pos := offset + int64(n)
	buf = make([]byte, 64<<10)
	for {
		m, err := f.Read(buf)
		if i := bytes.IndexByte(buf[:m], '\n'); i >= 0 {
			return nil, pos + int64(i+1), nil
		}
		pos += int64(m)
		if err != nil {
			return nil, offset, nil // not finished yet; try again later
		}
	}
}

// claudeRecord is one transcript line (the fields used here).
type claudeRecord struct {
	Type             string         `json:"type"`
	Subtype          string         `json:"subtype"`
	UUID             string         `json:"uuid"`
	Timestamp        time.Time      `json:"timestamp"`
	IsMeta           bool           `json:"isMeta"`
	IsSidechain      bool           `json:"isSidechain"`
	IsCompactSummary bool           `json:"isCompactSummary"`
	IsAPIError       bool           `json:"isApiErrorMessage"`
	Error            string         `json:"error"` // an API error's kind: "rate_limit" for a usage limit hit
	Message          jsontext.Value `json:"message"`
	AITitle          string         `json:"aiTitle"`
	CustomTitle      string         `json:"customTitle"`
	// ContinuedInSessionID is a continued-in record's session: the conversation went
	// on there (moved to a background session).
	ContinuedInSessionID string `json:"continuedInSessionId"`
	// ToolUseResult is the CLI's structured result of a tool call (a user record with
	// one tool_result): backgroundTaskId for a background shell, agentId for an agent.
	ToolUseResult jsontext.Value `json:"toolUseResult"`
	// MCPMeta is the MCP server metadata attached to a user record with one MCP
	// tool_result (e.g. claude-artifacts url and title).
	MCPMeta jsontext.Value `json:"mcpMeta"`
	// Origin says who wrote a user record: "human", or the CLI itself, e.g.
	// "task-notification" when a background shell or agent finishes.
	Origin struct {
		Kind string `json:"kind"`
	} `json:"origin"`
}

type claudeRecMessage struct {
	ID         string         `json:"id"`
	Model      string         `json:"model"`
	StopReason string         `json:"stop_reason"`
	Content    jsontext.Value `json:"content"`
	Usage      *struct {
		InputTokens       int64 `json:"input_tokens"`
		OutputTokens      int64 `json:"output_tokens"`
		CacheReadTokens   int64 `json:"cache_read_input_tokens"`
		CacheCreateTokens int64 `json:"cache_creation_input_tokens"`
	} `json:"usage"`
}

type claudeRecBlock struct {
	Type      string         `json:"type"`
	Text      string         `json:"text"`
	Thinking  string         `json:"thinking"`
	ID        string         `json:"id"`
	Name      string         `json:"name"`
	Input     jsontext.Value `json:"input"`
	ToolUseID string         `json:"tool_use_id"`
	Content   jsontext.Value `json:"content"`
	IsError   bool           `json:"is_error"`
}

func (m claudeRecMessage) blocks() []claudeRecBlock {
	var bs []claudeRecBlock
	if unmarshal(m.Content, &bs) == nil {
		return bs
	}
	var text string
	if unmarshal(m.Content, &text) == nil && text != "" {
		return []claudeRecBlock{{Type: "text", Text: text}}
	}
	return nil
}

// claudeStartJob is the job a tool call starts: a Bash call run in the background, or
// an Agent (Task) call, foreground or background. nil for any other call.
func claudeStartJob(b claudeRecBlock) *protocol.AgentJob {
	var in struct {
		Command      string         `json:"command"`
		Description  string         `json:"description"`
		SubagentType string         `json:"subagent_type"`
		Background   jsontext.Value `json:"run_in_background"`
	}
	if unmarshal(b.Input, &in) != nil {
		return nil
	}
	bg := strings.Trim(string(in.Background), `" `) == "true"
	switch b.Name {
	case "Bash":
		if !bg {
			return nil
		}
		return &protocol.AgentJob{ToolCallID: b.ID, Kind: protocol.JobShell, Title: textutil.EllipsizeBytes(textutil.FirstLine(in.Description), 160),
			Command: redactCut(in.Command, claudeJobCommandMax), Background: true, Status: protocol.JobRunning}
	case "Agent", "Task":
		return &protocol.AgentJob{ToolCallID: b.ID, Kind: protocol.JobAgent, Title: textutil.EllipsizeBytes(textutil.FirstLine(in.Description), 160),
			AgentType: in.SubagentType, Background: bg, Status: protocol.JobRunning}
	case "TaskStop", "KillShell", "KillBash":
		// The agent stops one of its background jobs by the agent's own id.
		var stop struct {
			TaskID  string `json:"task_id"`
			ShellID string `json:"shell_id"`
		}
		if unmarshal(b.Input, &stop) != nil || stop.TaskID+stop.ShellID == "" {
			return nil
		}
		return &protocol.AgentJob{TaskID: stop.TaskID + stop.ShellID, Status: protocol.JobKilled}
	}
	return nil
}

// claudeBackgroundOutput finds the output file in a background Bash call's result text.
var claudeBackgroundOutput = regexp.MustCompile(`Output is being written to: ([^\r\n]+?\.output)\b`)

// claudeResultJob is what a tool call's result adds to its job: the background shell's
// task id and output file, or the agent's id. nil when it adds nothing.
func claudeResultJob(blocks []claudeRecBlock, result jsontext.Value) *protocol.AgentJob {
	if len(result) == 0 {
		return nil
	}
	var ids []string
	for _, b := range blocks {
		if b.Type == "tool_result" {
			ids = append(ids, b.ToolUseID)
		}
	}
	if len(ids) != 1 {
		return nil // toolUseResult describes a record's only result
	}
	var res struct {
		BackgroundTaskID string `json:"backgroundTaskId"`
	}
	var agent chat.ClaudeAgentResult
	if unmarshal(result, &res) != nil || unmarshal(result, &agent) != nil {
		return nil
	}
	switch {
	case res.BackgroundTaskID != "":
		j := &protocol.AgentJob{ToolCallID: ids[0], TaskID: res.BackgroundTaskID, Background: true}
		for _, b := range blocks {
			if m := claudeBackgroundOutput.FindStringSubmatch(chat.ClaudeToolResultText(b.Content)); m != nil {
				j.OutputFile = m[1]
			}
		}
		return j
	case agent.AgentID != "":
		j := &protocol.AgentJob{ToolCallID: ids[0], TaskID: agent.AgentID}
		if agent.Async() {
			// claude launches some Agent calls in the background without run_in_background
			// on their input: the job is a running background agent (created here if its
			// start was not read), so this result does not finish it.
			j.Background = true
			j.Kind = protocol.JobAgent
			j.Title = textutil.EllipsizeBytes(textutil.FirstLine(agent.Description), 160)
			j.Status = protocol.JobRunning
		}
		return j
	}
	return nil
}

// claudeExitCode finds the exit code in a notification's summary.
var claudeExitCode = regexp.MustCompile(`exit code (-?\d+)`)

// claudeNotificationJobs is how each <task-notification> of a record ends a job. An
// agent "waiting on its own background work" hasn't ended (no status); a Monitor's
// events aren't jobs.
func claudeNotificationJobs(text string) []*protocol.AgentJob {
	var out []*protocol.AgentJob
	for {
		_, rest, ok := strings.Cut(text, "<task-notification>")
		if !ok {
			return out
		}
		block, after, _ := strings.Cut(rest, "</task-notification>")
		text = after
		summary := claudeTag(block, "summary")
		if strings.HasPrefix(summary, "Monitor") {
			continue
		}
		j := &protocol.AgentJob{ToolCallID: claudeTag(block, "tool-use-id"), TaskID: claudeTag(block, "task-id")}
		if j.ToolCallID == "" && j.TaskID == "" {
			continue
		}
		if m := claudeExitCode.FindStringSubmatch(summary); m != nil {
			if n, err := strconv.Atoi(m[1]); err == nil {
				j.ExitCode = &n
			}
		}
		switch st := claudeTag(block, "status"); {
		case strings.Contains(summary, "waiting on its own background work"):
		case st == "completed" && (j.ExitCode == nil || *j.ExitCode == 0):
			j.Status = protocol.JobDone
		case st == "completed", st == "failed":
			j.Status = protocol.JobFailed
		case st == "killed", st == "stopped", st == "cancelled":
			j.Status = protocol.JobKilled
		}
		out = append(out, j)
	}
}

// claudeSystemNotification starts the preamble claude may put before a task notification.
const claudeSystemNotification = "[SYSTEM NOTIFICATION - NOT USER INPUT]"

// isClaudeTaskNotification reports whether a user record's text is a notification the
// CLI wrote about a background job (for records written before claude marked their origin).
func isClaudeTaskNotification(text string) bool {
	return strings.HasPrefix(text, "<task-notification>") ||
		strings.HasPrefix(text, claudeSystemNotification) && strings.Contains(text, "<task-notification>")
}

// claudeTaskNotices turns the <task-notification> blocks of a user record into short
// lines for the transcript: the CLI's own summary ("Background command "…" completed
// (exit code 0)", "Agent "…" finished") with a long quoted command shortened, or
// "Background task <status>" when it gives none.
func claudeTaskNotices(text string) []string {
	var out []string
	for {
		_, rest, ok := strings.Cut(text, "<task-notification>")
		if !ok {
			return out
		}
		block, after, _ := strings.Cut(rest, "</task-notification>")
		text = after
		line := claudeTag(block, "summary")
		if line == "" {
			line = strings.TrimSpace("Background task " + claudeTag(block, "status"))
		}
		out = append(out, shortenQuoted(line, claudeNoticeQuoteMax))
	}
}

// claudeTag is the unescaped, trimmed text of the first <name>…</name> in s.
func claudeTag(s, name string) string {
	_, rest, ok := strings.Cut(s, "<"+name+">")
	if !ok {
		return ""
	}
	v, _, _ := strings.Cut(rest, "</"+name+">")
	return strings.TrimSpace(html.UnescapeString(v))
}

// shortenQuoted cuts the first "quoted" part of s to max runes, keeping what follows.
func shortenQuoted(s string, max int) string {
	i := strings.IndexByte(s, '"')
	j := strings.LastIndexByte(s, '"')
	if i < 0 || j <= i {
		return s
	}
	q := []rune(s[i+1 : j])
	if len(q) <= max {
		return s
	}
	return s[:i+1] + strings.TrimSpace(string(q[:max])) + "…" + s[j:]
}

// claudePromptMax and claudeMessageMax bound a prompt's and a reply's text in an event.
const (
	claudePromptMax  = 4000
	claudeMessageMax = 64 << 10
	// claudeNoticeMax bounds a task notification's line, and claudeNoticeQuoteMax the
	// command or description quoted in it.
	claudeNoticeMax      = 500
	claudeNoticeQuoteMax = 80
	// claudeJobCommandMax bounds a background shell's command in a job event.
	claudeJobCommandMax = 2000
)

// redactCut truncates s to max and removes secrets from what is kept. It cuts a little
// past max first, so a secret straddling the cut is still recognized.
func redactCut(s string, max int) string {
	return textutil.EllipsizeBytes(chat.Redact(textutil.EllipsizeBytes(s, max+256)), max)
}

// claudeInterrupted starts the user record claude writes when a turn is interrupted.
const claudeInterrupted = "[Request interrupted by user"

// ClaudeEvents turns transcript lines into normalized events:
//
//   - a typed prompt: user_message, then status working;
//   - a task notification the CLI writes when a background shell or agent ends: notice
//     (its summary), then status working, since it wakes the agent;
//   - assistant content: message (text), thought_delta (thinking text, none when the
//     thinking is redacted), tool_call running (tool_use), plan (TodoWrite),
//     usage per message id (repeated for each content block of a message; the latest
//     per MessageID counts);
//   - tool results: tool_call completed or failed;
//   - the end of a turn (a final assistant message, claude's turn markers, an
//     interruption): turn_end and status idle;
//   - aiTitle records: title.
//
// Meta records, slash commands, compaction summaries and side chains produce nothing.
// Events carry the record's time and the session id; ChatID and Seq are left to the
// consumer.
func ClaudeEvents(sessionID string, lines []byte) []protocol.AgentChatEvent {
	return claudeEvents(sessionID, lines, false, nil)
}

// ClaudeSidechainEvents is ClaudeEvents for a sub-agent's own transcript
// (<session>/subagents/agent-<id>.jsonl), whose records are all side-chain records: its
// prompt, steps and replies.
func ClaudeSidechainEvents(sessionID string, lines []byte) []protocol.AgentChatEvent {
	return claudeEvents(sessionID, lines, true, nil)
}

// claudeEvents is ClaudeEvents for a main or side-chain transcript, with the tool calls
// still running kept in tools (nil for none) across reads.
func claudeEvents(sessionID string, lines []byte, sidechain bool, tools map[string]*protocol.AgentToolCall) []protocol.AgentChatEvent {
	if tools == nil {
		tools = map[string]*protocol.AgentToolCall{}
	}
	p := &claudeReader{sessionID: sessionID, sidechain: sidechain, tools: tools}
	for line := range bytes.Lines(lines) {
		p.line(line)
	}
	return p.out
}

// claudeReader is the state claudeEvents keeps across the records of one read.
type claudeReader struct {
	sessionID string
	sidechain bool
	tools     map[string]*protocol.AgentToolCall
	out       []protocol.AgentChatEvent
	// status is the last status emitted; lastAt the last record time seen.
	status protocol.ChatStatus
	lastAt time.Time
}

// add appends ev, stamped with the record's time (the last one seen when it has none)
// and the session; a status that repeats the last one is dropped.
func (p *claudeReader) add(ev protocol.AgentChatEvent, at time.Time) {
	if at.IsZero() {
		at = p.lastAt // records such as ai-title carry no time of their own
	}
	ev.At, ev.AgentSessionID = at, p.sessionID
	if ev.Kind == protocol.EventStatus {
		if ev.Status == p.status {
			return
		}
		p.status = ev.Status
	}
	p.out = append(p.out, ev)
}

// working emits the working status.
func (p *claudeReader) working(at time.Time) {
	p.add(protocol.AgentChatEvent{Kind: protocol.EventStatus, Status: protocol.ChatStatusWorking}, at)
}

// turnEnd ends the turn with reason and goes idle, unless the session is idle.
func (p *claudeReader) turnEnd(reason protocol.StopReason, at time.Time) {
	if p.status == protocol.ChatStatusIdle {
		return
	}
	p.add(protocol.AgentChatEvent{Kind: protocol.EventTurnEnd, StopReason: reason}, at)
	p.add(protocol.AgentChatEvent{Kind: protocol.EventStatus, Status: protocol.ChatStatusIdle}, at)
}

// line turns one transcript record into events.
func (p *claudeReader) line(line []byte) {
	var r claudeRecord
	if unmarshal(line, &r) != nil {
		return
	}
	if !r.Timestamp.IsZero() {
		p.lastAt = r.Timestamp
	}
	switch r.Type {
	case "ai-title":
		if r.AITitle != "" {
			p.add(protocol.AgentChatEvent{Kind: protocol.EventTitle, Text: r.AITitle}, r.Timestamp)
		}
	case "custom-title":
		if r.CustomTitle != "" {
			p.add(protocol.AgentChatEvent{Kind: protocol.EventTitle, Text: r.CustomTitle}, r.Timestamp)
		}
	case "continued-in":
		if r.ContinuedInSessionID != "" && r.ContinuedInSessionID != p.sessionID {
			p.add(protocol.AgentChatEvent{Kind: protocol.EventContinued, ContinuedIn: r.ContinuedInSessionID}, r.Timestamp)
		}
	case "system":
		if r.Subtype == "turn_duration" || r.Subtype == "stop_hook_summary" {
			p.turnEnd("end_turn", r.Timestamp)
		}
	case "user":
		p.user(r)
	case "assistant":
		p.assistant(r)
	}
}

// user handles a user record: the tool results it carries, then its text as a prompt,
// an interruption, a task notification or nothing (a slash command). Meta records,
// compaction summaries and another chain's side-chain records produce nothing.
func (p *claudeReader) user(r claudeRecord) {
	if r.IsMeta || r.IsSidechain && !p.sidechain || r.IsCompactSummary {
		return
	}
	var m claudeRecMessage
	if unmarshal(r.Message, &m) != nil {
		return
	}
	var prompt []string
	blocks := m.blocks()
	if j := claudeResultJob(blocks, r.ToolUseResult); j != nil {
		p.add(protocol.AgentChatEvent{Kind: protocol.EventJob, Job: j}, r.Timestamp)
	}
	var mcpMeta jsontext.Value
	if len(r.MCPMeta) > 0 {
		resultCount := 0
		for _, b := range blocks {
			if b.Type == "tool_result" {
				resultCount++
			}
		}
		if resultCount == 1 {
			mcpMeta = r.MCPMeta
		}
	}
	for _, b := range blocks {
		switch b.Type {
		case "text":
			prompt = append(prompt, b.Text)
		case "tool_result":
			p.toolResult(b, mcpMeta, r.Timestamp)
		}
	}
	p.userText(r, strings.TrimSpace(strings.Join(prompt, "\n")))
}

// toolResult emits the tool call b finishes, completed or failed, with its links, exit
// code, output and images. mcpMeta is the record's MCP metadata when b is its only result.
func (p *claudeReader) toolResult(b claudeRecBlock, mcpMeta jsontext.Value, at time.Time) {
	tc := p.tools[b.ToolUseID]
	if tc == nil {
		// Leave Name empty so the web merge keeps the name from the earlier tool_use.
		tc = &protocol.AgentToolCall{ID: b.ToolUseID}
	}
	delete(p.tools, b.ToolUseID)
	tc.Status = protocol.ToolCompleted
	if b.IsError {
		tc.Status = protocol.ToolFailed
	}
	rawText, imgs := chat.ClaudeToolResult(b.Content, tc.Paths)
	if !b.IsError {
		if links := chat.ClaudeToolLinks(tc.Name, b.Content, mcpMeta); len(links) > 0 {
			tc.Links = chat.MergeLinks(tc.Links, links...)
		}
	}
	if tc.Kind == protocol.ToolExecute || tc.Name == "" {
		if code, ok := chat.ClaudeExitCode(rawText); ok {
			tc.ExitCode = &code
			if code != 0 {
				tc.Status = protocol.ToolFailed
			}
		}
	}
	tc.Output = redactCut(rawText, chat.ClaudeOutputMax)
	if len(imgs) > 0 {
		tc.Images = imgs
	}
	p.add(protocol.AgentChatEvent{Kind: protocol.EventToolCall, ToolCall: tc}, at)
}

// userText handles a user record's text: an interruption ends the turn, a slash command
// is nothing, a task notification (a background job ended) wakes the agent with its
// notices and jobs, and anything else is the user's prompt.
func (p *claudeReader) userText(r claudeRecord, text string) {
	switch {
	case text == "":
	case strings.HasPrefix(text, claudeInterrupted):
		p.turnEnd(protocol.StopCanceled, r.Timestamp)
	case strings.HasPrefix(text, "<command-name>"), strings.HasPrefix(text, "<local-command"):
		// A slash command handled by the CLI itself, not a prompt.
	case r.Origin.Kind == "task-notification" || isClaudeTaskNotification(text):
		// The CLI tells the agent a background job ended; it wakes the agent.
		for _, n := range claudeTaskNotices(text) {
			p.add(protocol.AgentChatEvent{Kind: protocol.EventNotice, MessageID: r.UUID, Text: redactCut(n, claudeNoticeMax)}, r.Timestamp)
		}
		for _, j := range claudeNotificationJobs(text) {
			p.add(protocol.AgentChatEvent{Kind: protocol.EventJob, Job: j}, r.Timestamp)
		}
		p.working(r.Timestamp)
	default:
		p.add(protocol.AgentChatEvent{Kind: protocol.EventUserMessage, MessageID: r.UUID,
			Text: redactCut(text, claudePromptMax)}, r.Timestamp)
		p.working(r.Timestamp)
	}
}

// assistant handles an assistant record: an API error ends the turn (a usage limit hit
// first emits the exhausted window); otherwise its content blocks, its usage, and the
// turn's end when it is a final text answer.
func (p *claudeReader) assistant(r claudeRecord) {
	if r.IsSidechain && !p.sidechain {
		return
	}
	var m claudeRecMessage
	if unmarshal(r.Message, &m) != nil {
		return
	}
	if r.IsAPIError {
		if r.Error == "rate_limit" {
			// A usage limit was hit: the text says which and when it resets
			// (SYR-3GQ0B).
			if rl, ok := claudeLimitHit(m, r.Timestamp); ok {
				p.add(protocol.AgentChatEvent{Kind: protocol.EventRateLimit, RateLimit: &rl}, r.Timestamp)
			}
		}
		p.turnEnd("error", r.Timestamp)
		return
	}
	usedTool, hadText := false, false
	for _, b := range m.blocks() {
		switch b.Type {
		case "text":
			if strings.TrimSpace(b.Text) == "" {
				continue
			}
			hadText = true
			p.working(r.Timestamp)
			p.add(protocol.AgentChatEvent{Kind: protocol.EventMessage, MessageID: r.UUID, Model: m.Model,
				Text: redactCut(b.Text, claudeMessageMax)}, r.Timestamp)
		case "thinking":
			// Redacted thinking is written with an empty text: nothing to show.
			if strings.TrimSpace(b.Thinking) == "" {
				continue
			}
			p.working(r.Timestamp)
			p.add(protocol.AgentChatEvent{Kind: protocol.EventThoughtDelta, Text: redactCut(b.Thinking, claudeMessageMax)}, r.Timestamp)
		case "tool_use":
			usedTool = true
			p.toolUse(b, m.Model, r.Timestamp)
		}
	}
	if u := m.Usage; u != nil && m.ID != "" {
		p.add(protocol.AgentChatEvent{Kind: protocol.EventUsage, MessageID: m.ID, Model: m.Model,
			Usage: &protocol.AgentTokenUsage{InputTokens: u.InputTokens, OutputTokens: u.OutputTokens,
				CacheReadTokens: u.CacheReadTokens, CacheCreateTokens: u.CacheCreateTokens}}, r.Timestamp)
	}
	// A message is written one content block per record, each with the message's
	// stop reason: the turn ends with its text, not with the thinking before it.
	if !usedTool && hadText {
		switch m.StopReason {
		case "end_turn", "max_tokens", "stop_sequence", "refusal":
			p.turnEnd(chat.StopReasonOf(m.StopReason), r.Timestamp)
		}
	}
}

// toolUse emits a tool call that started (its full input once, with the start), with
// the plan of a TodoWrite and the job of a background start, and keeps it running.
func (p *claudeReader) toolUse(b claudeRecBlock, model string, at time.Time) {
	p.working(at)
	if b.Name == "TodoWrite" {
		if plan := chat.ClaudePlan(b.Input); plan != nil {
			p.add(protocol.AgentChatEvent{Kind: protocol.EventPlan, Plan: plan}, at)
		}
	}
	if j := claudeStartJob(b); j != nil {
		p.add(protocol.AgentChatEvent{Kind: protocol.EventJob, Job: j}, at)
	}
	tc := chat.ClaudeToolCall(b.ID, b.Name, b.Input)
	tc.Input = chat.Redact(tc.Input)
	tc.Status = protocol.ToolRunning
	chat.SetFullInput(tc, string(b.Input), chat.ClaudeInputMax, chat.Redact)
	p.tools[b.ID] = tc
	cp := *tc
	tc.FullInput, tc.FullInputTruncated = "", false // once, with the call's start
	p.add(protocol.AgentChatEvent{Kind: protocol.EventToolCall, Model: model, ToolCall: &cp}, at)
}

// claudeLimitHit reads a rate_limit API error entry's text into an exhausted window,
// observed at the entry's time.
func claudeLimitHit(m claudeRecMessage, at time.Time) (protocol.AgentRateLimit, bool) {
	var text []string
	for _, b := range m.blocks() {
		if b.Type == "text" {
			text = append(text, b.Text)
		}
	}
	rl, ok := chat.ClaudeLimitHit(strings.Join(text, " "), at)
	if !ok {
		return rl, false
	}
	obs := at.UTC()
	rl.ObservedAt = &obs
	return rl, true
}
