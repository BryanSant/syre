package observe

import (
	"context"
	"database/sql"
	"encoding/hex"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/worker/chat"
)

// CursorDir is one cursor-agent account's config dir (~/.cursor, or a
// CURSOR_CONFIG_DIR). Account names it; "" for the default account.
type CursorDir struct {
	Account string
	Dir     string
}

// CursorSource observes cursor-agent CLI chats (SYR-JYEQC). cursor-agent keeps each chat
// in <dir>/chats/<workspace hash>/<chat id>/:
//
//   - meta.json: cwd, createdAtMs, updatedAtMs, hasConversation. Sub-agents' chats
//     (meta subagentInfo: parentAgentId, toolCallId) have none and are skipped;
//   - store.db, SQLite (WAL) with blobs(id, data) and meta(key, value). meta "0" is
//     hex-encoded JSON: agentId, name (the chat's title), latestRootBlobId. The root blob
//     is protobuf whose field 1 lists the conversation's message blob ids in order; each
//     message blob is JSON in the AI SDK's shape ({role, content}: text, reasoning,
//     tool-call and tool-result parts). User prompts are wrapped in <user_query>, with a
//     <timestamp>; user messages without one are context cursor-agent injects.
//
// Chats Syre runs itself go through `cursor-agent acp` and are stored under
// acp-sessions/, so everything here started outside Syre. The store is opened read-only
// for each read and closed at once, so cursor-agent's writes and checkpoints are never
// held up for long. Status comes from the records (a step without tool calls ends the
// turn); the cursor-agent process holding store.db open (or the only one in the chat's
// cwd) marks the chat alive. On Linux cursor-agent hides its open files and cwd, so its
// processes are matched to chats by argv and start time instead (matchHidden).
// Permission prompts aren't recorded.
type CursorSource struct {
	Dirs      func() []CursorDir
	Procs     CodexProcs
	Cwd       func(pid int) string
	OpenFiles func(pid int) []string
	// ProcTTL overrides procTableTTL (negative: every time).
	ProcTTL time.Duration

	// Gone reports that a process has exited, cheaply (nil: procGone).
	Gone func(pid int) bool

	mu     sync.Mutex
	alive  map[string]int        // chats alive at the last discovery → their process
	metas  map[string]cursorMeta // chat dir → its meta.json
	titles map[string]string     // session key → the title last reported
	finder *procFinder
}

// cursorReadMax caps the messages one Read turns into events; the registry reads the
// rest on the next poll.
const cursorReadMax = 400

// Agent implements Source.
func (c *CursorSource) Agent() string { return "cursor" }

