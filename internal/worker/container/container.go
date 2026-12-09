package container

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"

	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/BryanSant/syre/internal/executil"
	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/worker/guard"
)

// ModeHermetic is the guardrail mode that turns containers on for a whole machine.
const ModeHermetic = string(guard.ModeHermeticContainer)

const (
	pullTimeout  = 15 * time.Minute
	buildTimeout = 30 * time.Minute
)

// Machine is this host's hermetic_container setup.
type Machine struct {
	// Default is the machine's own image (syred config), for sessions of projects that
	// name none while the machine's guardrail mode is hermetic_container.
	Default protocol.ContainerSpec
	// Mode returns the machine's effective guardrail mode.
	Mode func() string
	// TotalRAM returns the host's RAM in bytes (for the limits).
	TotalRAM func() uint64
	// Runtimes lists the host's container runtimes, preferred first (Detect).
	Runtimes func(ctx context.Context) []protocol.ContainerRuntime
	// Home is the user's home directory; Exe is syred's own executable (hooks and the
	// MCP bridge run it inside the container).
	Home   string
	Exe    string
	Logger *slog.Logger

	seq      atomic.Int64
	buildMu  sync.Mutex
	building map[string]*sync.Mutex
}

var defaultMachine atomic.Pointer[Machine]

// SetDefault installs the machine setup syred uses (nil: containers off, as in tests).
func SetDefault(m *Machine) { defaultMachine.Store(m) }

// Default is the installed machine setup, or nil.
func Default() *Machine { return defaultMachine.Load() }

// Request is one agent launch that may run in a container.
type Request struct {
	// Spec is the project's image (from the hub); nil or empty falls back to the
	// machine's when its guardrail mode is hermetic_container.
	Spec  *protocol.ContainerSpec
	Agent string
	Owner string
	Kind  protocol.ShedSession
	// Binary and Args are the host command (the driver's).
	Binary string
	Args   []string
	// Dir is the working directory; Roots are more directories the session works in
	// (an issue's per-repo checkouts). All are mounted read-write at the same path.
	Dir   string
	Roots []string
	// Env is the environment Syre sets for the agent (KEY=VALUE): passed into the
	// container by name, and paths in it to the agent's login are mounted.
	Env []string
	TTY bool
}

// Launch is a container start: run Binary with Args (the runtime), registered with the
// guard as Ref.
type Launch struct {
	Binary string
	Args   []string
	Ref    *guard.ContainerRef
	Image  string
}

// Unsupported says why hermetic_container can't run agent on goos ("" agent: any).
func Unsupported(goos, agent string) error {
	if goos == "linux" {
		return nil
	}
	if goos == "darwin" && keychainAgents[agent] {
		return fmt.Errorf("hermetic_container is not available for %s on macOS: its login lives in the macOS keychain, which a container cannot read. Run this project's sessions on a Linux machine, or turn its container image off", agent)
	}
	return fmt.Errorf("hermetic_container runs on Linux only (rootless Podman, else Docker); this machine runs %s. Run this project's sessions on a Linux machine, or turn its container image off", goos)
}

// keychainAgents keep their macOS login in the keychain.
var keychainAgents = map[string]bool{"claude": true, "copilot": true}

// Resolve is the image that applies to a session: the project's, else the machine's
// when its mode is hermetic_container. nil means the session runs as before.
func (m *Machine) Resolve(spec *protocol.ContainerSpec) (*protocol.ContainerSpec, error) {
	if !spec.IsZero() {
		s := *spec
		return &s, nil
	}
	if m == nil || m.Mode == nil || m.Mode() != ModeHermetic {
		return nil, nil
	}
	if m.Default.IsZero() {
		return nil, errors.New("this machine's guardrail mode is hermetic_container, but neither the project nor the machine names a container image (set the project's container image or Containerfile, or container_image in syred's config)")
	}
	s := m.Default
	return &s, nil
}

// Applies reports whether a session with spec would run in a container here.
func (m *Machine) Applies(spec *protocol.ContainerSpec) bool {
	s, err := m.Resolve(spec)
	return s != nil || err != nil
}

