package nowline

import (
	"net/url"
	"path"
	"strings"
	"unicode"

	"github.com/BryanSant/syre/internal/textutil"
)

// ServerSummary returns a short human-readable name for a stdio MCP or language server
// command line ("Playwright", "Chrome DevTools", "TypeScript LSP"), or "" when the
// command is not a recognised server so callers can fall back to the raw command line.
func ServerSummary(cmd string) string {
	cmd = trimEllipsis(strings.TrimSpace(cmd))
	if cmd == "" {
		return ""
	}
	toks := tokenizeServer(cmd)
	for len(toks) > 0 && isAssignment(toks[0]) {
		toks = toks[1:]
	}
	if len(toks) == 0 {
		return ""
	}
	return textutil.EllipsizeRunes(strings.TrimSpace(serverSummary(toks)), maxLen)
}

// tokenizeServer splits a cleaned server command into words, honouring quotes without
// treating backslashes as escapes (so Windows paths like C:\Users\...\playwright-mcp stay
// intact).
func tokenizeServer(s string) []string {
	var out []string
	var cur strings.Builder
	var quote byte
	has := false
	for i := 0; i < len(s); i++ {
		ch := s[i]
		if quote != 0 {
			if ch == quote {
				quote = 0
				continue
			}
			cur.WriteByte(ch)
			continue
		}
		switch ch {
		case '\'', '"':
			quote, has = ch, true
		case ' ', '\t', '\r', '\n':
			if has {
				out = append(out, cur.String())
				cur.Reset()
				has = false
			}
		default:
			cur.WriteByte(ch)
			has = true
		}
	}
	if has {
		out = append(out, cur.String())
	}
	return out
}

func serverSummary(toks []string) string {
	// Skip runner and its flags to inspect the server package, script path, or binary.
	i := skipServerRunner(toks)
	if i >= len(toks) {
		return ""
	}
	// A language server is the program itself (its binary, or its script under a
	// runner), never one of its arguments: an MCP server handed a language server's
	// path is still that MCP server.
	if name := lspName(toks[i]); name != "" {
		return name
	}
	// Check MCP server tokens (packages, module names, paths, mcp-remote).
	for j := i; j < len(toks); j++ {
		tok := toks[j]
		if strings.HasPrefix(tok, "-") {
			continue
		}
		if pkg := stripNPMVersion(tok); strings.EqualFold(pkg, "mcp-remote") {
			return mcpRemoteName(toks[j+1:])
		}
		if slug := extractMCPPackageSlug(tok); slug != "" {
			return humanizeServerSlug(slug)
		}
	}
	// Direct binary or package followed by an MCP subcommand (e.g. "serena start-mcp-server",
	// "firebase-tools@latest mcp", "ka mcp").
	if name := mcpSubcommandName(toks[i:]); name != "" {
		return name
	}
	return ""
}

// skipServerRunner advances past a package runner or runtime and its own flags
// (npx -y, uvx --from ..., pnpm dlx, python3 -m, node, bun, deno, etc.).
func skipServerRunner(toks []string) int {
	i := 0
	for i < len(toks) {
		base := serverExeBase(toks[i])
		switch base {
		case "npx", "npx-cli.js", "bunx":
			i++
			i = skipRunnerFlags(toks, i, map[string]bool{"-p": true, "--package": true, "-c": true, "--call": true})
		case "uvx":
			i++
			i = skipRunnerFlags(toks, i, map[string]bool{"--from": true, "--with": true, "--python": true, "-p": true})
		case "pnpm", "npm", "yarn":
			if i+1 < len(toks) && (toks[i+1] == "dlx" || toks[i+1] == "exec") {
				i += 2
				i = skipRunnerFlags(toks, i, map[string]bool{"-p": true, "--package": true})
				continue
			}
			return i
		case "uv":
			if i+1 < len(toks) && toks[i+1] == "run" {
				i += 2
				i = skipRunnerFlags(toks, i, map[string]bool{"--from": true, "--with": true, "--python": true, "-p": true})
				continue
			}
			if i+2 < len(toks) && toks[i+1] == "tool" && toks[i+2] == "run" {
				i += 3
				i = skipRunnerFlags(toks, i, map[string]bool{"--from": true, "--with": true, "--python": true, "-p": true})
				continue
			}
			return i
		case "node", "bun", "deno":
			i++
			for i < len(toks) && strings.HasPrefix(toks[i], "-") {
				if toks[i] == "--" {
					i++
					break
				}
				i++
			}
			if base == "deno" && i < len(toks) && toks[i] == "run" {
				i++
				for i < len(toks) && strings.HasPrefix(toks[i], "-") {
					i++
				}
			}
		case "python", "python3":
			i++
			for i < len(toks) && strings.HasPrefix(toks[i], "-") {
				if toks[i] == "-m" {
					i++
					break
				}
				i++
			}
		default:
			return i
		}
	}
	return i
}