// Discover implements Source. A chat's change time is the later of store.db's and its
// WAL's (writes land in the WAL until a checkpoint); its size is their sum.
func (c *CursorSource) Discover(_ context.Context, since time.Time) ([]Session, error) {
	if c.Dirs == nil {
		return nil, nil
	}
	c.mu.Lock()
	prevAlive := c.alive
	c.mu.Unlock()
	finder := c.procFinder()
	// A process that held a chat at the last discovery and has exited since: list the
	// processes again, so its chat goes done now rather than when the list expires.
	gone := c.Gone
	if gone == nil {
		gone = procGone
	}
	for _, pid := range prevAlive {
		if pid > 0 && gone(pid) {
			finder.expire()
			break
		}
	}
	procs := finder.running()
	var chats []*cursorChat
	seen := map[string]bool{}
	for _, d := range c.Dirs() {
		if d.Dir == "" || seen[d.Dir] {
			continue
		}
		seen[d.Dir] = true
		// Every chat with a meta.json: one without a store yet (cursor-agent writes it on
		// the first prompt) is no session, but still the chat its process is in.
		// Sub-agents' chats have no meta.json: part of their parent's work.
		metas, _ := filepath.Glob(filepath.Join(d.Dir, "chats", "*", "*", "meta.json"))
		for _, m := range metas {
			dir := filepath.Dir(m)
			meta := c.metaOf(dir)
			if meta.cwd == "" {
				continue
			}
			ch := &cursorChat{account: d.Account, id: filepath.Base(dir), dir: dir, meta: meta}
			path := filepath.Join(dir, "store.db")
			if info, err := os.Stat(path); err == nil && info.Mode().IsRegular() {
				ch.store, ch.mod, ch.size = path, info.ModTime(), info.Size()
				// An empty WAL holds no writes (a reader can leave one behind): only one
				// with data counts as a change.
				if w, err := os.Stat(path + "-wal"); err == nil && w.Size() > 0 {
					ch.size += w.Size()
					if w.ModTime().After(ch.mod) {
						ch.mod = w.ModTime()
					}
				}
			}
			chats = append(chats, ch)
		}
	}
	for _, ch := range chats {
		if ch.store != "" {
			dir := ch.dir
			ch.proc = finder.holder(procs, func(f string) bool { return strings.HasPrefix(f, dir+string(filepath.Separator)) }, ch.meta.cwd)
		}
	}
	c.matchHidden(c.hiddenProcs(procs), chats, prevAlive)
	nowAlive := map[string]int{}
	var out []Session
	for _, ch := range chats {
		if ch.store == "" {
			continue
		}
		key := ch.key()
		p := ch.proc
		_, wasAlive := prevAlive[key]
		if ch.mod.Before(since) && p == nil && !wasAlive {
			continue
		}
		s := Session{Agent: "cursor", Account: ch.account, ID: ch.id, Path: ch.store, Cwd: ch.meta.cwd, Size: ch.size, ModTime: ch.mod}
		switch {
		case p != nil:
			nowAlive[key] = p.pid
			s.Alive, s.PID, s.Ancestors = true, p.pid, p.ancestors
		case wasAlive:
			s.Status = protocol.ChatStatusDone
		}
		out = append(out, s)
	}
	c.mu.Lock()
	c.alive = nowAlive
	c.mu.Unlock()
	return out, nil
}

// cursorChat is one chat dir a discovery found.
type cursorChat struct {
	account, id, dir string
	meta             cursorMeta
	store            string // store.db; "" before the chat's first prompt
	mod              time.Time
	size             int64
	proc             *agentProc // the process the chat is alive in
}

func (ch *cursorChat) key() string { return "cursor/" + ch.account + "/" + ch.id }

// hiddenProc is a cursor-agent process whose open files and cwd can't be read.
type hiddenProc struct {
	*agentProc
	argv []string
	cwd  string // its --workspace, else its parent's cwd; "" when unknown
}

// cursorCreatedSlack is how much earlier than its process's start a chat's createdAtMs
// may be and still count as created by it (start times are in clock ticks).
const cursorCreatedSlack = time.Second

// hiddenProcs lists the interactive cursor-agent processes whose open files and cwd
// can't be read. On Linux cursor-agent makes itself non-dumpable, so /proc/<pid>/fd and
// cwd belong to root even for its own user; its stat and cmdline stay readable.
func (c *CursorSource) hiddenProcs(procs []agentProc) []hiddenProc {
	var out []hiddenProc
	for i := range procs {
		p := &procs[i]
		if p.server || p.open != nil || p.cwd != "" {
			continue
		}
		h := hiddenProc{agentProc: p, argv: c.Procs.Argv(p.pid)}
		h.cwd = cursorWorkspaceArg(h.argv)
		if h.cwd == "" && c.Cwd != nil && len(p.ancestors) > 0 {
			// The shell that started it waits in the dir it was started from.
			h.cwd = c.Cwd(p.ancestors[0])
		}
		out = append(out, h)
	}
	return out
}

// cursorWorkspaceArg is the --workspace argv names ("" if none).
func cursorWorkspaceArg(argv []string) string {
	for i, a := range argv {
		if v, ok := strings.CutPrefix(a, "--workspace="); ok {
			return v
		}
		if a == "--workspace" && i+1 < len(argv) {
			return argv[i+1]
		}
	}
	return ""
}

