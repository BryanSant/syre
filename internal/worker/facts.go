package worker

import (
	"context"
	"errors"
	"os"

	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"sync"
	"time"

	"github.com/BryanSant/syre/internal/executil"
	"github.com/BryanSant/syre/internal/guest"
	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/syrehome"
	"github.com/BryanSant/syre/internal/worker/container"
	"github.com/BryanSant/syre/internal/worker/drivers"
)

var semverRegex = regexp.MustCompile(`\d+(?:\.\d+){1,2}`)

// Prober gathers the machine facts a daemon reports. Facts never carry credentials,
// tokens or account identifiers.
type Prober interface {
	// BaseFacts are cheap and local (system calls, the registry, /proc and /sys) and
	// never run an external command: worker.hello carries them, so a hanging host tool
	// cannot keep the machine offline.
	BaseFacts(ctx context.Context) protocol.MachineFacts
	// ProbeFacts adds what bounded external probes find: tool versions, auth readiness,
	// shells, GPUs, guest and container runtimes. Every probe has a hard deadline
	// (executil.Probe), so it returns within a few seconds whatever the host's tools do.
	ProbeFacts(ctx context.Context, f *protocol.MachineFacts)
}

// HostProber probes this host.
func HostProber() Prober { return hostProber{} }

// StaticProber reports f as the machine's facts and runs nothing on the host: for tests,
// which must not depend on (or wait for) the developer's tools.
func StaticProber(f protocol.MachineFacts) Prober { return staticProber{f: f} }

// defaultProber serves daemons whose Prober is unset (the worker tests replace it).
var defaultProber = HostProber()

type staticProber struct{ f protocol.MachineFacts }

func (s staticProber) BaseFacts(context.Context) protocol.MachineFacts {
	f := s.f
	if f.OSName == "" {
		f.OSName = runtime.GOOS
	}
	if f.CPUCores <= 0 {
		f.CPUCores = runtime.NumCPU()
	}
	if f.Virtualization == "" {
		f.Virtualization = classifyVirtualization(&f)
	}
	f.CollectedAt = time.Now().UTC()
	return f
}

func (staticProber) ProbeFacts(context.Context, *protocol.MachineFacts) {}

type hostProber struct{}

func (hostProber) BaseFacts(context.Context) protocol.MachineFacts {
	f := protocol.MachineFacts{
		OSName:         runtime.GOOS,
		CPUCores:       runtime.NumCPU(),
		StorageType:    protocol.StorageUnknown,
		Virtualization: protocol.VirtBareMetal,
		Tools:          map[string]string{},
		AuthReady:      map[string]bool{},
		CollectedAt:    time.Now().UTC(),
	}
	collectPlatformFacts(&f)
	collectStartMode(&f)
	f.Virtualization = classifyVirtualization(&f)
	if def, ok := guest.DefaultWSLDistro(); ok {
		f.DefaultWSLDistro = def
	}
	return f
}

// ProbeFacts runs every probe group at once; each probe is bounded, so this returns
// within the slowest single probe (container runtimes: container.probeTimeout on Linux,
// otherwise a few seconds) plus executil's half-second kill margin.
func (hostProber) ProbeFacts(ctx context.Context, f *protocol.MachineFacts) {
	var wg sync.WaitGroup
	var mu sync.Mutex
	var apply []func(*protocol.MachineFacts)
	group := func(fn func() func(*protocol.MachineFacts)) {
		wg.Go(func() {
			if a := fn(); a != nil {
				mu.Lock()
				apply = append(apply, a)
				mu.Unlock()
			}
		})
	}
	ram := f.RAMTotalMB
	group(func() func(*protocol.MachineFacts) {
		tools, auth := collectToolAndAuthCapabilities(ctx)
		return func(f *protocol.MachineFacts) {
			if f.Tools == nil {
				f.Tools = map[string]string{}
			}
			if f.AuthReady == nil {
				f.AuthReady = map[string]bool{}
			}
			for k, v := range tools {
				f.Tools[k] = v
			}
			for k, v := range auth {
				f.AuthReady[k] = v
			}
		}
	})
	group(func() func(*protocol.MachineFacts) {
		shells := drivers.DetectShells()
		return func(f *protocol.MachineFacts) { f.Shells = shells }
	})
	group(func() func(*protocol.MachineFacts) {
		gpus := collectGPUs(ctx, ram)
		return func(f *protocol.MachineFacts) { f.GPUs = gpus }
	})
	group(func() func(*protocol.MachineFacts) {
		var rts []string
		for _, k := range guest.AvailableRuntimes(ctx) {
			rts = append(rts, string(k))
		}
		return func(f *protocol.MachineFacts) { f.GuestRuntimes = rts }
	})
	group(func() func(*protocol.MachineFacts) {
		// What this machine can prove runbooks with: LookPath-cheap checks only. The cache
		// directory is syred's (the runbook module makes its guests there).
		bs := guest.ProofBackends(ctx, guest.Provisioners(guest.ProvisionerConfig{CacheDir: proofCacheDir()}))
		return func(f *protocol.MachineFacts) { f.ProofBackends = bs }
	})
	group(func() func(*protocol.MachineFacts) {
		rts := container.Detect(ctx)
		return func(f *protocol.MachineFacts) { f.ContainerRuntimes = rts }
	})
	group(func() func(*protocol.MachineFacts) { return probePlatformFacts(ctx) })
	wg.Wait()
	for _, a := range apply {
		a(f)
	}
	f.Virtualization = classifyVirtualization(f)
	f.CollectedAt = time.Now().UTC()
}