// Prepare returns the container launch for req, or nil when the session runs on the
// host (no image applies, or an interactive terminal). Errors are meant for the
// person: they say what is missing and what to change.
func (m *Machine) Prepare(ctx context.Context, req Request) (*Launch, error) {
	if req.Agent == "shell" {
		return nil, nil // terminals (and `login` in them) stay on the host
	}
	spec, err := m.Resolve(req.Spec)
	if err != nil || spec == nil {
		return nil, err
	}
	if err := Unsupported(goos, req.Agent); err != nil {
		return nil, err
	}
	if m == nil || m.Runtimes == nil {
		return nil, errors.New("hermetic_container: this syred has no container support set up")
	}
	rt, ok := Preferred(m.Runtimes(ctx))
	if !ok {
		return nil, errors.New("hermetic_container: no container runtime on this machine; install Podman (rootless) or Docker, or run this project's sessions elsewhere")
	}
	roots := uniqueDirs(append([]string{req.Dir}, req.Roots...))
	image, err := m.ensureImage(ctx, rt, *spec, roots)
	if err != nil {
		return nil, err
	}
	inner, binMounts, err := agentBinary(req.Binary)
	if err != nil {
		return nil, err
	}
	mounts := append(workMounts(ctx, roots), binMounts...)
	mounts = append(mounts, loginMounts(m.Home, req.Agent, req.Env)...)
	mounts = append(mounts, syreMounts(m.Home, m.Exe)...)
	mounts = append(mounts, argFileMounts(req.Args)...)
	mounts = dedupeMounts(mounts)

	name := Name(string(req.Kind), req.Owner, fmt.Sprintf("%d-%d", os.Getpid(), m.seq.Add(1)))
	total := uint64(0)
	if m.TotalRAM != nil {
		total = m.TotalRAM()
	}
	args := RunArgs(RunOptions{
		Runtime:  rt.Name,
		Rootless: rt.Rootless,
		Image:    image,
		Name:     name,
		Labels: map[string]string{
			LabelManaged: "1",
			LabelOwner:   req.Owner,
			LabelKind:    string(req.Kind),
		},
		Workdir: req.Dir,
		Mounts:  mounts,
		EnvKeys: envKeys(req.Env),
		TTY:     req.TTY,
		UID:     os.Getuid(),
		GID:     os.Getgid(),
		Limits:  DefaultLimits(total),
		Binary:  inner,
		Args:    req.Args,
	})
	return &Launch{
		Binary: rt.Path,
		Args:   args,
		Ref:    &guard.ContainerRef{Runtime: rt.Name, Path: rt.Path, Name: name},
		Image:  image,
	}, nil
}

// passEnv are passed from syred's environment when set, on top of the ones Syre sets
// for the session.
var passEnv = []string{"HOME", "USER", "LOGNAME", "TERM", "COLORTERM", "LANG", "LC_ALL", "TZ"}

// hostOnlyEnv describe the host, not the session, and would mislead the image: its own
// PATH finds its toolchain, and the host's runtime dir, sockets and loader settings are
// not in the container.
var hostOnlyEnv = []string{"PATH", "PWD", "OLDPWD", "SHLVL", "_", "TMPDIR", "XDG_RUNTIME_DIR", "DBUS_SESSION_BUS_ADDRESS", "SSH_AUTH_SOCK", "LD_LIBRARY_PATH", "LD_PRELOAD", "HOSTNAME", "INVOCATION_ID", "JOURNAL_STREAM", "NOTIFY_SOCKET", "MANAGERPID", "SYSTEMD_EXEC_PID"}

func envKeys(env []string) []string {
	keys := slices.Clone(passEnv)
	for _, kv := range env {
		k, _, ok := strings.Cut(kv, "=")
		if !ok || k == "" || slices.Contains(hostOnlyEnv, k) {
			continue
		}
		if !slices.Contains(keys, k) {
			keys = append(keys, k)
		}
	}
	return keys
}

// agentBinary is the agent's path inside the container and the mounts that put it
// there. System binaries (sh, git) are the image's own; anything else (an agent CLI in
// ~/.local, /opt, /usr/local) is the host's file, read-only at its resolved path.
func agentBinary(bin string) (string, []Mount, error) {
	if bin == "" {
		return "", nil, errors.New("hermetic_container: no agent binary")
	}
	path := bin
	if !filepath.IsAbs(path) {
		p, err := lookPath(bin)
		if err != nil {
			return "", nil, fmt.Errorf("hermetic_container: %s is not installed on this machine", bin)
		}
		path = p
	}
	if isSystemBinary(path) {
		return filepath.Base(path), nil, nil
	}
	real, err := filepath.EvalSymlinks(path)
	if err != nil {
		return "", nil, fmt.Errorf("hermetic_container: %s: %w", bin, err)
	}
	if isSystemBinary(real) {
		return filepath.Base(real), nil, nil
	}
	return real, []Mount{{Source: real, ReadOnly: true}}, nil
}