// matchHidden gives each hidden process the chat it is in, among the chats no process
// holds (SYR-GWCQM). A process keeps the chat it was in at the last discovery while it
// runs, unless a chat was created in the same cwd since (it started a new one). Otherwise processes
// go newest first, and each takes one chat, the first of:
//
//  1. the chat its argv names (--resume <chat id>);
//  2. a chat created since it started, the newest, one in its cwd first;
//  3. a chat in its cwd written since it started, the latest written (a chat resumed
//     from inside cursor-agent).
//
// Going newest first, a chat created after two processes started goes to the later one:
// the earlier one's own chat is older.
func (c *CursorSource) matchHidden(hidden []hiddenProc, chats []*cursorChat, prev map[string]int) {
	if len(hidden) == 0 {
		return
	}
	sort.SliceStable(hidden, func(i, j int) bool { return hidden[i].start.After(hidden[j].start) })
	taken := map[*cursorChat]bool{}
	held := map[int]*cursorChat{} // pid → the chat it was in at the last discovery
	for _, ch := range chats {
		if ch.proc != nil {
			taken[ch] = true
		}
	}
	for _, ch := range chats {
		if pid, ok := prev[ch.key()]; ok && !taken[ch] && held[pid] == nil {
			for _, h := range hidden {
				if h.pid == pid {
					held[pid], taken[ch] = ch, true
				}
			}
		}
	}
	for _, h := range hidden {
		cur := held[h.pid]
		var best *cursorChat
		bestRank, bestAt := 0, time.Time{}
		for _, ch := range chats {
			if taken[ch] {
				continue
			}
			created := !ch.meta.created.IsZero() && !h.start.IsZero() && !ch.meta.created.Before(h.start.Add(-cursorCreatedSlack))
			sameDir := h.cwd != "" && samePath(h.cwd, ch.meta.cwd)
			rank, at := 0, time.Time{}
			switch {
			case cur != nil:
				// A new chat (none held it), in the same workspace.
				_, wasHeld := prev[ch.key()]
				if wasHeld || !created || !ch.meta.created.After(cur.meta.created) || !samePath(ch.meta.cwd, cur.meta.cwd) {
					continue
				}
				rank, at = 4, ch.meta.created
			case slices.Contains(h.argv, ch.id) || slices.Contains(h.argv, "--resume="+ch.id):
				rank = 9
			case created:
				rank, at = 4, ch.meta.created
			case sameDir && !h.start.IsZero() && ch.store != "" && !ch.mod.Before(h.start):
				rank, at = 2, ch.mod
			default:
				continue
			}
			if rank < 9 && sameDir {
				rank++
			}
			if best == nil || rank > bestRank || rank == bestRank && at.After(bestAt) {
				best, bestRank, bestAt = ch, rank, at
			}
		}
		switch {
		case best != nil:
			if cur != nil {
				taken[cur] = false // it left that chat for a new one
			}
			taken[best] = true
			best.proc = h.agentProc
		case cur != nil:
			cur.proc = h.agentProc
		}
	}
}

func (c *CursorSource) procFinder() *procFinder {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.finder == nil {
		c.finder = &procFinder{procs: c.Procs, cwd: c.Cwd, openFiles: c.OpenFiles, ttl: c.ProcTTL, isAgentArgv: isCursorProc,
			isServer: func(argv []string) bool {
				// Syre's own cursor chats (cursor-agent [--force] acp), and the
				// worker-server a chat leaves running in its cwd after it exits (it holds
				// no chat store): neither is matched to a chat by cwd.
				for _, a := range argv[min(1, len(argv)):] {
					if a == "acp" || a == "worker-server" {
						return true
					}
				}
				return false
			}}
	}
	return c.finder
}

