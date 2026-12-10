package drivers

import (
	"encoding/json"
	"os"
	"strconv"
	"strings"

	"github.com/BryanSant/syre/internal/mcpbridge"
	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/scratch"
)

// Env vars propagated to every managed agent session (and any child agent spawned
// inside its shell) so they can connect directly to syred's loopback MCP relay or
// launch `syred mcp-bridge` with zero manual configuration.
const (
	EnvSyreMCPURL   = "SYRE_MCP_URL"
	EnvSyreMCPToken = "SYRE_MCP_TOKEN"
)

// ChildMCPEnv returns environment variables advertising the relayed "syre" MCP server
// (or the first configured HTTP MCP server) to managed processes and their shell children.
func ChildMCPEnv(servers []protocol.AgentMCPServer) map[string]string {
	var target *protocol.AgentMCPServer
	for i := range servers {
		if strings.EqualFold(strings.TrimSpace(servers[i].Name), "syre") && strings.TrimSpace(servers[i].URL) != "" {
			target = &servers[i]
			break
		}
	}
	if target == nil {
		for i := range servers {
			if strings.TrimSpace(servers[i].URL) != "" {
				target = &servers[i]
				break
			}
		}
	}
	if target == nil {
		return nil
	}
	out := map[string]string{
		EnvSyreMCPURL:    target.URL,
		mcpbridge.EnvURL: target.URL,
	}
	if len(target.Headers) > 0 {
		if auth := strings.TrimSpace(target.Headers["Authorization"]); auth != "" {
			tok := strings.TrimSpace(strings.TrimPrefix(auth, "Bearer "))
			if tok != "" {
				out[EnvSyreMCPToken] = tok
			}
		}
		if raw, err := json.Marshal(target.Headers); err == nil {
			out[mcpbridge.EnvHeaders] = string(raw)
		}
	}
	return out
}

// WritePrivateMCPConfig writes an {"mcpServers": ...} JSON file with 0600 permissions
// (keeping bearer tokens out of process argv) for Claude (--mcp-config) and Copilot
// (--additional-mcp-config).
func WritePrivateMCPConfig(servers []protocol.AgentMCPServer, includeTimeoutMS bool) (string, error) {
	type srv struct {
		Type    string            `json:"type"`
		URL     string            `json:"url"`
		Headers map[string]string `json:"headers,omitempty"`
		Timeout int               `json:"timeout,omitempty"`
	}
	m := make(map[string]srv, len(servers))
	for _, s := range servers {
		name := strings.TrimSpace(s.Name)
		url := strings.TrimSpace(s.URL)
		if name == "" || url == "" {
			continue
		}
		entry := srv{Type: "http", URL: url, Headers: s.Headers}
		if includeTimeoutMS && s.ToolTimeoutSeconds > 0 {
			entry.Timeout = s.ToolTimeoutSeconds * 1000
		}
		m[name] = entry
	}
	if len(m) == 0 {
		return "", nil
	}
	data, err := json.Marshal(map[string]any{"mcpServers": m})
	if err != nil {
		return "", err
	}
	f, err := scratch.CreateTemp("syre-pty-mcp-*.json")
	if err != nil {
		return "", err
	}
	path := f.Name()
	_ = f.Chmod(0o600)
	if _, err := f.Write(data); err != nil {
		_ = f.Close()
		_ = os.Remove(path)
		return "", err
	}
	if err := f.Close(); err != nil {
		_ = os.Remove(path)
		return "", err
	}
	return path, nil
}

// ClaudeMCPTimeoutEnv sets MCP_TOOL_TIMEOUT (ms) if any server specifies a tool timeout.
func ClaudeMCPTimeoutEnv(servers []protocol.AgentMCPServer) map[string]string {
	secs := 0
	for _, s := range servers {
		if s.ToolTimeoutSeconds > secs {
			secs = s.ToolTimeoutSeconds
		}
	}
	if secs <= 0 {
		return nil
	}
	return map[string]string{"MCP_TOOL_TIMEOUT": strconv.Itoa(secs * 1000)}
}

// CodexMCPArgs returns `-c mcp_servers.<name>...` CLI overrides for Codex PTY runs,
// referencing SYRE_MCP_TOKEN via bearer_token_env_var so tokens never appear in argv.
func CodexMCPArgs(servers []protocol.AgentMCPServer) []string {
	var args []string
	for _, s := range servers {
		name := strings.TrimSpace(s.Name)
		url := strings.TrimSpace(s.URL)
		if name == "" || url == "" {
			continue
		}
		args = append(args, "-c", `mcp_servers.`+name+`.url="`+url+`"`)
		if auth := strings.TrimSpace(s.Headers["Authorization"]); strings.HasPrefix(auth, "Bearer ") {
			args = append(args, "-c", `mcp_servers.`+name+`.bearer_token_env_var="`+EnvSyreMCPToken+`"`)
		}
		if s.ToolTimeoutSeconds > 0 {
			args = append(args, "-c", `mcp_servers.`+name+`.tool_timeout_sec=`+strconv.Itoa(s.ToolTimeoutSeconds))
		}
	}
	return args
}