// proofCacheDir is where disposable guests keep what makes the next one cheaper
// ("" when this machine has no state directory).
func proofCacheDir() string {
	if dir := syrehome.StateDir(); dir != "" {
		return filepath.Join(dir, "guests")
	}
	return ""
}

func classifyVirtualization(f *protocol.MachineFacts) protocol.Virtualization {
	switch {
	case f.IsWSL:
		return protocol.VirtWSL
	case f.IsMacContainer:
		return protocol.VirtMacContainer
	case f.IsContainer:
		return protocol.VirtContainer
	case f.IsVM:
		return protocol.VirtVM
	default:
		return protocol.VirtBareMetal
	}
}

type toolProbe struct {
	name    string
	bin     string
	args    []string
	timeout time.Duration // 0 means defaultToolProbeTimeout
}

const defaultToolProbeTimeout = 700 * time.Millisecond

var defaultToolProbes = []toolProbe{
	{name: "git", bin: "git", args: []string{"--version"}},
	{name: "go", bin: "go", args: []string{"version"}},
	{name: "node", bin: "node", args: []string{"--version"}},
	{name: "python3", bin: "python3", args: []string{"--version"}},
	{name: "rustc", bin: "rustc", args: []string{"--version"}},
	{name: "docker", bin: "docker", args: []string{"--version"}},
	{name: "podman", bin: "podman", args: []string{"--version"}},
	{name: "postgres", bin: "postgres", args: []string{"--version"}},
	{name: "psql", bin: "psql", args: []string{"--version"}},
	{name: "gcloud", bin: "gcloud", args: []string{"--version"}},
	{name: "aws", bin: "aws", args: []string{"--version"}},
	{name: "kubectl", bin: "kubectl", args: []string{"version", "--client", "--short"}},
	{name: "gh", bin: "gh", args: []string{"--version"}},
	{name: "claude", bin: "claude", args: []string{"--version"}},
	{name: "agy", bin: "agy", args: []string{"--version"}},
	{name: "codex", bin: "codex", args: []string{"--version"}},
	{name: "grok", bin: "grok", args: []string{"--version"}},
	{name: "copilot", bin: "copilot", args: []string{"--version"}},
	{name: "muse", bin: "muse", args: []string{"--version"}},
	{name: "opencode", bin: "opencode", args: []string{"--version"}},
	{name: "kiro", bin: "kiro-cli", args: []string{"--version"}},
	{name: "pi", bin: "pi", args: []string{"--version"}},
}

// authCheck is one safe auth/daemon readiness probe: a boolean only, never a secret
// or an email.
type authCheck struct {
	name string
	fn   func(context.Context) bool
}

// defaultAuthChecks are the auth/daemon readiness probes collectToolAndAuthCapabilities runs.
var defaultAuthChecks = []authCheck{
	{name: "gcloud", fn: gcloudAuthReady},
	{name: "gh", fn: ghAuthReady},
	{name: "kubectl", fn: kubectlContextReady},
	{name: "aws", fn: awsCredentialsReady},
	{name: "podman", fn: podmanReady},
	{name: "docker", fn: dockerReady},
}

