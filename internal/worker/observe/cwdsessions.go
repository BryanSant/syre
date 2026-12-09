package observe

import (
	"strings"
	"time"

	"github.com/BryanSant/syre/internal/pathutil"
	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/textutil"
	"github.com/BryanSant/syre/internal/worker/chat"
)

// Helpers for the agents whose running process holds nothing of its session open and
// names it nowhere (pi, opencode, kiro): the session a process runs is told by its cwd.

// cwdSession is a session as cwdHolders weighs it: its cwd and when it was last written.
type cwdSession struct {
	key string
	cwd string
	mod time.Time
}

// cwdStartSlack lets a session written just before its process's start time (as the
// process table rounds it) still count as that process's.
const cwdStartSlack = 2 * time.Second

// cwdHolders maps sessions to the process running each: an interactive agent process
// holds the session last written in its cwd, if that was written while it ran (a session
// older than the process is history, not what it runs: a fresh start shows no row until
// its first prompt). A cwd two processes run in is ambiguous: neither is matched.
func cwdHolders(procs []agentProc, sessions []cwdSession) map[string]*agentProc {
	type group struct {
		cwd   string
		procs []*agentProc
	}
	var groups []*group
	for i := range procs {
		p := &procs[i]
		if p.server || p.cwd == "" {
			continue
		}
		var g *group
		for _, x := range groups {
			if pathutil.SameDir(x.cwd, p.cwd) {
				g = x
				break
			}
		}
		if g == nil {
			g = &group{cwd: p.cwd}
			groups = append(groups, g)
		}
		g.procs = append(g.procs, p)
	}
	out := map[string]*agentProc{}
	for _, g := range groups {
		if len(g.procs) != 1 {
			continue
		}
		p := g.procs[0]
		var best *cwdSession
		for i := range sessions {
			s := &sessions[i]
			if s.cwd == "" || !pathutil.SameDir(s.cwd, g.cwd) {
				continue
			}
			if !p.start.IsZero() && s.mod.Before(p.start.Add(-cwdStartSlack)) {
				continue
			}
			if best == nil || s.mod.After(best.mod) {
				best = s
			}
		}
		if best != nil {
			out[best.key] = p
		}
	}
	return out
}

// cliInputMax bounds an observed call's card input.
const cliInputMax = 4000

// cliToolCall describes a tool call of pi, opencode or kiro from its tool name and its
// JSON input: the shell, file and search tools these CLIs share by name.
func cliToolCall(id, name, input string) *protocol.AgentToolCall {
	tc := &protocol.AgentToolCall{ID: id, Name: name, Status: protocol.ToolRunning, Kind: protocol.ToolOther, Title: name,
		Input: chat.Redact(chat.TruncateJSON(input, cliInputMax))}
	var args map[string]any
	_ = unmarshal([]byte(input), &args)
	str := func(keys ...string) string {
		for _, k := range keys {
			if s, ok := args[k].(string); ok && strings.TrimSpace(s) != "" {
				return strings.TrimSpace(s)
			}
		}
		return ""
	}
	path := str("path", "filePath", "file_path", "filename")
	switch strings.ToLower(name) {
	case "bash", "shell", "execute_bash", "execute_cmd":
		tc.Kind = protocol.ToolExecute
		if cmd := str("command", "cmd"); cmd != "" {
			tc.Title = "Run: " + chat.Redact(textutil.EllipsizeBytes(cmd, 200))
		}
	case "read", "fs_read", "read_file":
		tc.Kind = protocol.ToolRead
		if path != "" {
			tc.Paths, tc.Title = []string{path}, "Read: "+path
		}
	case "edit", "write", "multiedit", "patch", "apply_patch", "fs_write", "write_file":
		tc.Kind = protocol.ToolEdit
		if path != "" {
			tc.Paths, tc.Title = []string{path}, "Edit: "+path
		}
	case "grep", "glob", "find", "ls", "list", "codesearch":
		tc.Kind = protocol.ToolSearch
		if q := str("pattern", "query", "path"); q != "" {
			tc.Title = name + ": " + textutil.EllipsizeBytes(q, 200)
		}
	case "webfetch", "web_fetch", "fetch":
		tc.Kind = protocol.ToolFetch
		if u := str("url"); u != "" {
			tc.Title = "Fetch: " + u
		}
	case "task", "todowrite", "todo_list", "use_subagent":
		tc.Kind = protocol.ToolThink
	}
	chat.SetFullInput(tc, input, cliInputMax, chat.Redact)
	return tc
}