// isCursorProc reports a cursor-agent process: the executable itself, or the JavaScript
// runtime its launcher execs with argv[0] set to its own path (and versions/<v>/index.js).
// The Cursor desktop app ("Cursor") is not one.
func isCursorProc(name string, argv func() []string) bool {
	base := strings.TrimSuffix(strings.ToLower(filepath.Base(filepath.ToSlash(name))), ".exe")
	if base == "cursor-agent" {
		return true
	}
	// On Linux the name is the main thread's: "MainThread" for cursor-agent's node.
	if base != "mainthread" && !strings.HasPrefix(base, "node") {
		return false
	}
	a := argv()
	for _, s := range a[:min(2, len(a))] {
		if strings.Contains(filepath.ToSlash(strings.ToLower(s)), "cursor-agent") {
			return true
		}
	}
	return false
}

// cursorMeta is what a chat's meta.json tells.
type cursorMeta struct {
	cwd     string
	created time.Time // zero if not recorded
}

// metaOf reads the chat's meta.json (cached once it names a cwd).
func (c *CursorSource) metaOf(dir string) cursorMeta {
	c.mu.Lock()
	m, ok := c.metas[dir]
	c.mu.Unlock()
	if ok {
		return m
	}
	b, err := os.ReadFile(filepath.Join(dir, "meta.json"))
	if err != nil || len(b) > 64<<10 {
		return cursorMeta{}
	}
	var raw struct {
		Cwd       string `json:"cwd"`
		CreatedAt int64  `json:"createdAtMs"`
	}
	if json.Unmarshal(b, &raw) != nil || raw.Cwd == "" {
		return cursorMeta{}
	}
	m.cwd = raw.Cwd
	if raw.CreatedAt > 0 {
		m.created = time.UnixMilli(raw.CreatedAt)
	}
	c.mu.Lock()
	if c.metas == nil || len(c.metas) > 4096 {
		c.metas = map[string]cursorMeta{}
	}
	c.metas[dir] = m
	c.mu.Unlock()
	return m
}

// Read implements Source. The offset is the number of the conversation's messages
// already turned into events.
func (c *CursorSource) Read(ctx context.Context, s Session, offset int64) ([]protocol.AgentChatEvent, int64, error) {
	conv, err := readCursorStore(ctx, s.Path, int(offset), cursorReadMax)
	if err != nil {
		return nil, offset, err
	}
	title := ""
	c.mu.Lock()
	if conv.title != "" && conv.title != "New Agent" && c.titles[s.Key()] != conv.title {
		if c.titles == nil || len(c.titles) > 4096 {
			c.titles = map[string]string{}
		}
		title, c.titles[s.Key()] = conv.title, conv.title
	}
	c.mu.Unlock()
	if conv.total <= int(offset) {
		// Nothing new, or cursor-agent rewrote the history shorter (a summary): keep
		// going from its end, still reporting a retitle if the name changed.
		if title != "" {
			return []protocol.AgentChatEvent{{Kind: protocol.EventTitle, Text: chat.Truncate(title, 200), At: s.ModTime, AgentSessionID: s.ID}}, int64(conv.total), nil
		}
		return nil, int64(conv.total), nil
	}
	evs := CursorEvents(s.ID, title, conv.messages, s.ModTime)
	return evs, offset + int64(len(conv.ids)), nil
}

// cursorConversation is what one read of a chat store found.
type cursorConversation struct {
	title    string
	total    int      // messages in the conversation
	ids      []string // the ones read (from the offset, at most the read limit)
	messages []cursorMessage
}

type cursorMessage struct {
	BlobID  string
	ID      string         `json:"id"`
	Role    string         `json:"role"`
	Content jsontext.Value `json:"content"`
	// ProviderOptions: a tool message's carry what its result did (cursor_jobs.go).
	ProviderOptions jsontext.Value `json:"providerOptions"`
}

