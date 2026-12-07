package drivers

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"sort"
	"strings"
	"sync"

	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/worker/shellenv"
	"github.com/BryanSant/syre/internal/worker/shellint"
)

// FindBinary locates an executable via the user's resolved shell PATH first, then
// the daemon's PATH, then common user install directories (~/.local/bin, /opt/homebrew/bin,
// /usr/local/bin) so daemons launched via launchd/systemd still find CLIs.
func FindBinary(name string) (string, bool) {
	if sp := shellenv.PATH(); sp != "" && sp != os.Getenv("PATH") {
		if p, ok := lookPathIn(name, sp); ok {
			return p, true
		}
	}
	if p, err := exec.LookPath(name); err == nil {
		return p, true
	}
	var candidates []string
	if home, err := os.UserHomeDir(); err == nil && home != "" {
		candidates = append(candidates,
			filepath.Join(home, ".local", "bin", name),
			filepath.Join(home, "bin", name),
		)
	}
	if runtime.GOOS != "windows" {
		candidates = append(candidates,
			filepath.Join("/opt/homebrew/bin", name),
			filepath.Join("/usr/local/bin", name),
		)
	}
	for _, c := range candidates {
		info, err := os.Stat(c)
		if err != nil || info.IsDir() {
			continue
		}
		if runtime.GOOS == "windows" || info.Mode()&0o111 != 0 {
			return c, true
		}
	}
	return "", false
}

