package observe

import (
	"context"
	"encoding/json/v2"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/worker/chat"
)

// grok 2.0 sessions (SYR-22DWH). grok's unified channel (2.0, the same binary as 1.0.96
// stable) runs a Cursor agent host and writes no updates.jsonl. Its sessions live under
// <home>/agent-host/:
//
//   - sessions/<id>/meta.json: sessionId, workspacePaths (the cwd), title, createdAtMs,
//     updatedAtMs and latestRootBlobIdHex, the conversation's root blob;
//   - sessions/<id>/session.sqlite: cursorDiskKV, its blobs under "agentKv:blob:<id>",
//     the same content-addressed messages as cursor-agent's store.db, so CursorEvents
//     reads them (tool calls, results, background shells, Task sub-agents);
//   - sessions/<id>/grok-session-model: the model;
//   - sessions/<id>/grok-started-run: there while a run is in progress (grokHostRunFile),
//     the session's live status, a Ctrl-C included;
//   - session-leases/<id>.lock: held open by the grok process the session runs in (it
//     names that pid, the agent host's socket and pid), so a holder marks it alive;
//   - projects/<slug>/agent-transcripts/<parent>/subagents/<child>/: a sub-agent's own
//     session, shown through its parent's Task call and never as a session of its own.

// grokHostDir is a grok home's agent host dir.
func grokHostDir(home string) string { return filepath.Join(home, "agent-host") }

// grokHostMeta is a grok 2.0 session's meta.json.
type grokHostMeta struct {
	SessionID      string   `json:"sessionId"`
	Title          string   `json:"title"`
	WorkspacePaths []string `json:"workspacePaths"`
	Root           string   `json:"latestRootBlobIdHex"`
}

func readGrokHostMeta(dir string) (grokHostMeta, bool) {
	var m grokHostMeta
	raw, err := os.ReadFile(filepath.Join(dir, "meta.json"))
	if err != nil || json.Unmarshal(raw, &m) != nil {
		return m, false
	}
	return m, true
}

// grokHostChildren lists the ids of sub-agents' own sessions under host.
func grokHostChildren(host string) map[string]bool {
	dirs, _ := filepath.Glob(filepath.Join(host, "projects", "*", "agent-transcripts", "*", "subagents", "*"))
	out := make(map[string]bool, len(dirs))
	for _, d := range dirs {
		out[strings.TrimSuffix(filepath.Base(d), ".jsonl")] = true
	}
	return out
}

// grokHostTranscript is a session's agent-transcripts dir ("" when it has none yet).
func grokHostTranscript(host, id string) string {
	dirs, _ := filepath.Glob(filepath.Join(host, "projects", "*", "agent-transcripts", id))
	if len(dirs) == 0 {
		return ""
	}
	return dirs[0]
}

// grokHostChild is one of a session's sub-agents, from its transcript: it starts when its
// subagents/<id>/<id>.jsonl gets its first line (the prompt, which titles it) and ends
// with a {"type":"turn_ended"} line. The parent's
// Task call that started it reaches the store only when it ends (checked 2026-11-30), so
// this is what shows it running.
type grokHostChild struct {
	id, title string
	done      bool
}

func grokHostSubagents(tdir string) []grokHostChild {
	if tdir == "" {
		return nil
	}
	dirs, _ := filepath.Glob(filepath.Join(tdir, "subagents", "*"))
	var out []grokHostChild
	for _, d := range dirs {
		fi, err := os.Stat(d)
		if err != nil || !fi.IsDir() {
			continue
		}
		c := grokHostChild{id: filepath.Base(d)}
		raw, _ := os.ReadFile(filepath.Join(d, c.id+".jsonl"))
		if !strings.Contains(string(raw), "\n") {
			continue // its first line isn't written yet: next read (the file grows)
		}
		c.done = strings.Contains(string(raw), `"type":"turn_ended"`)
		if line, _, _ := strings.Cut(string(raw), "\n"); line != "" {
			var first struct {
				Message struct {
					Content []cursorPart `json:"content"`
				} `json:"message"`
			}
			if json.Unmarshal([]byte(line), &first) == nil {
				for _, p := range first.Message.Content {
					if q := cursorQueryRe.FindStringSubmatch(p.Text); q != nil {
						c.title = oneLineCut(strings.TrimSpace(q[1]), 160)
						break
					}
				}
			}
		}
		out = append(out, c)
	}
	return out
}

