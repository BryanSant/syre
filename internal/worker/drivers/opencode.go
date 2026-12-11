package drivers

import (
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"

	"github.com/BryanSant/syre/internal/protocol"
)

func init() {
	Register(&OpenCodeDriver{})
}

// OpenCodeDriver runs OpenCode CLI (`opencode`), verified against OpenCode 1.19.6.
//
// Flags:
//   - oneshot:     `opencode run [--auto] [--agent plan] [--model provider/model] [--variant effort] -- <prompt>`
//   - interactive: `opencode [--auto] [--agent plan] [--model provider/model] [--prompt <prompt>]`
//   - approval:    Full access passes `--auto` and OpenCodeFullAccessPermission;
//     Plan passes `--agent plan`; Ask passes OpenCodeAskPermission.
type OpenCodeDriver struct{}

// OpenCodeAskPermission and OpenCodeFullAccessPermission are the "permission" Syre puts
// in OPENCODE_CONFIG_CONTENT for Ask and Full access (here and in the chat engine).
// OpenCode merges that variable after every config file and evaluates permission rules
// last-match-wins (permission.evaluate's findLast, 1.19.6), so these beat a repo's or a
// user's opencode.json. Ask asks before edits and shell commands, as other agents' Ask
// does, and leaves reads to OpenCode's own rules; Full access allows everything.
const (
	OpenCodeAskPermission        = `{"edit":"ask","bash":"ask"}`
	OpenCodeFullAccessPermission = `"allow"`
	// OpenCodeDenyLocalPermission disables local shell and file-mutation tools on
	// Orchestrator chats so they act strictly through Syre MCP tools.
	OpenCodeDenyLocalPermission = `{"edit":"deny","bash":"deny","write":"deny"}`
)

// OpenCodeConfigContent is an OPENCODE_CONFIG_CONTENT value: permission (one of the
// constants above, "" for OpenCode's own rules), a skills folder for skills.paths (""
// for none) and an MCP tool-call timeout in ms for experimental.mcp_timeout (0 for
// none). It is "" when there is nothing to set.
func OpenCodeConfigContent(permission, skillsDir string, mcpTimeoutMS int) string {
	cfg := map[string]any{}
	if permission != "" {
		cfg["permission"] = jsontext.Value(permission)
	}
	if skillsDir != "" {
		cfg["skills"] = map[string][]string{"paths": {skillsDir}}
	}
	if mcpTimeoutMS > 0 {
		cfg["experimental"] = map[string]int{"mcp_timeout": mcpTimeoutMS}
	}
	if len(cfg) == 0 {
		return ""
	}
	b, err := json.Marshal(cfg, json.Deterministic(true))
	if err != nil {
		return "" // unreachable: the permission constants are JSON (TestOpenCodeApprovalEnv)
	}
	return string(b)
}

func (d *OpenCodeDriver) Name() string { return "opencode" }

func (d *OpenCodeDriver) Detect() (string, bool) {
	if p, ok := FindBinary("opencode"); ok {
		return p, true
	}
	// opencode.ai/install puts it in ~/.opencode/bin and adds that to the shell's rc,
	// which a service's PATH may not read.
	if home, err := os.UserHomeDir(); err == nil && home != "" {
		name := "opencode"
		if runtime.GOOS == "windows" {
			name += ".exe"
		}
		p := filepath.Join(home, ".opencode", "bin", name)
		if fi, err := os.Stat(p); err == nil && !fi.IsDir() && (runtime.GOOS == "windows" || fi.Mode()&0o111 != 0) {
			return p, true
		}
	}
	return "", false
}

func (d *OpenCodeDriver) BuildCommand(opts LaunchOptions) LaunchSpec {
	bin, ok := d.Detect()
	if !ok {
		bin = "opencode"
	}
	interactive := opts.Mode == "interactive"
	var args []string
	if !interactive {
		args = append(args, "run")
	}
	env := append([]string(nil), opts.Env...)
	mode := protocol.ApprovalMode(flagValue(string(opts.ApprovalMode)))
	norm, known := protocol.KnownApprovalMode(string(mode))
	switch {
	case known && norm == protocol.ApprovalModePlan:
		args = append(args, "--agent", "plan")
	case known && norm == protocol.ApprovalModeAsk:
		env = append(env, "OPENCODE_CONFIG_CONTENT="+OpenCodeConfigContent(OpenCodeAskPermission, "", 0))
	case known && norm == protocol.ApprovalModeFullAccess:
		args = append(args, "--auto")
		env = append(env, "OPENCODE_CONFIG_CONTENT="+OpenCodeConfigContent(OpenCodeFullAccessPermission, "", 0))
	case known && norm == protocol.ApprovalModeAuto:
		// Default OpenCode permission rules.
	case IsFullAccess(opts.PermissionMode):
		args = append(args, "--auto")
		env = append(env, "OPENCODE_CONFIG_CONTENT="+OpenCodeConfigContent(OpenCodeFullAccessPermission, "", 0))
	}
	if m := strings.TrimSpace(opts.Model); m != "" {
		args = append(args, "--model", m)
	}
	if !interactive {
		if e := flagValue(opts.Effort); e != "" {
			args = append(args, "--variant", e)
		}
		if strings.TrimSpace(opts.Prompt) != "" {
			args = append(args, "--", opts.Prompt)
		}
	} else if strings.TrimSpace(opts.Prompt) != "" {
		args = append(args, "--prompt", opts.Prompt)
	}
	return LaunchSpec{Binary: bin, Args: args, Env: env}
}

func (d *OpenCodeDriver) WatchTelemetry(ctx context.Context, opts WatchOptions, emit func(TelemetryEvent)) {
	watchLoop(ctx, opts.OutputLines, nil, func(line string) {
		if ev, ok := scanCLIOutput(line); ok {
			emit(ev)
		}
	})
}

func (d *OpenCodeDriver) ExtractSummary(_ context.Context, opts SummaryOptions) string {
	if opts.RingSnapshot != nil {
		if tail := TailCleanSummary(opts.RingSnapshot(), 15, 1500); tail != "" {
			return tail
		}
	}
	return fmt.Sprintf("opencode exited with code %d", opts.ExitCode)
}