// cursorBlobTable is where a store keeps its content-addressed blobs: cursor-agent's
// store.db in blobs(id, data); grok 2.0's agent host (a Cursor agent host) in
// cursorDiskKV(key, value) under "agentKv:blob:<id>".
type cursorBlobTable struct{ table, idCol, dataCol, prefix string }

var (
	cursorStoreBlobs = cursorBlobTable{table: "blobs", idCol: "id", dataCol: "data"}
	grokHostBlobs    = cursorBlobTable{table: "cursorDiskKV", idCol: "key", dataCol: "value", prefix: "agentKv:blob:"}
)

func readCursorStore(ctx context.Context, path string, offset, limit int) (cursorConversation, error) {
	var conv cursorConversation
	db, err := openReadOnlySQLite(path)
	if err != nil {
		return conv, err
	}
	defer db.Close()
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	var hexMeta string
	if err := db.QueryRowContext(ctx, `SELECT value FROM meta WHERE key = '0'`).Scan(&hexMeta); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return conv, nil // a chat with no conversation yet
		}
		return conv, err
	}
	raw, err := hex.DecodeString(strings.TrimSpace(hexMeta))
	if err != nil {
		return conv, err
	}
	var meta struct {
		Name string `json:"name"`
		Root string `json:"latestRootBlobId"`
	}
	if err := json.Unmarshal(raw, &meta); err != nil {
		return conv, err
	}
	conv, err = readCursorBlobs(ctx, db, cursorStoreBlobs, meta.Root, offset, limit)
	conv.title = meta.Name
	return conv, err
}

// readCursorBlobs reads a conversation from its root blob: the message blob ids in order
// (cursorRootMessageIDs), then the messages from offset, at most limit of them.
func readCursorBlobs(ctx context.Context, db *sql.DB, t cursorBlobTable, rootID string, offset, limit int) (cursorConversation, error) {
	var conv cursorConversation
	if rootID == "" {
		return conv, nil
	}
	var root []byte
	q := `SELECT ` + t.dataCol + ` FROM ` + t.table + ` WHERE ` + t.idCol + ` = ?`
	if err := db.QueryRowContext(ctx, q, t.prefix+rootID).Scan(&root); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return conv, nil
		}
		return conv, err
	}
	all := cursorRootMessageIDs(root)
	conv.total = len(all)
	if offset >= len(all) {
		return conv, nil
	}
	conv.ids = all[offset:min(len(all), offset+limit)]
	blobs := make(map[string][]byte, len(conv.ids))
	const chunk = 200
	for i := 0; i < len(conv.ids); i += chunk {
		part := conv.ids[i:min(len(conv.ids), i+chunk)]
		args := make([]any, len(part))
		for j, id := range part {
			args[j] = t.prefix + id
		}
		rows, err := db.QueryContext(ctx, `SELECT `+t.idCol+`, `+t.dataCol+` FROM `+t.table+` WHERE `+t.idCol+` IN (?`+strings.Repeat(",?", len(part)-1)+`)`, args...)
		if err != nil {
			return conv, err
		}
		for rows.Next() {
			var id string
			var data []byte
			if rows.Scan(&id, &data) == nil {
				blobs[strings.TrimPrefix(id, t.prefix)] = data
			}
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return conv, err
		}
	}
	for _, id := range conv.ids {
		var m cursorMessage
		if json.Unmarshal(blobs[id], &m) != nil || m.Role == "" {
			continue // not a message (or missing): skipped, still counted
		}
		m.BlobID = id
		conv.messages = append(conv.messages, m)
	}
	return conv, nil
}

