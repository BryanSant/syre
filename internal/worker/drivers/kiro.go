package drivers

import (
	"context"
	"fmt"
	"strings"

	"github.com/BryanSant/syre/internal/protocol"
)

func init() {
	Register(&KiroDriver{})
}

// KiroDriver runs Kiro CLI (`kiro-cli`), verified against kiro-cli 3.9.0.
//
// Flags:
//   - oneshot:     `kiro-cli chat --no-interactive --trust-workspace [--trust-all-tools] [--model M] [--effort E] -- <prompt>`
//   - interactive: `kiro-cli chat --trust-workspace [--trust-all-tools] [--model M] [--effort E] [-- <prompt>]`
type KiroDriver struct{}

func (d *KiroDriver) Name() string { return "kiro" }

func (d *KiroDriver) Detect() (string, bool) {
	return FindBinary("kiro-cli")
}

func (d *KiroDriver) BuildCommand(opts LaunchOptions) LaunchSpec {
	bin, ok := d.Detect()
	if !ok {
		bin = "kiro-cli"
	}
	interactive := opts.Mode == "interactive"
	args := []string{"chat", "--agent-engine", "v3", "--trust-workspace"}
	if !interactive {
		args = append(args, "--no-interactive")
	}
	mode := protocol.ApprovalMode(flagValue(string(opts.ApprovalMode)))
	norm, known := protocol.KnownApprovalMode(string(mode))
	switch {
	case known && norm == protocol.ApprovalModeFullAccess:
		args = append(args, "--trust-all-tools")
	case !known && IsFullAccess(opts.PermissionMode):
		args = append(args, "--trust-all-tools")
	case known && (norm == protocol.ApprovalModePlan || norm == protocol.ApprovalModeAsk || norm == protocol.ApprovalModeAuto):
		// Kiro's built-in permission rules apply.
	}
	if m := strings.TrimSpace(opts.Model); m != "" {
		args = append(args, "--model", m)
	}
	if e := flagValue(opts.Effort); e != "" {
		args = append(args, "--effort", e)
	}
	if strings.TrimSpace(opts.Prompt) != "" {
		args = append(args, "--", opts.Prompt)
	}
	return LaunchSpec{Binary: bin, Args: args, Env: opts.Env}
}

func (d *KiroDriver) WatchTelemetry(ctx context.Context, opts WatchOptions, emit func(TelemetryEvent)) {
	watchLoop(ctx, opts.OutputLines, nil, func(line string) {
		if ev, ok := scanCLIOutput(line); ok {
			emit(ev)
		}
	})
}

func (d *KiroDriver) ExtractSummary(_ context.Context, opts SummaryOptions) string {
	if opts.RingSnapshot != nil {
		if tail := TailCleanSummary(opts.RingSnapshot(), 15, 1500); tail != "" {
			return tail
		}
	}
	return fmt.Sprintf("kiro-cli exited with code %d", opts.ExitCode)
}