// collectToolAndAuthCapabilities runs the tool version probes and the auth readiness
// checks in parallel. A probe that times out reports the tool as not available (it is
// left out); executil logs the timeout.
func collectToolAndAuthCapabilities(ctx context.Context) (map[string]string, map[string]bool) {
	var mu sync.Mutex
	var wg sync.WaitGroup
	tools := map[string]string{}
	auth := map[string]bool{}

	for _, probe := range defaultToolProbes {
		binPath, ok := drivers.FindBinary(probe.bin)
		if !ok {
			continue
		}
		wg.Go(func() {
			timeout := probe.timeout
			if timeout == 0 {
				timeout = defaultToolProbeTimeout
			}
			out, err := executil.ProbeCombined(ctx, timeout, binPath, probe.args...)
			if ctx.Err() != nil || isProbeTimeout(err) {
				return
			}
			ver := extractVersion(string(out))
			if ver == "" {
				ver = "installed"
			}
			mu.Lock()
			tools[probe.name] = ver
			mu.Unlock()
		})
	}

	// Safe auth/daemon readiness probes (booleans ONLY — never inspect or transmit secrets/emails).
	for _, ac := range defaultAuthChecks {
		wg.Go(func() {
			if ac.fn(ctx) {
				mu.Lock()
				auth[ac.name] = true
				mu.Unlock()
			}
		})
	}

	wg.Wait()
	// Normalize psql -> postgres capability when the server binary isn't in PATH.
	if v, ok := tools["psql"]; ok {
		if _, hasPG := tools["postgres"]; !hasPG {
			tools["postgres"] = v
		}
	}
	return tools, auth
}

// gcloudAuthReady reports whether gcloud has an active account.
func gcloudAuthReady(ctx context.Context) bool {
	bin, ok := drivers.FindBinary("gcloud")
	if !ok {
		return false
	}
	out, err := executil.Probe(ctx, 800*time.Millisecond, bin, "auth", "list", "--filter=status:ACTIVE", "--format=value(account)")
	return err == nil && strings.TrimSpace(string(out)) != ""
}

// ghAuthReady reports whether gh is logged in.
func ghAuthReady(ctx context.Context) bool {
	bin, ok := drivers.FindBinary("gh")
	if !ok {
		return false
	}
	_, err := executil.Probe(ctx, 800*time.Millisecond, bin, "auth", "status")
	return err == nil
}

// kubectlContextReady reports whether kubectl has a current context.
func kubectlContextReady(ctx context.Context) bool {
	bin, ok := drivers.FindBinary("kubectl")
	if !ok {
		return false
	}
	out, err := executil.Probe(ctx, 600*time.Millisecond, bin, "config", "current-context")
	return err == nil && strings.TrimSpace(string(out)) != ""
}

// awsCredentialsReady reports whether AWS credentials are configured: in the
// environment, or a non-empty ~/.aws/credentials or ~/.aws/config.
func awsCredentialsReady(_ context.Context) bool {
	if os.Getenv("AWS_PROFILE") != "" || os.Getenv("AWS_ACCESS_KEY_ID") != "" {
		return true
	}
	home, _ := os.UserHomeDir()
	if home == "" {
		return false
	}
	if info, err := os.Stat(filepath.Join(home, ".aws", "credentials")); err == nil && info.Size() > 0 {
		return true
	}
	if info, err := os.Stat(filepath.Join(home, ".aws", "config")); err == nil && info.Size() > 0 {
		return true
	}
	return false
}

// podmanReady reports whether podman's service answers.
func podmanReady(ctx context.Context) bool {
	bin, ok := drivers.FindBinary("podman")
	if !ok {
		return false
	}
	_, err := executil.Probe(ctx, 700*time.Millisecond, bin, "info", "--format", "{{.Host.Arch}}")
	return err == nil
}

// dockerReady reports whether docker's daemon answers.
func dockerReady(ctx context.Context) bool {
	bin, ok := drivers.FindBinary("docker")
	if !ok {
		return false
	}
	_, err := executil.Probe(ctx, 700*time.Millisecond, bin, "info", "--format", "{{.OSType}}")
	return err == nil
}

func isProbeTimeout(err error) bool {
	var t *executil.ProbeTimeoutError
	return errors.As(err, &t)
}

func extractVersion(out string) string {
	firstLine := strings.Split(strings.TrimSpace(out), "\n")[0]
	if m := semverRegex.FindString(firstLine); m != "" {
		return m
	}
	return ""
}