// grokHostChildCalls maps a session's sub-agents to the parent's tool calls that started
// them, from the agent host's data.sqlite (ItemTable
// "agentHostDaemon:subagentChild:<parent>:<tool call id>" → "\"<child id>\"").
func grokHostChildCalls(ctx context.Context, host, parent string) map[string]string {
	db, err := openReadOnlySQLite(filepath.Join(host, "data.sqlite"))
	if err != nil {
		return nil
	}
	defer db.Close()
	prefix := "agentHostDaemon:subagentChild:" + parent + ":"
	rows, err := db.QueryContext(ctx, `SELECT key, value FROM ItemTable WHERE key >= ? AND key < ?`, prefix, prefix+"\xff")
	if err != nil {
		return nil
	}
	defer rows.Close()
	out := map[string]string{}
	for rows.Next() {
		var key string
		var val []byte
		if rows.Scan(&key, &val) != nil {
			continue
		}
		var child string
		if json.Unmarshal(val, &child) != nil {
			child = strings.Trim(string(val), `"`)
		}
		out[child] = strings.TrimPrefix(key, prefix)
	}
	return out
}

// hostChildJobs reports the job steps of s's sub-agents that changed since the last read.
func (g *GrokSource) hostChildJobs(ctx context.Context, s Session) []protocol.AgentChatEvent {
	host := filepath.Dir(filepath.Dir(filepath.Dir(s.Path)))
	children := grokHostSubagents(grokHostTranscript(host, s.ID))
	if len(children) == 0 {
		return nil
	}
	g.mu.Lock()
	seen := g.hostJobs[s.Key()]
	g.mu.Unlock()
	var calls map[string]string
	var evs []protocol.AgentChatEvent
	next := map[string]bool{}
	for _, c := range children {
		next[c.id] = c.done
		was, known := seen[c.id]
		if known && was == c.done {
			continue
		}
		if calls == nil {
			calls = grokHostChildCalls(ctx, host, s.ID)
		}
		j := &protocol.AgentJob{ToolCallID: calls[c.id], TaskID: c.id, Kind: protocol.JobAgent, Title: c.title, Status: protocol.JobRunning}
		if c.done {
			if !known && seen != nil {
				// Started and ended between two reads: still show it ran.
				evs = append(evs, protocol.AgentChatEvent{Kind: protocol.EventJob, Job: j, At: s.ModTime, AgentSessionID: s.ID})
			} else if !known {
				continue // ended before this session was first read: its Task call shows it
			}
			j = &protocol.AgentJob{ToolCallID: calls[c.id], TaskID: c.id, Status: protocol.JobDone}
		}
		evs = append(evs, protocol.AgentChatEvent{Kind: protocol.EventJob, Job: j, At: s.ModTime, AgentSessionID: s.ID})
	}
	g.mu.Lock()
	if g.hostJobs == nil || len(g.hostJobs) > 1024 {
		g.hostJobs = map[string]map[string]bool{}
	}
	g.hostJobs[s.Key()] = next
	g.mu.Unlock()
	return evs
}

// discoverHost lists d's grok 2.0 sessions changed since (or alive, or alive at the last
// discovery), recording the alive ones in nowAlive.
func (g *GrokSource) discoverHost(d GrokDir, since time.Time, finder *procFinder, procs []agentProc, prevAlive, nowAlive map[string]string) []Session {
	host := grokHostDir(d.Dir)
	metas, _ := filepath.Glob(filepath.Join(host, "sessions", "*", "meta.json"))
	if len(metas) == 0 {
		return nil
	}
	children := grokHostChildren(host)
	var out []Session
	for _, mp := range metas {
		dir := filepath.Dir(mp)
		id := filepath.Base(dir)
		if children[id] {
			continue
		}
		db := filepath.Join(dir, "session.sqlite")
		info, err := os.Stat(db)
		if err != nil || !info.Mode().IsRegular() {
			continue
		}
		size, mod := info.Size(), info.ModTime()
		files := []string{db + "-wal", mp}
		if tdir := grokHostTranscript(host, id); tdir != "" {
			// A sub-agent's transcript grows while the store stays still (hostChildJobs).
			subs, _ := filepath.Glob(filepath.Join(tdir, "subagents", "*", "*.jsonl"))
			files = append(append(files, filepath.Join(tdir, id+".jsonl")), subs...)
		}
		for _, f := range files {
			if fi, err := os.Stat(f); err == nil {
				if f != mp {
					size += fi.Size()
				}
				if fi.ModTime().After(mod) {
					mod = fi.ModTime()
				}
			}
		}
		key := "grok/" + d.Account + "/" + id
		lease := filepath.Join(host, "session-leases", id+".lock")
		m, _ := readGrokHostMeta(dir)
		cwd := ""
		if len(m.WorkspacePaths) > 0 {
			cwd = m.WorkspacePaths[0]
		}
		p := finder.holder(procs, func(f string) bool { return f == lease }, "")
		if p == nil && finder.openFiles == nil {
			// No open-file listing here (macOS): the lease names its holder's pid.
			p = grokLeaseHolder(procs, lease)
		}
		_, wasAlive := prevAlive[key]
		if mod.Before(since) && p == nil && !wasAlive {
			continue
		}
		model := ""
		if raw, err := os.ReadFile(filepath.Join(dir, "grok-session-model")); err == nil {
			model = strings.TrimSpace(string(raw))
		}
		s := Session{Agent: "grok", Store: StoreGrokHost, Account: d.Account, ID: id, Path: db, Cwd: cwd, Model: model, Size: size, ModTime: mod}
		switch {
		case p != nil:
			nowAlive[key] = db
			s.Alive, s.PID, s.Ancestors = true, p.pid, p.ancestors
			s.Status = grokHostRunStatus(dir)
		case wasAlive:
			s.Status = protocol.ChatStatusDone
		}
		out = append(out, s)
	}
	return out
}

