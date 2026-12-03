package drivers

import (
	"os"
	"slices"
	"strings"
	"testing"

	"github.com/BryanSant/syre/internal/mcpbridge"
	"github.com/BryanSant/syre/internal/protocol"
)

func TestDriversInjectSyreMCPAndChildEnv(t *testing.T) {
	srvs := []protocol.AgentMCPServer{{
		Name:               "syre",
		URL:                "http://127.0.0.1:43210/mcp/chat/task-123",
		Headers:            map[string]string{"Authorization": "Bearer secret-tok"},
		ToolTimeoutSeconds: 600,
	}}

	// Child env propagation.
	childEnv := ChildMCPEnv(srvs)
	if childEnv[EnvSyreMCPURL] != srvs[0].URL || childEnv[EnvSyreMCPToken] != "secret-tok" {
		t.Fatalf("unexpected ChildMCPEnv: %+v", childEnv)
	}
	if childEnv[mcpbridge.EnvURL] != srvs[0].URL || !strings.Contains(childEnv[mcpbridge.EnvHeaders], "secret-tok") {
		t.Fatalf("missing bridge env in ChildMCPEnv: %+v", childEnv)
	}

	// Claude PTY driver: --mcp-config <file>, --allowedTools mcp__syre, MCP_TOOL_TIMEOUT, CleanupFiles.
	claudeSpec := (&ClaudeDriver{}).BuildCommand(LaunchOptions{
		TaskID: "t1", Prompt: "hi", Mode: "oneshot", MCPServers: srvs,
	})
	defer func() {
		for _, f := range claudeSpec.CleanupFiles {
			_ = os.Remove(f)
		}
	}()
	if len(claudeSpec.CleanupFiles) != 1 {
		t.Fatalf("claude expected 1 cleanup MCP file, got %v", claudeSpec.CleanupFiles)
	}
	if !slices.Contains(claudeSpec.Args, "--mcp-config") || !slices.Contains(claudeSpec.Args, "mcp__syre") {
		t.Fatalf("claude args missing MCP flags: %v", claudeSpec.Args)
	}
	if !slices.Contains(claudeSpec.Env, "MCP_TOOL_TIMEOUT=600000") || !slices.Contains(claudeSpec.Env, "SYRE_MCP_TOKEN=secret-tok") {
		t.Fatalf("claude env missing MCP vars: %v", claudeSpec.Env)
	}

	// Codex PTY driver: -c mcp_servers.syre.url=... and bearer_token_env_var (token NOT in argv).
	codexSpec := (&CodexDriver{}).BuildCommand(LaunchOptions{
		TaskID: "t2", Prompt: "hi", Mode: "oneshot", MCPServers: srvs,
	})
	joinedArgs := strings.Join(codexSpec.Args, " ")
	if !strings.Contains(joinedArgs, `mcp_servers.syre.url="http://127.0.0.1:43210/mcp/chat/task-123"`) ||
		!strings.Contains(joinedArgs, `mcp_servers.syre.bearer_token_env_var="SYRE_MCP_TOKEN"`) {
		t.Fatalf("codex args missing MCP config: %v", codexSpec.Args)
	}
	if strings.Contains(joinedArgs, "secret-tok") {
		t.Fatalf("codex argv must not leak bearer token: %v", codexSpec.Args)
	}

	// Copilot PTY driver: --additional-mcp-config @<file> + CleanupFiles.
	copSpec := (&CopilotDriver{}).BuildCommand(LaunchOptions{
		TaskID: "t3", Prompt: "hi", Mode: "oneshot", MCPServers: srvs,
	})
	defer func() {
		for _, f := range copSpec.CleanupFiles {
			_ = os.Remove(f)
		}
	}()
	if len(copSpec.CleanupFiles) != 1 || !slices.Contains(copSpec.Args, "--additional-mcp-config") {
		t.Fatalf("copilot missing --additional-mcp-config: args=%v cleanup=%v", copSpec.Args, copSpec.CleanupFiles)
	}
}
