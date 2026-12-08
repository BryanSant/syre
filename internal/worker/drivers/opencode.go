package drivers

import (
	"context"
	"fmt"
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
//   - approval:    Full access passes `--auto` and OpenCodeFullAccessConfig;
//     Plan passes `--agent plan`; Ask passes OpenCodeAskConfig.
type OpenCodeDriver struct{}

// OpenCodeAskConfig and OpenCodeFullAccessConfig are the OPENCODE_CONFIG_CONTENT Syre
// sets for Ask and Full access (here and in the chat engine). OpenCode merges that
// variable after every config file and evaluates permission rules last-match-wins
// (permission.evaluate's findLast, 1.19.6), so these beat a repo's or a user's
// opencode.json. Ask asks before edits and shell commands, as other agents' Ask does,
// and leaves reads to OpenCode's own rules; Full access allows everything.
const (
	OpenCodeAskConfig        = `{"permission":{"edit":"ask","bash":"ask"}}`
	OpenCodeFullAccessConfig = `{"permission":"allow"}`
)

func (d *OpenCodeDriver) Name() string { return "opencode" }

func (d *OpenCodeDriver) Detect() (string, bool) {
	return FindBinary("opencode")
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
		env = append(env, "OPENCODE_CONFIG_CONTENT="+OpenCodeAskConfig)
	case known && norm == protocol.ApprovalModeFullAccess:
		args = append(args, "--auto")
		env = append(env, "OPENCODE_CONFIG_CONTENT="+OpenCodeFullAccessConfig)
	case known && norm == protocol.ApprovalModeAuto:
		// Default OpenCode permission rules.
	case IsFullAccess(opts.PermissionMode):
		args = append(args, "--auto")
		env = append(env, "OPENCODE_CONFIG_CONTENT="+OpenCodeFullAccessConfig)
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