// cursorRootMessageIDs reads the root blob's field 1 (repeated bytes): the message blob
// ids, in order, as hex (the blobs table's ids).
func cursorRootMessageIDs(b []byte) []string {
	var out []string
	for i := 0; i < len(b); {
		key, n := uvarint(b[i:])
		if n <= 0 {
			break
		}
		i += n
		switch key & 7 {
		case 0:
			_, n = uvarint(b[i:])
			if n <= 0 {
				return out
			}
			i += n
		case 1:
			i += 8
		case 5:
			i += 4
		case 2:
			l, n := uvarint(b[i:])
			if n <= 0 || uint64(len(b)-i-n) < l {
				return out
			}
			i += n
			if key>>3 == 1 {
				out = append(out, hex.EncodeToString(b[i:i+int(l)]))
			}
			i += int(l)
		default:
			return out
		}
	}
	return out
}

// uvarint decodes a protobuf varint (n <= 0 when b is short or it overflows).
func uvarint(b []byte) (uint64, int) {
	var x uint64
	var s uint
	for i, c := range b {
		if i == 10 {
			return 0, -1
		}
		if c < 0x80 {
			return x | uint64(c)<<s, i + 1
		}
		x |= uint64(c&0x7f) << s
		s += 7
	}
	return 0, 0
}

type cursorPart struct {
	Type       string         `json:"type"`
	Text       string         `json:"text"`
	ToolCallID string         `json:"toolCallId"`
	ToolName   string         `json:"toolName"`
	Args       jsontext.Value `json:"args"`
	Result     jsontext.Value `json:"result"`
	IsError    bool           `json:"isError"`
}

var (
	cursorQueryRe     = regexp.MustCompile(`(?s)<user_query>(.*?)</user_query>`)
	cursorTimestampRe = regexp.MustCompile(`<timestamp>([^<]*)</timestamp>`)
)

// cursorTimestamp parses the <timestamp> cursor-agent puts in a prompt
// ("Friday, Nov 13, 2026, 7:54 PM (UTC-5)"); zero when it can't.
func cursorTimestamp(s string) time.Time {
	s = strings.TrimSpace(s)
	open := strings.LastIndex(s, "(UTC")
	if open < 0 || !strings.HasSuffix(s, ")") {
		return time.Time{}
	}
	off := s[open+4 : len(s)-1]
	s = strings.TrimSpace(s[:open])
	if _, rest, ok := strings.Cut(s, ", "); ok {
		s = rest // drop the weekday
	}
	secs := 0
	if off != "" {
		sign := 1
		switch off[0] {
		case '-':
			sign = -1
			off = off[1:]
		case '+':
			off = off[1:]
		}
		h, m, _ := strings.Cut(off, ":")
		var hh, mm int
		for _, r := range h {
			hh = hh*10 + int(r-'0')
		}
		for _, r := range m {
			mm = mm*10 + int(r-'0')
		}
		secs = sign * (hh*3600 + mm*60)
	}
	t, err := time.ParseInLocation("Jan 2, 2006, 3:04 PM", s, time.FixedZone("", secs))
	if err != nil {
		return time.Time{}
	}
	return t
}

