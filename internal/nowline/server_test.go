package nowline

import "testing"

func TestServerSummary(t *testing.T) {
	t.Parallel()
	cases := []struct {
		cmd  string
		want string
	}{
		{"npx @playwright/mcp@latest", "Playwright"},
		{"npx -y @playwright/mcp@latest --browser chromium", "Playwright"},
		{"bunx @playwright/mcp@latest", "Playwright"},
		{"pnpm dlx @playwright/mcp@latest", "Playwright"},
		{"npx chrome-devtools-mcp@1.11.0", "Chrome DevTools"},
		{"npx -y chrome-devtools-mcp@latest", "Chrome DevTools"},
		{"npx -y @modelcontextprotocol/server-filesystem /repo", "Filesystem"},
		{"npx -y @modelcontextprotocol/server-github", "GitHub"},
		{"npx -y @modelcontextprotocol/server-postgres postgresql://localhost/db", "PostgreSQL"},
		{"npx -y @modelcontextprotocol/server-sequential-thinking", "Sequential Thinking"},
		{"npx -y @upstash/context7-mcp@latest", "Context7"},
		{"npx -y @supabase/mcp-server-supabase@latest", "Supabase"},
		{"npx -y @sentry/mcp-server", "Sentry"},
		{"npx -y mcp-remote https://mcp.linear.app/mcp", "Linear"},
		{"npx -y mcp-remote https://mcp.context7.com/mcp?client=claude", "Context7"},
		{"npx -y mcp-remote", "MCP Remote"},
		{"uvx mcp-server-sqlite --db-path /tmp/test.db", "SQLite"},
		{"uvx --from git+https://github.com/oraios/serena serena start-mcp-server", "Serena"},
		{"python3 -m mcp_server_fetch", "Fetch"},
		{"npx -y firebase-tools@latest mcp", "Firebase"},
		{"node /Users/u/.npm/_npx/123/node_modules/@playwright/mcp/cli.js", "Playwright"},
		{"node /Users/u/.npm/_npx/123/node_modules/chrome-devtools-mcp/dist/index.js", "Chrome DevTools"},
		{`node C:\Users\u\.npm\_npx\123\node_modules\.bin\playwright-mcp`, "Playwright"},
		{"typescript-language-server --stdio", "TypeScript LSP"},
		{"pyright-langserver --stdio", "Pyright"},
		{"vscode-json-language-server --stdio", "JSON LSP"},
		{"gopls serve", "gopls"},
		{"gopls", "gopls"},
		{"rust-analyzer", "rust-analyzer"},
		{"node /opt/lsp/node_modules/typescript-language-server/lib/cli.mjs --stdio", "TypeScript LSP"},
		// An argument naming a language server doesn't make the MCP server one.
		{"npx -y lsp-bridge-mcp --server /usr/lib/node_modules/typescript-language-server/lib/cli.mjs", "LSP Bridge"},
		// Non-server commands return "" so callers leave them alone.
		{"npm run dev", ""},
		{"go test ./...", ""},
		{"", ""},
	}
	for _, tc := range cases {
		if got := ServerSummary(tc.cmd); got != tc.want {
			t.Errorf("ServerSummary(%q) = %q, want %q", tc.cmd, got, tc.want)
		}
	}
}
