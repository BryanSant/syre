package drivers

import (
	"context"
	"fmt"
	"strings"

	"github.com/BryanSant/syre/internal/protocol"
)

func init() {
	Register(&PiDriver{})
}

// PiDriver runs Pi coding agent (`pi`), verified against Pi 1.8.0.
//
// Flags:
//   - oneshot:     `pi -p [--tools read,grep,find,ls] [--model M] [--thinking E] -- <prompt>`
//   - interactive: `pi [--tools read,grep,find,ls] [--model M] [--thinking E] [-- <prompt>]`
//
// Bare Pi core has no built-in interactive Ask/Auto approval gate: Plan mode enforces
// read-only operation via `--tools read,grep,find,ls`, and Full access uses default tools.
type PiDriver struct{}

const piPlanTools = "read,grep,find,ls"

func (d *PiDriver) Name() string { return "pi" }

func (d *PiDriver) Detect() (string, bool) {
	return FindBinary("pi")
}

func (d *PiDriver) BuildCommand(opts LaunchOptions) LaunchSpec {
	bin, ok := d.Detect()
	if !ok {
		bin = "pi"
	}
	interactive := opts.Mode == "interactive"
	var args []string
	if !interactive {
		args = append(args, "-p")
	}
	mode := protocol.ApprovalMode(flagValue(string(opts.ApprovalMode)))
	if norm, known := protocol.KnownApprovalMode(string(mode)); known && norm == protocol.ApprovalModePlan {
		args = append(args, "--tools", piPlanTools)
	}
	if m := strings.TrimSpace(opts.Model); m != "" {
		args = append(args, "--model", m)
	}
	if e := flagValue(opts.Effort); e != "" {
		args = append(args, "--thinking", e)
	}
	if strings.TrimSpace(opts.Prompt) != "" {
		args = append(args, "--", opts.Prompt)
	}
	return LaunchSpec{Binary: bin, Args: args, Env: opts.Env}
}

func (d *PiDriver) WatchTelemetry(ctx context.Context, opts WatchOptions, emit func(TelemetryEvent)) {
	watchLoop(ctx, opts.OutputLines, nil, func(line string) {
		if ev, ok := scanCLIOutput(line); ok {
			emit(ev)
		}
	})
}

func (d *PiDriver) ExtractSummary(_ context.Context, opts SummaryOptions) string {
	if opts.RingSnapshot != nil {
		if tail := TailCleanSummary(opts.RingSnapshot(), 15, 1500); tail != "" {
			return tail
		}
	}
	return fmt.Sprintf("pi exited with code %d", opts.ExitCode)
}