// lookPathIn searches pathEnv for an executable matching name without mutating
// the process's PATH. On Windows it checks PATHEXT extensions when name has none.
func lookPathIn(name, pathEnv string) (string, bool) {
	if name == "" {
		return "", false
	}
	if strings.ContainsAny(name, `/\`) {
		if info, err := os.Stat(name); err == nil && !info.IsDir() && (runtime.GOOS == "windows" || info.Mode()&0o111 != 0) {
			return name, true
		}
		return "", false
	}
	exts := []string{""}
	if runtime.GOOS == "windows" && filepath.Ext(name) == "" {
		pe := shellenv.LookupEnv(shellenv.Environ(), "PATHEXT")
		if pe == "" {
			pe = ".COM;.EXE;.BAT;.CMD"
		}
		exts = exts[:0]
		for _, e := range strings.Split(pe, ";") {
			if e = strings.TrimSpace(e); e != "" {
				exts = append(exts, e)
			}
		}
	}
	for _, dir := range filepath.SplitList(pathEnv) {
		if dir == "" {
			continue
		}
		for _, ext := range exts {
			c := filepath.Join(dir, name+ext)
			info, err := os.Stat(c)
			if err != nil || info.IsDir() {
				continue
			}
			if runtime.GOOS == "windows" || info.Mode()&0o111 != 0 {
				return c, true
			}
		}
	}
	return "", false
}

// LaunchOptions controls how an AgentDriver constructs its process invocation.
type LaunchOptions struct {
	TaskID         string
	Prompt         string
	Workdir        string
	Model          string
	Mode           string // "oneshot" | "interactive"
	PermissionMode string // "full_access" | "sandboxed"
	// Env is appended to the daemon's environment; the runner puts the selected
	// account's env here (e.g. CLAUDE_CONFIG_DIR), so drivers locate that account's state.
	Env []string
	// AccountID is the worker-local agent account the task runs as ("" = default).
	AccountID string
	// ApprovalMode is one of the agent's approval mode IDs; it replaces the approval flags
	// derived from PermissionMode when set (see approval.go).
	ApprovalMode protocol.ApprovalMode
	// Effort is the model's reasoning effort ID, mapped to the CLI's effort flag.
	Effort string
	// Shell selects the terminal shell ID (e.g. "git-bash", "pwsh", "powershell",
	// "zsh", "bash", "fish") for the shell driver; "" = worker default.
	Shell string
	// UseGitBash asks Windows agent drivers to point their shell tool at Git Bash
	// when Git Bash is detected on this machine.
	UseGitBash bool
	// ShellIntegration, when set, asks the shell driver to start an interactive shell
	// with Syre's shell integration (command and exit-status marks).
	ShellIntegration *shellint.Integration
	// MCPServers carries Syre's relayed MCP servers (already rewritten to syred's loopback
	// URL) for PTY-launched agent sessions.
	MCPServers []protocol.AgentMCPServer
}

// LaunchSpec describes the command to spawn inside the PTY.
type LaunchSpec struct {
	Binary string
	Args   []string
	Env    []string
	// ShellIntegration reports that the shell was started with shell integration.
	ShellIntegration bool
	// CleanupFiles lists private temp files (such as MCP configs) to remove when the task exits.
	CleanupFiles []string
}

// TelemetryEvent represents a structured agent milestone emitted while a task runs.
type TelemetryEvent struct {
	Kind    string // "milestone", "tool_call", "file_edit", "waiting_input", "summary", "error"
	Message string
	Meta    map[string]any
}

// WatchOptions supplies inputs for live telemetry scraping.
type WatchOptions struct {
	TaskID       string
	Workdir      string
	OutputLines  <-chan string
	RingSnapshot func() []byte
}

// SummaryOptions supplies context for extracting a concise final summary.
type SummaryOptions struct {
	TaskID       string
	Workdir      string
	ExitCode     int
	RingSnapshot func() []byte
	Events       []TelemetryEvent
}

// AgentDriver abstracts vendor-specific coding agent CLIs.
type AgentDriver interface {
	Name() string
	Detect() (path string, ok bool)
	BuildCommand(opts LaunchOptions) LaunchSpec
	WatchTelemetry(ctx context.Context, opts WatchOptions, emit func(TelemetryEvent))
	ExtractSummary(ctx context.Context, opts SummaryOptions) string
}

// Registry stores registered AgentDrivers by name.
type Registry struct {
	mu      sync.RWMutex
	drivers map[string]AgentDriver
}

// NewRegistry creates an empty driver registry.
func NewRegistry() *Registry {
	return &Registry{
		drivers: make(map[string]AgentDriver),
	}
}

// DefaultRegistry is the global registry containing built-in MVP drivers.
var DefaultRegistry = NewRegistry()

// Register adds a driver to the global DefaultRegistry.
func Register(d AgentDriver) {
	DefaultRegistry.Register(d)
}

func (r *Registry) Register(d AgentDriver) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.drivers[d.Name()] = d
}

func (r *Registry) Get(name string) (AgentDriver, bool) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	d, ok := r.drivers[name]
	return d, ok
}

// All returns all registered drivers sorted by name.
func (r *Registry) All() []AgentDriver {
	r.mu.RLock()
	defer r.mu.RUnlock()
	out := make([]AgentDriver, 0, len(r.drivers))
	for _, d := range r.drivers {
		out = append(out, d)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name() < out[j].Name() })
	return out
}

// DetectInstalled returns sorted names of available drivers.
// The "mock" driver is included only when includeMock is true.
func (r *Registry) DetectInstalled(includeMock bool) []string {
	var names []string
	for _, d := range r.All() {
		if d.Name() == "mock" && !includeMock {
			continue
		}
		if _, ok := d.Detect(); ok {
			names = append(names, d.Name())
		}
	}
	return names
}

// IsFullAccess returns true unless sandboxed mode is explicitly requested.
func IsFullAccess(permissionMode string) bool {
	return permissionMode != protocol.PermissionSandboxed
}

var ansiRegex = regexp.MustCompile(`\x1b\[[0-9;?]*[ -/]*[@-~]|\x1b\][^\x07\x1b]*(?:\x07|\x1b\\)|\x1b[@-Z\\-_]`)

// StripANSI removes terminal ANSI escape codes and normalizes carriage returns.
func StripANSI(s string) string {
	clean := ansiRegex.ReplaceAllString(s, "")
	clean = strings.ReplaceAll(clean, "\r\n", "\n")
	clean = strings.ReplaceAll(clean, "\r", "\n")
	return clean
}

// TailCleanSummary returns the last up to maxLines non-empty ANSI-stripped lines from raw PTY bytes.
func TailCleanSummary(raw []byte, maxLines int, maxChars int) string {
	if len(raw) == 0 {
		return ""
	}
	if maxLines <= 0 {
		maxLines = 15
	}
	if maxChars <= 0 {
		maxChars = 1500
	}
	cleaned := StripANSI(string(raw))
	rawLines := strings.Split(cleaned, "\n")
	var lines []string
	for _, l := range rawLines {
		t := strings.TrimSpace(l)
		if t != "" {
			lines = append(lines, t)
		}
	}
	if len(lines) > maxLines {
		lines = lines[len(lines)-maxLines:]
	}
	out := strings.Join(lines, "\n")
	if len(out) > maxChars {
		out = out[len(out)-maxChars:]
	}
	return out
}