// loginDirs are where each agent keeps its login and session state, under the home
// directory. They are mounted read-write so the agent stays signed in and its sessions
// (which Syre reads for transcripts) land where they do on the host.
var loginDirs = map[string][]string{
	"claude":   {".claude", ".claude.json"},
	"codex":    {".codex"},
	"grok":     {".grok"},
	"copilot":  {".copilot", ".config/github-copilot"},
	"agy":      {".gemini"},
	"muse":     {".config/muse", ".local/share/muse"},
	"opencode": {".config/opencode", ".local/share/opencode"},
	"kiro":     {".kiro"},
	"pi":       {".pi"},
}

func loginMounts(home, agent string, env []string) []Mount {
	var out []Mount
	if home != "" {
		for _, rel := range loginDirs[agent] {
			p := filepath.Join(home, rel)
			if exists(p) {
				out = append(out, Mount{Source: p})
			}
		}
	}
	// An account's own config dir (CLAUDE_CONFIG_DIR, CODEX_HOME, ...) or an ephemeral
	// subscription credential slot dir (.syre-auth-*) is a path in its env: mount it read-write
	// so the CLI can write lockfiles, caches, and session logs inside its isolated dir.
	for _, kv := range env {
		_, v, ok := strings.Cut(kv, "=")
		if !ok || !filepath.IsAbs(v) {
			continue
		}
		clean := filepath.Clean(v)
		isEphemeralSlot := strings.Contains(clean, ".syre-auth-") || strings.Contains(clean, filepath.Join(".syre", "sessions"))
		if !isEphemeralSlot && (home == "" || !within(home, clean) || clean == filepath.Clean(home)) {
			continue
		}
		if exists(clean) {
			out = append(out, Mount{Source: clean})
		}
	}
	return out
}

// syreMounts are what Syre's hooks and MCP bridge need: syred itself (read-only) and
// ~/.syre (hook events, state).
func syreMounts(home, exe string) []Mount {
	var out []Mount
	if exe != "" {
		if real, err := filepath.EvalSymlinks(exe); err == nil && !isSystemBinary(real) {
			out = append(out, Mount{Source: real, ReadOnly: true})
			if real != exe && !isSystemBinary(exe) {
				out = append(out, Mount{Source: real, Target: exe, ReadOnly: true})
			}
		}
	}
	if home != "" {
		if p := filepath.Join(home, ".syre"); exists(p) {
			out = append(out, Mount{Source: p})
		}
	}
	return out
}

// argFileMounts mount files the command line names by absolute path (claude's
// --mcp-config file in the temp directory, a prompt file) read-only, so the agent finds
// them inside.
func argFileMounts(args []string) []Mount {
	var out []Mount
	for _, a := range args {
		if !filepath.IsAbs(a) || isSystemBinary(a) {
			continue
		}
		if st, err := os.Stat(a); err == nil && st.Mode().IsRegular() {
			out = append(out, Mount{Source: filepath.Clean(a), ReadOnly: true})
		}
	}
	return out
}

// workMounts are the session's directories plus each one's git common directory: a
// linked git worktree's .git file points at the main checkout's .git, where commits are written.
func workMounts(ctx context.Context, roots []string) []Mount {
	var out []Mount
	for _, d := range roots {
		if !exists(d) {
			continue
		}
		out = append(out, Mount{Source: d})
		if common := gitCommonDir(ctx, d); common != "" && !within(d, common) {
			out = append(out, Mount{Source: common})
		}
	}
	return out
}

// gitCommonDir is a variable so tests need no git.
var gitCommonDir = func(ctx context.Context, dir string) string {
	c, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	out, err := executil.CommandContext(c, "git", "-C", dir, "rev-parse", "--path-format=absolute", "--git-common-dir").Output()
	if err != nil {
		return ""
	}
	p := strings.TrimSpace(string(out))
	if !filepath.IsAbs(p) {
		return ""
	}
	return filepath.Clean(p)
}