// CursorEvents turns a chat's messages (in order) into normalized events:
//
//   - a user message with a <user_query>: user_message (the query), status working; other
//     user messages (rules, environment, reminders) and system ones are skipped;
//   - assistant text: message; tool-call parts: tool_call running; a step without tool
//     calls ends the turn (turn_end, status idle);
//   - tool-result parts: tool_call completed (failed when marked an error);
//   - background shells and sub-agents: job events (cursor_jobs.go); a user message that
//     tells the model a background job ended ends that job and is no prompt.
//
// Messages carry no times: events of a turn take its prompt's <timestamp>, and those
// after the batch's last prompt take mod (the store's last write). A non-empty title
// (cursor-agent named the chat) comes first.
func CursorEvents(sessionID, title string, msgs []cursorMessage, mod time.Time) []protocol.AgentChatEvent {
	var out []protocol.AgentChatEvent
	last := -1
	for i, m := range msgs {
		if m.Role == "user" && cursorQueryRe.Match(m.Content) {
			last = i
		}
	}
	at := mod
	status := ""
	tools := map[string]*protocol.AgentToolCall{}
	made := map[string]cursorToolUse{} // tool calls of this batch, for their results' jobs
	add := func(ev protocol.AgentChatEvent) {
		ev.At, ev.AgentSessionID = at, sessionID
		if ev.Kind == protocol.EventStatus {
			if ev.Status == status {
				return
			}
			status = ev.Status
		}
		out = append(out, ev)
	}
	set := func(s string) { add(protocol.AgentChatEvent{Kind: protocol.EventStatus, Status: s}) }
	if title != "" {
		add(protocol.AgentChatEvent{Kind: protocol.EventTitle, Text: chat.Truncate(title, 200)})
	}
	for i, m := range msgs {
		var parts []cursorPart
		var text string
		if json.Unmarshal(m.Content, &text) != nil {
			_ = json.Unmarshal(m.Content, &parts)
		} else {
			parts = []cursorPart{{Type: "text", Text: text}}
		}
		switch m.Role {
		case "user":
			var all strings.Builder
			for _, p := range parts {
				if p.Type == "text" {
					all.WriteString(p.Text)
				}
			}
			// cursor-agent telling the model background jobs ended: their end, no prompt.
			if jobs, ok := cursorNotificationJobs(all.String()); ok {
				if i == last {
					at = mod
				}
				for _, j := range jobs {
					add(protocol.AgentChatEvent{Kind: protocol.EventJob, Job: j})
				}
				if cursorQueryRe.MatchString(all.String()) {
					set(protocol.ChatStatusWorking) // the model takes a turn to report it
				}
				continue
			}
			q := cursorQueryRe.FindStringSubmatch(all.String())
			if q == nil {
				continue
			}
			at = mod
			if i != last {
				if ts := cursorTimestampRe.FindStringSubmatch(all.String()); ts != nil {
					if t := cursorTimestamp(ts[1]); !t.IsZero() {
						at = t
					}
				}
			}
			if prompt := strings.TrimSpace(q[1]); prompt != "" {
				add(protocol.AgentChatEvent{Kind: protocol.EventUserMessage, MessageID: m.BlobID, Text: redactCut(prompt, claudePromptMax)})
				set(protocol.ChatStatusWorking)
			}
		case "assistant":
			calls := 0
			var b strings.Builder
			for _, p := range parts {
				switch p.Type {
				case "text":
					b.WriteString(p.Text)
				case "tool-call":
					calls++
					var call cursorToolUse
					call.name, call.args = cursorUnwrap(p.ToolName, p.Args)
					made[p.ToolCallID] = call
					tc := cursorToolCall(p.ToolCallID, call.name, call.args)
					tools[p.ToolCallID] = tc
					cp := *tc
					set(protocol.ChatStatusWorking)
					add(protocol.AgentChatEvent{Kind: protocol.EventToolCall, ToolCall: &cp})
					if j := cursorStartJob(p.ToolCallID, call); j != nil {
						add(protocol.AgentChatEvent{Kind: protocol.EventJob, Job: j})
					}
				}
			}
			if t := strings.TrimSpace(b.String()); t != "" {
				set(protocol.ChatStatusWorking)
				add(protocol.AgentChatEvent{Kind: protocol.EventMessage, MessageID: cmpOr(m.ID, m.BlobID), Text: redactCut(t, claudeMessageMax)})
			}
			// A batch that continues a turn starts with no status: its final step still
			// ends the turn.
			if calls == 0 && status != protocol.ChatStatusIdle {
				add(protocol.AgentChatEvent{Kind: protocol.EventTurnEnd, StopReason: "end_turn"})
				set(protocol.ChatStatusIdle)
			}
		case "tool":
			results := 0
			for _, p := range parts {
				if p.Type == "tool-result" {
					results++
				}
			}
			for _, p := range parts {
				if p.Type != "tool-result" {
					continue
				}
				call, ok := made[p.ToolCallID]
				if !ok {
					call.name, _ = cursorUnwrap(p.ToolName, nil)
				}
				tc := tools[p.ToolCallID]
				if tc == nil {
					tc = cursorToolCall(p.ToolCallID, call.name, nil)
				}
				delete(tools, p.ToolCallID)
				delete(made, p.ToolCallID)
				done := *tc
				done.Status = "completed"
				if p.IsError {
					done.Status = "failed"
				}
				var res string
				if json.Unmarshal(p.Result, &res) != nil {
					res = string(p.Result)
				}
				if done.Kind == "execute" {
					if code, ok := cursorOutputExitCode(res); ok {
						done.ExitCode = &code
						if code != 0 {
							done.Status = "failed"
						}
					}
				}
				done.Output = chat.Redact(chat.Truncate(res, 4000))
				var opts jsontext.Value
				if results == 1 { // the message's options describe its only result
					opts = m.ProviderOptions
				}
				if j := cursorResultJob(p, call, opts, res); j != nil {
					add(protocol.AgentChatEvent{Kind: protocol.EventJob, Job: j})
				}
				add(protocol.AgentChatEvent{Kind: protocol.EventToolCall, ToolCall: &done})
			}
		}
	}
	return out
}

