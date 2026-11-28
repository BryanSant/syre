package worker

import (
	"context"
	"log/slog"
	"os"
	"strings"

	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/worker/container"
	"github.com/BryanSant/syre/internal/worker/guard"
)

// MachineGuardConfig resolves the guardrails configuration for this host from a fast
// platform probe (RAM, virtualization) and the operator's mode (config/--guardrails).
func MachineGuardConfig(ctx context.Context, mode string, logger *slog.Logger) (guard.Config, error) {
	m, err := guard.ParseMode(mode)
	if err != nil {
		return guard.Config{}, err
	}
	var f protocol.MachineFacts
	collectPlatformFacts(ctx, &f)
	virt := classifyVirtualization(&f)
	return guard.Config{
		Baseline: guard.NewBaseline(f.RAMTotalMB<<20, guard.DetectDesktop(), virt),
		Mode:     m,
		Logger:   logger,
	}, nil
}

// SetGuard installs the machine's guardrails: managed sessions started from now on are
// contained and watched, hub directives steer the mode, facts report it.
func (d *Daemon) SetGuard(g *guard.Guard) {
	d.guard = g
	guard.SetDefault(g)
	d.setContainers(g)
	d.applyGuardDirectives(d.directiveSnapshot())
	d.setPolicy(d.policySnapshot())
}

// applyGuardDirectives maps active directives onto the guard: the newest
// machine.guardrails sets the mode; any machine.throttle lowers worker priority and
// the tightest cpu_ceiling_pct becomes a hard CPU ceiling.
func (d *Daemon) applyGuardDirectives(list []protocol.WorkerDirective) {
	if d.guard == nil {
		return
	}
	mode := guard.Mode("")
	throttled, cpu := false, 0
	for _, dir := range list { // newest first (the hub lists them that way)
		switch dir.Kind {
		case protocol.DirectiveKindMachineGuardrails:
			if mode == "" {
				if m, err := guard.ParseMode(dir.Params.Guardrails); err == nil && m != guard.ModeAuto {
					mode = m
				}
			}
		case protocol.DirectiveKindMachineThrottle:
			throttled = true
			if dir.Params.CPUCeilingPct != nil && *dir.Params.CPUCeilingPct > 0 && (cpu == 0 || *dir.Params.CPUCeilingPct < cpu) {
				cpu = *dir.Params.CPUCeilingPct
			}
		}
	}
	d.guard.SetHubMode(mode)
	d.guard.SetThrottle(throttled, cpu)
}

// annotateGuardFacts refreshes the guard's baseline from fresh facts and reports the
// guardrails in them.
func (d *Daemon) annotateGuardFacts(f *protocol.MachineFacts) {
	g := d.guard
	if g == nil {
		return
	}
	desktop := guard.DetectDesktop()
	if f.RAMTotalMB > 0 {
		g.SetBaseline(guard.NewBaseline(f.RAMTotalMB<<20, desktop, f.Virtualization))
	}
	st := g.Status()
	f.IsDesktop = st.Desktop
	f.SurvivalReserveMB = st.Reserve >> 20
	f.PolicyReserveMB = st.UserReserve >> 20
	f.GuardrailMode = string(st.Mode)
	f.GuardrailModeSource = st.ModeSource
	f.GuardrailBaseMode = string(st.BaseMode)
	f.GuardrailMechanism = st.Mechanism
	f.ContainerRuntimes = container.Detect(context.Background())
	f.ContainerImage = strings.TrimSpace(d.cfg.ContainerImage)
	f.Containerfile = strings.TrimSpace(d.cfg.Containerfile)
}

// setContainers installs hermetic_container support (SYR-4HJ5Q): sessions whose project
// names an image, or every session while the machine's mode is hermetic_container, run
// in a container. Nothing else changes.
func (d *Daemon) setContainers(g *guard.Guard) {
	home, _ := os.UserHomeDir()
	exe, _ := os.Executable()
	container.SetDefault(&container.Machine{
		Default: protocol.ContainerSpec{
			Image:         strings.TrimSpace(d.cfg.ContainerImage),
			Containerfile: strings.TrimSpace(d.cfg.Containerfile),
		},
		Mode:     func() string { return string(g.Mode()) },
		TotalRAM: func() uint64 { return g.Status().TotalRAM },
		Runtimes: container.Detect,
		Home:     home,
		Exe:      exe,
		Logger:   d.logger,
	})
}