// dedupeMounts drops repeats and mounts inside another read-write mount of the same
// tree (the outer one already covers them); order is kept.
func dedupeMounts(ms []Mount) []Mount {
	var out []Mount
	for _, m := range ms {
		dup := slices.ContainsFunc(out, func(o Mount) bool {
			if o.target() == m.target() {
				return true
			}
			return !o.ReadOnly && !m.ReadOnly && m.Target == "" && o.Target == "" && within(o.Source, m.Source)
		})
		if !dup {
			out = append(out, m)
		}
	}
	return out
}

func uniqueDirs(ds []string) []string {
	var out []string
	for _, d := range ds {
		if d == "" {
			continue
		}
		d = filepath.Clean(d)
		if !slices.Contains(out, d) {
			out = append(out, d)
		}
	}
	return out
}

func exists(p string) bool {
	_, err := os.Stat(p)
	return err == nil
}

// within reports whether p is base or inside it.
func within(base, p string) bool {
	rel, err := filepath.Rel(filepath.Clean(base), filepath.Clean(p))
	return err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

// ensureImage returns a runnable image reference for spec: the named image (pulled
// when missing), or the repo's Containerfile built as a local image tagged by its
// content and its build inputs (imageTag), so an unchanged one is built once.
func (m *Machine) ensureImage(ctx context.Context, rt protocol.ContainerRuntime, spec protocol.ContainerSpec, roots []string) (string, error) {
	if spec.Image != "" {
		img := strings.TrimSpace(spec.Image)
		if imageExists(ctx, rt, img) {
			return img, nil
		}
		c, cancel := context.WithTimeout(ctx, pullTimeout)
		defer cancel()
		if out, err := executil.CommandContext(c, rt.Path, "pull", img).CombinedOutput(); err != nil {
			return "", fmt.Errorf("hermetic_container: pulling image %s failed: %w: %s", img, err, lastLine(out))
		}
		return img, nil
	}
	file, ctxDir, err := findContainerfile(spec.Containerfile, roots)
	if err != nil {
		return "", err
	}
	raw, err := os.ReadFile(file)
	if err != nil {
		return "", fmt.Errorf("hermetic_container: %w", err)
	}
	tag, err := imageTag(ctx, spec.Containerfile, raw, ctxDir)
	if err != nil {
		return "", fmt.Errorf("hermetic_container: reading %s's build inputs: %w", spec.Containerfile, err)
	}
	lock := m.buildLock(tag)
	lock.Lock()
	defer lock.Unlock()
	if imageExists(ctx, rt, tag) {
		return tag, nil
	}
	c, cancel := context.WithTimeout(ctx, buildTimeout)
	defer cancel()
	if m.Logger != nil {
		m.Logger.Info("hermetic_container: building image", "containerfile", file, "tag", tag)
	}
	if out, err := executil.CommandContext(c, rt.Path, BuildArgs(tag, file, ctxDir)...).CombinedOutput(); err != nil {
		return "", fmt.Errorf("hermetic_container: building %s failed: %w: %s", spec.Containerfile, err, lastLine(out))
	}
	return tag, nil
}

func (m *Machine) buildLock(tag string) *sync.Mutex {
	m.buildMu.Lock()
	defer m.buildMu.Unlock()
	if m.building == nil {
		m.building = map[string]*sync.Mutex{}
	}
	l := m.building[tag]
	if l == nil {
		l = &sync.Mutex{}
		m.building[tag] = l
	}
	return l
}

// findContainerfile resolves rel (relative to a repo root) in the first root that has
// it, and returns the file and its build context (that root). rel must stay inside.
func findContainerfile(rel string, roots []string) (string, string, error) {
	rel = filepath.Clean(strings.TrimSpace(rel))
	if rel == "." || filepath.IsAbs(rel) || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return "", "", fmt.Errorf("hermetic_container: containerfile %q must be a path inside the repo", rel)
	}
	for _, r := range roots {
		p := filepath.Join(r, rel)
		if st, err := os.Stat(p); err == nil && !st.IsDir() {
			return p, r, nil
		}
	}
	return "", "", fmt.Errorf("hermetic_container: no %s in %s", rel, strings.Join(roots, ", "))
}

var imageExists = func(ctx context.Context, rt protocol.ContainerRuntime, ref string) bool {
	c, cancel := context.WithTimeout(ctx, probeTimeout)
	defer cancel()
	return executil.CommandContext(c, rt.Path, "image", "inspect", "--format", "{{.Id}}", ref).Run() == nil
}

func lastLine(out []byte) string {
	lines := strings.Split(strings.TrimSpace(string(out)), "\n")
	return strings.TrimSpace(lines[len(lines)-1])
}