var cursorExitCodeRe = regexp.MustCompile(`(?i)^Exit code:\s*(-?\d+)$`)

// cursorOutputExitCode reads a finished Shell result's leading "Exit code: N" line.
func cursorOutputExitCode(res string) (int, bool) {
	line, _, _ := strings.Cut(res, "\n")
	m := cursorExitCodeRe.FindStringSubmatch(strings.TrimSpace(line))
	if m == nil {
		return 0, false
	}
	n, err := strconv.Atoi(m[1])
	return n, err == nil
}

// cursorToolCall describes a cursor-agent tool call from its name and arguments.
func cursorToolCall(id, name string, args jsontext.Value) *protocol.AgentToolCall {
	tc := &protocol.AgentToolCall{ID: id, Name: name, Status: "running", Kind: "other", Title: name,
		Input: chat.Redact(chat.TruncateJSON(string(args), 4000))}
	var a struct {
		Command     string `json:"command"`
		Path        string `json:"path"`
		FilePath    string `json:"file_path"`
		TargetFile  string `json:"target_file"`
		Pattern     string `json:"pattern"`
		Glob        string `json:"glob_pattern"`
		URL         string `json:"url"`
		Description string `json:"description"`
	}
	_ = json.Unmarshal(args, &a)
	path := cmpOr(a.Path, cmpOr(a.FilePath, a.TargetFile))
	switch strings.ToLower(name) {
	case "shell", "bash", "run_terminal_cmd":
		tc.Kind = "execute"
		if a.Command != "" {
			tc.Title = "Run: " + chat.Redact(chat.Truncate(a.Command, 200))
		}
	case "edit", "write", "strreplace", "str_replace", "multiedit", "edit_file", "search_replace", "delete", "delete_file", "applypatch", "apply_patch":
		tc.Kind = "edit"
		if path != "" {
			tc.Paths = []string{path}
			tc.Title = "Edit: " + path
		}
	case "read", "read_file":
		tc.Kind = "read"
		if path != "" {
			tc.Paths = []string{path}
			tc.Title = "Read: " + path
		}
	case "grep", "glob", "codebase_search", "file_search", "list_dir", "ls":
		tc.Kind = "search"
		if q := cmpOr(a.Pattern, a.Glob); q != "" {
			tc.Title = name + ": " + chat.Truncate(q, 120)
		}
	case "websearch", "web_search", "webfetch", "fetch":
		tc.Kind = "fetch"
		if a.URL != "" {
			tc.Title = "Fetch: " + chat.Truncate(a.URL, 200)
		}
	case "task", "agent":
		tc.Kind = "think"
		if a.Description != "" {
			tc.Title = "Agent: " + chat.Truncate(a.Description, 200)
		}
	}
	return tc
}
