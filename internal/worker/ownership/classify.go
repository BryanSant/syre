// Package ownership decides who owns what syred sees running: every session's work nests
// under the agent that owns it (docs/design/activity.md, "The ownership tree").
//
//   - A row is a root agent process: an agent CLI with no other agent process among its
//     ancestors. One root process is one row for its whole life (Rows).
//   - The process tree is authoritative: shells, servers and agent CLIs under an agent
//     process hang under its row (Walk).
//   - A process's conversations belong to its row: /clear, /resume and launch
//     placeholders only change which conversation the row shows (Rows).
//   - Sub-agents attach through the agent's own parent link; a tool call's shell nests
//     under the sub-agent running that call (Build).
//
// Everything here is deterministic and free of I/O: callers read the process table and
// the agents' stores, this package decides.
package ownership

import (
	"path/filepath"
	"runtime"
	"strings"
)

// agentBinaries maps an agent CLI's executable name to the agent.
var agentBinaries = map[string]string{
	"claude":       "claude",
	"agy":          "agy",
	"codex":        "codex",
	"grok":         "grok",
	"copilot":      "copilot",
	"cursor-agent": "cursor",
	"muse":         "muse",
	"opencode":     "opencode",
	// npm's opencode-ai copies its platform binary to bin/opencode.exe on every OS.
	"opencode.exe": "opencode",
	"kiro-cli":     "kiro",
	"pi":           "pi",
}

// scriptAgents finds agents that run as a script of a JavaScript runtime, by a marker in
// its first arguments: an npm-installed copilot runs node .../@github/copilot/index.js
// (not @github/copilot-language-server, an editor's), and pi runs its package's
// dist/bundle/cli.js (@mariozechner/ is the package's name before 1.0).
var scriptAgents = []struct{ marker, agent string }{
	{"@github/copilot/", "copilot"},
	{"@earendil-works/pi-coding-agent/", "pi"},
	{"@mariozechner/pi-coding-agent/", "pi"},
}