// grokHostRunFile is the file grok 2.0 keeps in a session's dir while a run is in
// progress: it writes the run's request id there when a prompt starts a run and deletes
// the file when the run ends, finished or cancelled (grok 2.0.15, 2026-12-08: gone within
// a 0.2 s poll of a Ctrl-C, while thinking, mid-reply and mid-tool alike). A Ctrl-C adds
// no message to the session's conversation: the cancelled turn's messages reach it only
// with the next prompt (cursorInterrupted). So the run file is how a live session's
// status is told.
const grokHostRunFile = "grok-started-run"

// grokHostRunStatus is a live grok 2.0 session's status by its run file: working while
// the file exists, idle once grok deleted it; "" (the records decide) when it can't be
// read.
func grokHostRunStatus(dir string) protocol.ChatStatus {
	_, err := os.Stat(filepath.Join(dir, grokHostRunFile))
	switch {
	case err == nil:
		return protocol.ChatStatusWorking
	case errors.Is(err, fs.ErrNotExist):
		return protocol.ChatStatusIdle
	default:
		return ""
	}
}

// grokLeaseHolder is the grok process a session lease names (its first line is the pid
// of the grok holding it), when that grok runs; nil otherwise. A lease outlives its
// holder, so the pid must still be a grok's.
func grokLeaseHolder(procs []agentProc, lease string) *agentProc {
	raw, err := os.ReadFile(lease)
	if err != nil {
		return nil
	}
	line, _, _ := strings.Cut(string(raw), "\n")
	pid, err := strconv.Atoi(strings.TrimSpace(line))
	if err != nil || pid <= 0 {
		return nil
	}
	for i := range procs {
		if procs[i].pid == pid && !procs[i].server {
			return &procs[i]
		}
	}
	return nil
}

// isGrokHostSession reports a grok 2.0 session (its Path is the session's sqlite store).
func isGrokHostSession(s Session) bool { return filepath.Base(s.Path) == "session.sqlite" }

// readHost reads a grok 2.0 session: the offset is the number of the conversation's
// messages already turned into events, as for cursor-agent's chats.
func (g *GrokSource) readHost(ctx context.Context, s Session, offset int64) ([]protocol.AgentChatEvent, int64, error) {
	m, _ := readGrokHostMeta(filepath.Dir(s.Path))
	db, err := openReadOnlySQLite(s.Path)
	if err != nil {
		return nil, offset, err
	}
	defer db.Close()
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	conv, err := readCursorBlobs(ctx, db, m.Root, int(offset), cursorReadMax)
	if err != nil {
		return nil, offset, err
	}
	title := ""
	g.mu.Lock()
	if m.Title != "" && g.hostTitles[s.Key()] != m.Title {
		if g.hostTitles == nil || len(g.hostTitles) > 4096 {
			g.hostTitles = map[string]string{}
		}
		title, g.hostTitles[s.Key()] = m.Title, m.Title
	}
	g.mu.Unlock()
	jobs := g.hostChildJobs(ctx, s)
	if conv.total <= int(offset) {
		var evs []protocol.AgentChatEvent
		if title != "" {
			evs = append(evs, protocol.AgentChatEvent{Kind: protocol.EventTitle, Text: chat.Truncate(title, 200), At: s.ModTime, AgentSessionID: s.ID})
		}
		return append(evs, jobs...), int64(conv.total), nil
	}
	return append(CursorEvents(s.ID, title, conv.messages, s.ModTime), jobs...), offset + int64(len(conv.ids)), nil
}