func skipRunnerFlags(toks []string, i int, takesValue map[string]bool) int {
	for i < len(toks) && strings.HasPrefix(toks[i], "-") {
		f := toks[i]
		i++
		if f == "--" {
			break
		}
		if takesValue[f] && i < len(toks) && !strings.HasPrefix(toks[i], "-") {
			i++
		}
	}
	return i
}

func serverExeBase(tok string) string {
	s := strings.ToLower(strings.ReplaceAll(tok, `\`, "/"))
	s = path.Base(s)
	s = strings.TrimSuffix(s, ".exe")
	s = strings.TrimSuffix(s, ".cmd")
	return s
}

var shortLSPNames = map[string]string{
	"gopls":         "gopls",
	"rust-analyzer": "rust-analyzer",
	"clangd":        "clangd",
	"jdtls":         "jdtls",
}

func lspName(tok string) string {
	norm := strings.ReplaceAll(tok, `\`, "/")
	base := serverExeBase(norm)
	if name, ok := shortLSPNames[base]; ok {
		return name
	}
	if strings.HasSuffix(base, "-langserver") {
		slug := strings.TrimSuffix(base, "-langserver")
		if slug != "" {
			return humanizeServerSlug(slug)
		}
	}
	if strings.HasSuffix(base, "-language-server") {
		slug := strings.TrimSuffix(base, "-language-server")
		slug = strings.TrimPrefix(slug, "vscode-")
		if slug != "" {
			return humanizeServerSlug(slug) + " LSP"
		}
	}
	lower := strings.ToLower(norm)
	if strings.Contains(lower, "-language-server/") || strings.HasSuffix(lower, "/language-server.js") {
		if pkg := packageFromPath(norm); pkg != "" {
			slug := strings.TrimSuffix(pkg, "-language-server")
			slug = strings.TrimPrefix(slug, "vscode-")
			if slug != "" {
				return humanizeServerSlug(slug) + " LSP"
			}
		}
	}
	return ""
}

// extractMCPPackageSlug returns the unformatted server slug ("playwright",
// "chrome-devtools", "filesystem") when tok names an MCP package, module, or script path.
func extractMCPPackageSlug(tok string) string {
	norm := strings.ReplaceAll(tok, `\`, "/")
	// Strip npm version suffix (@playwright/mcp@latest → @playwright/mcp).
	pkg := stripNPMVersion(norm)
	// If tok looks like a filesystem path (more than a scoped @org/pkg), extract the
	// package segment from node_modules or the directory carrying an MCP marker.
	if isFilePathToken(pkg) {
		pkg = packageFromPath(pkg)
		if pkg == "" {
			return ""
		}
	}
	lower := strings.ToLower(pkg)
	// Scoped package: @scope/name
	if strings.HasPrefix(lower, "@") && strings.Count(lower, "/") == 1 {
		scope, name, _ := strings.Cut(lower[1:], "/")
		if !isMCPPackageName(scope, name) {
			return ""
		}
		cleaned := stripMCPAffixes(name)
		if cleaned == "" || cleaned == "server" {
			return scope
		}
		return cleaned
	}
	// Unscoped package or python module (chrome-devtools-mcp, mcp-server-sqlite, mcp_server_fetch).
	if isMCPSubcommand(lower) || !isMCPPackageName("", lower) {
		return ""
	}
	cleaned := stripMCPAffixes(lower)
	if cleaned == "" || cleaned == "server" {
		return ""
	}
	return cleaned
}

func isMCPPackageName(scope, name string) bool {
	if scope == "modelcontextprotocol" {
		return true
	}
	return name == "mcp" ||
		name == "mcp-server" ||
		name == "mcp_server" ||
		strings.HasSuffix(name, "-mcp") ||
		strings.HasSuffix(name, "_mcp") ||
		strings.HasSuffix(name, "-mcp-server") ||
		strings.HasSuffix(name, "_mcp_server") ||
		strings.HasPrefix(name, "mcp-server-") ||
		strings.HasPrefix(name, "mcp_server_") ||
		strings.HasPrefix(name, "mcp-") ||
		strings.HasPrefix(name, "mcp_")
}

func stripMCPAffixes(name string) string {
	s := name
	for _, p := range []string{"mcp-server-", "mcp_server_", "server-", "server_", "mcp-", "mcp_"} {
		if strings.HasPrefix(s, p) {
			s = strings.TrimPrefix(s, p)
			break
		}
	}
	for _, suf := range []string{"-mcp-server", "_mcp_server", "-mcp", "_mcp"} {
		if strings.HasSuffix(s, suf) {
			s = strings.TrimSuffix(s, suf)
			break
		}
	}
	if s == "mcp" || s == "mcp-server" || s == "mcp_server" {
		return ""
	}
	return strings.Trim(s, "-_")
}

func stripNPMVersion(tok string) string {
	if idx := strings.LastIndex(tok, "@"); idx > 0 && idx > strings.LastIndex(tok, "/") {
		return tok[:idx]
	}
	return tok
}

func isFilePathToken(tok string) bool {
	if strings.HasPrefix(tok, "@") && strings.Count(tok, "/") == 1 {
		return false
	}
	return strings.Contains(tok, "/") || (len(tok) >= 2 && tok[1] == ':')
}

// packageFromPath extracts an npm/package identifier from a path like
// ".../node_modules/@playwright/mcp/cli.js" or ".../chrome-devtools-mcp/dist/index.js".
func packageFromPath(p string) string {
	parts := strings.Split(strings.Trim(p, "/"), "/")
	// Prefer the segment right after node_modules (skipping .bin).
	for i := len(parts) - 1; i >= 0; i-- {
		if parts[i] == "node_modules" && i+1 < len(parts) {
			next := parts[i+1]
			if next == ".bin" && i+2 < len(parts) {
				return serverExeBase(parts[i+2])
			}
			if strings.HasPrefix(next, "@") && i+2 < len(parts) {
				return next + "/" + parts[i+2]
			}
			return next
		}
	}
	// Otherwise walk backwards for a scoped or MCP-looking directory/file segment.
	for i := len(parts) - 1; i >= 0; i-- {
		seg := parts[i]
		if i > 0 && strings.HasPrefix(parts[i-1], "@") {
			return parts[i-1] + "/" + seg
		}
		base := serverExeBase(seg)
		if isMCPPackageName("", base) || strings.HasSuffix(base, "-language-server") {
			return base
		}
	}
	return ""
}

func mcpRemoteName(rest []string) string {
	for _, tok := range rest {
		if strings.HasPrefix(tok, "-") {
			continue
		}
		if u, err := url.Parse(tok); err == nil && u.Host != "" {
			host := strings.ToLower(u.Hostname())
			// Strip common prefixes ("mcp.", "api.", "www.") and TLD to get the service name.
			for _, p := range []string{"mcp.", "api.", "www."} {
				host = strings.TrimPrefix(host, p)
			}
			if label, _, ok := strings.Cut(host, "."); ok && label != "" {
				return humanizeServerSlug(label)
			}
			return host
		}
	}
	return "MCP Remote"
}

func isMCPSubcommand(tok string) bool {
	lt := strings.ToLower(tok)
	return lt == "mcp" || lt == "start-mcp-server" || lt == "run-mcp-server" || lt == "mcp-server" || lt == "serve-mcp" || strings.HasSuffix(lt, ":mcp")
}

func mcpSubcommandName(toks []string) string {
	if len(toks) < 2 {
		return ""
	}
	hasMCPSub := false
	for _, t := range toks[1:] {
		if isMCPSubcommand(t) {
			hasMCPSub = true
			break
		}
	}
	if !hasMCPSub {
		return ""
	}
	base := serverExeBase(stripNPMVersion(toks[0]))
	if base == "" || base == "npx" || base == "uvx" || base == "node" || base == "python" || base == "python3" {
		return ""
	}
	base = strings.TrimSuffix(base, "-tools")
	base = strings.TrimSuffix(base, "-cli")
	if base == "" {
		return ""
	}
	return humanizeServerSlug(base)
}

var serverWordCasing = map[string]string{
	"ai":         "AI",
	"api":        "API",
	"aws":        "AWS",
	"bigquery":   "BigQuery",
	"cli":        "CLI",
	"cloudflare": "Cloudflare",
	"css":        "CSS",
	"db":         "DB",
	"devtools":   "DevTools",
	"fs":         "FS",
	"gcp":        "GCP",
	"github":     "GitHub",
	"gitlab":     "GitLab",
	"graphql":    "GraphQL",
	"html":       "HTML",
	"http":       "HTTP",
	"https":      "HTTPS",
	"io":         "IO",
	"javascript": "JavaScript",
	"json":       "JSON",
	"linkedin":   "LinkedIn",
	"lsp":        "LSP",
	"mcp":        "MCP",
	"mongodb":    "MongoDB",
	"mysql":      "MySQL",
	"nextjs":     "Next.js",
	"nodejs":     "Node.js",
	"openai":     "OpenAI",
	"os":         "OS",
	"pdf":        "PDF",
	"playwright": "Playwright",
	"postgres":   "PostgreSQL",
	"postgresql": "PostgreSQL",
	"sdk":        "SDK",
	"sql":        "SQL",
	"sqlite":     "SQLite",
	"ssh":        "SSH",
	"typescript": "TypeScript",
	"ui":         "UI",
	"xml":        "XML",
	"yaml":       "YAML",
	"youtube":    "YouTube",
}

func humanizeServerSlug(slug string) string {
	raw := strings.FieldsFunc(strings.TrimSpace(slug), func(r rune) bool {
		return r == '-' || r == '_' || r == '.'
	})
	if len(raw) == 0 {
		return ""
	}
	out := make([]string, 0, len(raw))
	for _, w := range raw {
		lw := strings.ToLower(w)
		if cased, ok := serverWordCasing[lw]; ok {
			out = append(out, cased)
			continue
		}
		runes := []rune(lw)
		runes[0] = unicode.ToUpper(runes[0])
		out = append(out, string(runes))
	}
	return strings.Join(out, " ")
}