// AgentOf names the agent CLI a process runs, or "". argv is read only when the name
// alone can't tell (a JavaScript runtime, a versioned binary). Executable names match
// exactly outside Windows, so a desktop app ("Claude", "Cursor") is not taken for its
// CLI; on Windows they match case-insensitively without .exe, and an installed desktop
// app's claude.exe is told apart by its path. Codex's background servers (app-server,
// mcp-server) are not user sessions and are not agents here.
func AgentOf(name string, argv func() []string) string {
	base := filepath.Base(filepath.ToSlash(name))
	if i := strings.LastIndexAny(base, `\`); i >= 0 {
		base = base[i+1:]
	}
	if runtime.GOOS == "windows" {
		base = strings.TrimSuffix(strings.ToLower(base), ".exe")
	}
	if agent, ok := agentBinaries[base]; ok {
		if runtime.GOOS == "windows" && agent == "claude" {
			if a := argv(); len(a) > 0 && strings.Contains(strings.ToLower(a[0]), "anthropicclaude") {
				return "" // the Claude desktop app
			}
		}
		if agent == "codex" && isCodexServerArgv(argv()) || agent == "claude" && isClaudeHostArgv(argv()) {
			return ""
		}
		return agent
	}
	rt := strings.TrimSuffix(strings.ToLower(base), ".exe")
	if versionName(rt) || strings.HasPrefix(rt, "agent-host") || strings.HasPrefix(rt, "grok-") {
		// (grok links to the binary it downloaded: ~/.grok/downloads/agent-host-2.0.5-macos-aarch64,
		// grok-macos-aarch64; macOS names the process after it.)
		// A versioned executable behind a symlink (~/.local/bin/claude →
		// ~/.local/share/claude/versions/2.1.332): the OS names the process by the file,
		// argv[0] by the command the user typed.
		if a := argv(); len(a) > 0 {
			if agent, ok := agentBinaries[argv0Name(a)]; ok && !(agent == "claude" && isClaudeHostArgv(a)) {
				return agent
			}
		}
		return ""
	}
	// Recent node names its main thread, and so the process on Linux: "node-MainThread";
	// a single-executable app (copilot) shows just "MainThread", its argv[0] the command.
	if rt != "node" && rt != "bun" && rt != "mainthread" && !strings.HasPrefix(rt, "node-") {
		return ""
	}
	a := argv()
	if len(a) > 0 {
		if agent, ok := agentBinaries[argv0Name(a)]; ok {
			return agent
		}
	}
	// A script started through its #! line by the npm link on PATH: the kernel hands the
	// runtime the link's path (node ~/.npm-global/bin/pi), not the package file it targets.
	if len(a) > 1 {
		if agent, ok := agentBinaries[argv0Name(a[1:])]; ok {
			return agent
		}
	}
	for i := 0; i < len(a) && i < 3; i++ {
		arg := strings.ToLower(strings.ReplaceAll(a[i], `\`, "/"))
		for _, m := range scriptAgents {
			if strings.Contains(arg, m.marker) {
				return m.agent
			}
		}
	}
	return ""
}

// isCodexServerArgv reports Codex's background server/daemon helpers (app-server,
// mcp-server, or anything launched from packages/app-server-daemon/), which are not
// interactive user sessions.
func isCodexServerArgv(a []string) bool {
	if len(a) == 0 {
		return false
	}
	if strings.Contains(strings.ToLower(strings.ReplaceAll(a[0], `\`, "/")), "/app-server-daemon/") {
		return true
	}
	for _, arg := range a[1:] {
		if arg == "app-server" || arg == "mcp-server" {
			return true
		}
	}
	return false
}

// isClaudeHostArgv reports claude's own helpers that run no conversation: its daemon
// ("claude daemon run") and the pty host it starts each background session under
// ("claude --bg-pty-host <pipe> ... -- claude --session-id ..."). A background
// session's claude runs under both, and is a conversation of its own, not an agent
// nested in another.
func isClaudeHostArgv(a []string) bool {
	if len(a) < 2 {
		return false
	}
	if a[1] == "daemon" {
		return true
	}
	for _, arg := range a[1:] {
		if arg == "--" {
			return false // what follows is the command the host runs
		}
		if arg == "--bg-pty-host" {
			return true
		}
	}
	return false
}

// argv0Name is the command a process was started as: argv[0]'s base name, lower case,
// without .exe.
func argv0Name(a []string) string {
	if len(a) == 0 {
		return ""
	}
	return strings.TrimSuffix(strings.ToLower(filepath.Base(strings.ReplaceAll(a[0], `\`, "/"))), ".exe")
}

// versionName reports a process name that is a version ("2.1.332"): digits and dots.
func versionName(n string) bool {
	if n == "" || n[0] < '0' || n[0] > '9' {
		return false
	}
	return strings.Trim(n, "0123456789.") == "" && strings.Contains(n, ".")
}

// shellNames are the executables counted as shells.
var shellNames = map[string]bool{
	"sh": true, "bash": true, "zsh": true, "fish": true, "dash": true, "ksh": true,
	"mksh": true, "ash": true, "csh": true, "tcsh": true, "nu": true,
	"pwsh": true, "powershell": true, "cmd": true,
}

// IsShell reports whether an executable name is a shell.
func IsShell(name string) bool {
	n := strings.ToLower(filepath.Base(strings.TrimPrefix(strings.TrimSpace(name), "-")))
	n = strings.TrimSuffix(n, ".exe")
	return shellNames[n]
}

// IsServerArgv reports a long-lived helper an agent runs for itself rather than a
// command: a stdio MCP server (`cmd /c npx ^@playwright/mcp@latest^` on Windows, `npx -y
// @modelcontextprotocol/server-x`, `uvx mcp-server-y`) or a language server, whether
// started directly or wrapped in a shell.
func IsServerArgv(argv []string) bool {
	if len(argv) == 0 {
		return false
	}
	// Flatten any `sh -c "..."` / `cmd /c ...` command string into whitespace tokens.
	var tokens []string
	for _, a := range argv {
		for _, tok := range strings.Fields(a) {
			tok = strings.ReplaceAll(tok, "^", "")
			tok = strings.Trim(tok, `"'`)
			if tok != "" {
				tokens = append(tokens, strings.ToLower(strings.ReplaceAll(tok, `\`, "/")))
			}
		}
	}
	hasRunner, hasMCP := false, false
	for i, tok := range tokens {
		base := strings.TrimSuffix(strings.TrimSuffix(filepath.Base(tok), ".exe"), ".cmd")
		switch base {
		case "npx", "npx-cli.js", "uvx", "bunx", "pnpm", "node", "python", "python3", "bun", "deno":
			hasRunner = true
			continue
		case "gopls", "rust-analyzer", "clangd", "pyright-langserver", "typescript-language-server", "jdtls":
			return i == 0 || hasRunner // a language server, run directly or by a runtime
		}
		if strings.HasSuffix(base, "-language-server") || strings.Contains(tok, "-language-server/") || strings.Contains(tok, "/language-server.js") {
			return true
		}
		// Strip an npm @version suffix (@playwright/mcp@latest → @playwright/mcp).
		pkg := tok
		if idx := strings.LastIndex(pkg, "@"); idx > 0 && idx > strings.LastIndex(pkg, "/") {
			pkg = pkg[:idx]
		}
		// A path through an installed package (node_modules/@playwright/mcp/cli.js)
		// names an MCP package; a path in the user's own tree (scripts/mcp/build.js) is
		// just a command.
		installed := strings.Contains(pkg, "node_modules/") || strings.Contains(pkg, "site-packages/")
		if strings.Contains(pkg, "@modelcontextprotocol/") ||
			strings.HasSuffix(pkg, "/mcp") ||
			strings.HasSuffix(pkg, "-mcp") ||
			(installed && (strings.Contains(pkg, "/mcp/") || strings.Contains(pkg, "-mcp/"))) ||
			strings.HasPrefix(pkg, "mcp-server-") ||
			strings.Contains(pkg, "/mcp-server") ||
			pkg == "mcp-remote" {
			hasMCP = true
		}
	}
	return hasRunner && hasMCP
}
