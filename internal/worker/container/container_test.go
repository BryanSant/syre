package container

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/BryanSant/syre/internal/protocol"
)

// Muse keeps its login in ~/.config/muse and its sessions in ~/.local/share/muse.
func TestLoginMountsMuse(t *testing.T) {
	home := t.TempDir()
	for _, rel := range []string{".config/muse", ".local/share/muse"} {
		if err := os.MkdirAll(filepath.Join(home, rel), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	var got []string
	for _, m := range loginMounts(home, "muse", nil) {
		got = append(got, m.Source)
	}
	want := []string{filepath.Join(home, ".config/muse"), filepath.Join(home, ".local/share/muse")}
	if !slices.Equal(got, want) {
		t.Fatalf("muse login mounts = %v, want %v", got, want)
	}
}

// A task's credential slot is in its syred's scratch directory under the state directory,
// which may be outside home: its config dir in the env is mounted read-write by its
// .syre-auth- name.
func TestLoginMountsTheSlotInScratch(t *testing.T) {
	home := t.TempDir()
	slot := filepath.Join(t.TempDir(), "state", "tmp", "m-1", "run-42", ".syre-auth-t1-123", "claude")
	if err := os.MkdirAll(slot, 0o700); err != nil {
		t.Fatal(err)
	}
	got := loginMounts(home, "claude", []string{"CLAUDE_CONFIG_DIR=" + slot})
	if want := []Mount{{Source: slot}}; !slices.Equal(got, want) {
		t.Fatalf("login mounts = %+v, want the slot read-write %+v", got, want)
	}
}

// pair reports whether flag is immediately followed by value in args.
func pair(args []string, flag, value string) bool {
	for i := 0; i+1 < len(args); i++ {
		if args[i] == flag && args[i+1] == value {
			return true
		}
	}
	return false
}

func TestRunArgsPodmanRootless(t *testing.T) {
	lim := DefaultLimits(32 << 30)
	args := RunArgs(RunOptions{
		Runtime: "podman", Rootless: true, Image: "localhost/proj:abc", Name: "syre-task-t1-1",
		Labels:  map[string]string{LabelOwner: "t1", LabelManaged: "1"},
		Workdir: "/home/u/src/wt/x",
		Mounts: []Mount{
			{Source: "/home/u/src/wt/x"},
			{Source: "/home/u/.local/share/claude/versions/2.1.0", ReadOnly: true},
			{Source: "/home/u/.claude"},
		},
		EnvKeys: []string{"HOME", "SYRE_TASK_ID", "CLAUDE_CONFIG_DIR"},
		TTY:     true, UID: 1000, GID: 1000, Limits: lim,
		Binary: "/home/u/.local/share/claude/versions/2.1.0", Args: []string{"--model", "opus", "--", "do it"},
	})
	if args[0] != "run" || !slices.Contains(args, "--rm") || !slices.Contains(args, "--tty") || !slices.Contains(args, "--interactive") || !slices.Contains(args, "--init") {
		t.Fatalf("base flags: %v", args)
	}
	for _, p := range [][2]string{
		{"--name", "syre-task-t1-1"},
		{"--userns", "keep-id"},
		{"--network", "host"},
		{"--security-opt", "label=disable"},
		{"--memory-reservation", "2147483648"}, // 32 GiB / 16, at the 2 GiB cap
		{"--memory", "34359738368"},            // the host's RAM: never binds first
		{"--memory-swap", "36507222016"},       // + 2 GiB of swap
		{"--cpu-shares", "512"},
		{"--workdir", "/home/u/src/wt/x"},
		{"--label", "io.syre.managed=1"},
		{"--label", "io.syre.owner=t1"},
		{"--mount", "type=bind,source=/home/u/src/wt/x,target=/home/u/src/wt/x"},
		{"--mount", "type=bind,source=/home/u/.local/share/claude/versions/2.1.0,target=/home/u/.local/share/claude/versions/2.1.0,readonly"},
		{"--mount", "type=bind,source=/home/u/.claude,target=/home/u/.claude"},
		{"--env", "SYRE_TASK_ID"},
		{"--env", "CLAUDE_CONFIG_DIR"},
		{"--entrypoint", ""},
	} {
		if !pair(args, p[0], p[1]) {
			t.Errorf("missing %s %s in %v", p[0], p[1], args)
		}
	}
	if slices.Contains(args, "--user") {
		t.Errorf("rootless podman maps the user with keep-id, not --user: %v", args)
	}
	// Values never appear on the command line: env passes by name only.
	for _, a := range args {
		if strings.Contains(a, "=") && strings.HasPrefix(a, "SYRE_TASK_ID") {
			t.Errorf("env value on argv: %q", a)
		}
	}
	tail := args[len(args)-6:]
	if !slices.Equal(tail, []string{"localhost/proj:abc", "/home/u/.local/share/claude/versions/2.1.0", "--model", "opus", "--", "do it"}) {
		t.Fatalf("image and command must come last: %v", tail)
	}
}

// --mount is a CSV record: a path with a comma is quoted, not split into options.
func TestRunArgsMountWithACommaInThePath(t *testing.T) {
	args := RunArgs(RunOptions{Runtime: "podman", Image: "fedora:45", Name: "n", Binary: "sh",
		Mounts: []Mount{{Source: "/home/u/src/a,b", ReadOnly: true}}})
	want := `type=bind,"source=/home/u/src/a,b","target=/home/u/src/a,b",readonly`
	if !pair(args, "--mount", want) {
		t.Fatalf("mount: %v", args)
	}
}

func TestRunArgsDocker(t *testing.T) {
	rootful := RunArgs(RunOptions{Runtime: "docker", Image: "fedora:45", Name: "n", UID: 1000, GID: 100, Binary: "sh", Limits: DefaultLimits(8 << 30)})
	if !pair(rootful, "--user", "1000:100") || slices.Contains(rootful, "--userns") {
		t.Fatalf("rootful docker runs as the host user: %v", rootful)
	}
	if slices.Contains(rootful, "--tty") {
		t.Fatalf("no tty unless asked (chats use pipes): %v", rootful)
	}
	if !pair(rootful, "--memory-reservation", "536870912") { // 8 GiB / 16
		t.Fatalf("reservation: %v", rootful)
	}
	if !pair(rootful, "--memory-swap", "10737418240") { // 8 GiB + 2 GiB
		t.Fatalf("swap cap: %v", rootful)
	}
	rootless := RunArgs(RunOptions{Runtime: "docker", Rootless: true, Image: "fedora:45", Name: "n", UID: 1000, GID: 100, Binary: "sh"})
	if slices.Contains(rootless, "--user") || slices.Contains(rootless, "--userns") {
		t.Fatalf("rootless docker's root is the host user: %v", rootless)
	}
}

func TestDefaultLimitsAreSoft(t *testing.T) {
	small := DefaultLimits(1 << 30)
	if small.MemoryReservation != 256<<20 || small.Memory != 1<<30 || small.MemorySwap != 1<<30+256<<20 {
		t.Fatalf("1 GiB host: %+v", small)
	}
	if l := DefaultLimits(0); l.Memory != 0 || l.MemoryReservation != 0 || l.CPUShares != 512 {
		t.Fatalf("unknown RAM sets no memory flags: %+v", l)
	}
	args := RunArgs(RunOptions{Runtime: "podman", Rootless: true, Image: "i", Name: "n", Binary: "sh", Limits: DefaultLimits(0)})
	if slices.Contains(args, "--memory") || slices.Contains(args, "--memory-swap") {
		t.Fatalf("no memory cap without a known RAM size: %v", args)
	}
}

func TestBuildArgs(t *testing.T) {
	got := BuildArgs("localhost/syre-hermetic:abc", "/r/Containerfile", "/r")
	want := []string{"build", "--tag", "localhost/syre-hermetic:abc", "--file", "/r/Containerfile", "--label", "io.syre.managed=1", "/r"}
	if !slices.Equal(got, want) {
		t.Fatalf("got %v", got)
	}
}

func TestName(t *testing.T) {
	if got := Name("task", "0f9c/x y", "12-3"); got != "syre-task-0f9c-x-y-12-3" {
		t.Fatalf("got %q", got)
	}
	if got := Name("", "", "1"); got != "syre-session-1" {
		t.Fatalf("got %q", got)
	}
}

func TestUnsupported(t *testing.T) {
	if err := Unsupported("linux", "claude"); err != nil {
		t.Fatal(err)
	}
	err := Unsupported("darwin", "claude")
	if err == nil || !strings.Contains(err.Error(), "keychain") {
		t.Fatalf("claude on macOS: %v", err)
	}
	err = Unsupported("darwin", "codex")
	if err == nil || !strings.Contains(err.Error(), "Linux only") {
		t.Fatalf("codex on macOS: %v", err)
	}
	if err := Unsupported("windows", "codex"); err == nil || !strings.Contains(err.Error(), "windows") {
		t.Fatalf("windows: %v", err)
	}
}

func TestResolve(t *testing.T) {
	mode := "adaptive"
	m := &Machine{Mode: func() string { return mode }}
	// Acceptance 0: a project that names no image, on a machine not in
	// hermetic_container, runs as before.
	if s, err := m.Resolve(nil); s != nil || err != nil {
		t.Fatalf("not opted in: %v %v", s, err)
	}
	if s, err := (*Machine)(nil).Resolve(&protocol.ContainerSpec{}); s != nil || err != nil {
		t.Fatalf("no machine, empty spec: %v %v", s, err)
	}
	if s, _ := m.Resolve(&protocol.ContainerSpec{Image: "fedora:45"}); s == nil || s.Image != "fedora:45" {
		t.Fatalf("project image: %v", s)
	}
	mode = ModeHermetic
	if _, err := m.Resolve(nil); err == nil || !strings.Contains(err.Error(), "names a container image") {
		t.Fatalf("hermetic machine without an image: %v", err)
	}
	m.Default = protocol.ContainerSpec{Containerfile: "Containerfile"}
	if s, _ := m.Resolve(nil); s == nil || s.Containerfile != "Containerfile" {
		t.Fatalf("machine default: %v", s)
	}
	if s, _ := m.Resolve(&protocol.ContainerSpec{Image: "proj:1"}); s.Image != "proj:1" || s.Containerfile != "" {
		t.Fatalf("the project's image wins: %v", s)
	}
}

func TestPrepareNotOptedInIsUntouched(t *testing.T) {
	m := &Machine{Mode: func() string { return "adaptive_strict" }}
	l, err := m.Prepare(context.Background(), Request{Agent: "claude", Binary: "claude", Dir: t.TempDir()})
	if l != nil || err != nil {
		t.Fatalf("got %v %v", l, err)
	}
	if l, err := (*Machine)(nil).Prepare(context.Background(), Request{Agent: "claude"}); l != nil || err != nil {
		t.Fatalf("no machine: %v %v", l, err)
	}
}

func TestPrepareShellStaysOnHost(t *testing.T) {
	m := &Machine{Mode: func() string { return ModeHermetic }, Default: protocol.ContainerSpec{Image: "x"}}
	if l, err := m.Prepare(context.Background(), Request{Agent: "shell", Spec: &protocol.ContainerSpec{Image: "x"}}); l != nil || err != nil {
		t.Fatalf("terminals stay on the host: %v %v", l, err)
	}
}

func withLinux(t *testing.T) {
	t.Helper()
	old := goos
	goos = "linux"
	t.Cleanup(func() { goos = old })
}

func TestPrepareNoRuntime(t *testing.T) {
	withLinux(t)
	m := &Machine{Runtimes: func(context.Context) []protocol.ContainerRuntime { return nil }}
	_, err := m.Prepare(context.Background(), Request{Agent: "mock", Spec: &protocol.ContainerSpec{Image: "x"}, Binary: "sh"})
	if err == nil || !strings.Contains(err.Error(), "no container runtime") {
		t.Fatalf("got %v", err)
	}
}

func TestPrepareMountsAndCommand(t *testing.T) {
	withLinux(t)
	home := realDir(t)
	work := filepath.Join(home, "src", "proj")
	common := filepath.Join(home, "src", "main", ".git")
	agentDir := filepath.Join(home, ".local", "share", "claude", "versions")
	for _, d := range []string{work, common, agentDir, filepath.Join(home, ".local", "bin"), filepath.Join(home, ".claude"), filepath.Join(home, ".syre"), filepath.Join(home, ".claude-2")} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	real := filepath.Join(agentDir, "2.1.0")
	if err := os.WriteFile(real, []byte("\x7fELF"), 0o755); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(home, ".local", "bin", "claude")
	if err := os.Symlink(real, link); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(home, ".claude.json"), []byte("{}"), 0o600); err != nil {
		t.Fatal(err)
	}
	mcp := filepath.Join(realDir(t), "syre-mcp-1.json")
	if err := os.WriteFile(mcp, []byte("{}"), 0o600); err != nil {
		t.Fatal(err)
	}
	exe := filepath.Join(home, "bin", "syred")
	if err := os.MkdirAll(filepath.Dir(exe), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(exe, nil, 0o755); err != nil {
		t.Fatal(err)
	}
	oldGit, oldExists := gitCommonDir, imageExists
	gitCommonDir = func(_ context.Context, dir string) string {
		if dir == work {
			return common
		}
		return ""
	}
	imageExists = func(context.Context, protocol.ContainerRuntime, string) bool { return true }
	t.Cleanup(func() { gitCommonDir, imageExists = oldGit, oldExists })

	m := &Machine{
		Runtimes: func(context.Context) []protocol.ContainerRuntime {
			return []protocol.ContainerRuntime{{Name: "podman", Path: "/usr/bin/podman", Rootless: true}}
		},
		TotalRAM: func() uint64 { return 16 << 30 },
		Home:     home,
		Exe:      exe,
	}
	l, err := m.Prepare(context.Background(), Request{
		Spec: &protocol.ContainerSpec{Image: "fedora:45"}, Agent: "claude", Owner: "task-1", Kind: "task",
		Binary: link, Args: []string{"--mcp-config", mcp, "-p", "--", "hi"},
		Dir: work, Env: []string{"CLAUDE_CONFIG_DIR=" + filepath.Join(home, ".claude-2"), "SYRE_TASK_ID=task-1", "PATH=/host/bin"},
		TTY: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	if l.Binary != "/usr/bin/podman" || l.Ref == nil || l.Ref.Runtime != "podman" || !strings.HasPrefix(l.Ref.Name, "syre-task-task-1-") {
		t.Fatalf("launch: %+v", l)
	}
	mount := func(src string, ro bool) string {
		v := "type=bind,source=" + src + ",target=" + src
		if ro {
			v += ",readonly"
		}
		return v
	}
	for _, want := range []string{
		mount(work, false),
		mount(common, false), // the checkout's commits land in the main checkout's .git
		mount(real, true),    // the agent, by its resolved path
		mount(filepath.Join(home, ".claude"), false),
		mount(filepath.Join(home, ".claude.json"), false),
		mount(filepath.Join(home, ".claude-2"), false), // the account's CLAUDE_CONFIG_DIR
		mount(filepath.Join(home, ".syre"), false),
		mount(exe, true),
		mount(mcp, true), // a file the command line names
	} {
		if !pair(l.Args, "--mount", want) {
			t.Errorf("missing mount %s in %v", want, l.Args)
		}
	}
	if !pair(l.Args, "--env", "SYRE_TASK_ID") || !pair(l.Args, "--env", "CLAUDE_CONFIG_DIR") || pair(l.Args, "--env", "PATH") {
		t.Errorf("env: %v", l.Args)
	}
	if !pair(l.Args, "fedora:45", real) {
		t.Errorf("the agent runs by its real path in the image: %v", l.Args)
	}
}

func TestPrepareSystemBinaryUsesImagesOwn(t *testing.T) {
	if runtime.GOOS == "windows" {
		// The agent's path is a host path, and /bin/sh is neither absolute nor under /bin
		// to Windows' path/filepath. Prepare never gets this far on Windows (Unsupported).
		t.Skip("system binaries are Linux host paths; hermetic_container runs on Linux only")
	}
	withLinux(t)
	imageExists = func(context.Context, protocol.ContainerRuntime, string) bool { return true }
	t.Cleanup(func() { imageExists = defaultImageExists })
	m := &Machine{Runtimes: func(context.Context) []protocol.ContainerRuntime {
		return []protocol.ContainerRuntime{{Name: "docker", Path: "/usr/bin/docker"}}
	}}
	l, err := m.Prepare(context.Background(), Request{Spec: &protocol.ContainerSpec{Image: "alpine"}, Agent: "mock", Binary: "/bin/sh", Args: []string{"-c", "echo hi"}})
	if err != nil {
		t.Fatal(err)
	}
	if !pair(l.Args, "alpine", "sh") || slices.ContainsFunc(l.Args, func(a string) bool { return strings.Contains(a, "source=/bin/sh") }) {
		t.Fatalf("got %v", l.Args)
	}
}

var defaultImageExists = imageExists

// realDir is a temp dir by its resolved path (macOS's /var is a symlink).
func realDir(t *testing.T) string {
	d, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	return d
}

func TestFindContainerfile(t *testing.T) {
	root := t.TempDir()
	if err := os.MkdirAll(filepath.Join(root, "ci"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "ci", "Containerfile"), []byte("FROM fedora:45\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	f, ctxDir, err := findContainerfile("ci/Containerfile", []string{"/nonexistent", root})
	if err != nil || f != filepath.Join(root, "ci", "Containerfile") || ctxDir != root {
		t.Fatalf("got %q %q %v", f, ctxDir, err)
	}
	for _, bad := range []string{"../x", "/etc/passwd", "", "."} {
		if _, _, err := findContainerfile(bad, []string{root}); err == nil {
			t.Errorf("%q accepted", bad)
		}
	}
	if _, _, err := findContainerfile("Containerfile", []string{root}); err == nil || !strings.Contains(err.Error(), "no Containerfile") {
		t.Errorf("missing file: %v", err)
	}
}

func TestDedupeMounts(t *testing.T) {
	got := dedupeMounts([]Mount{
		{Source: "/w"}, {Source: "/w/.git"}, {Source: "/w"}, {Source: "/a", ReadOnly: true}, {Source: "/w/bin/x", ReadOnly: true},
	})
	want := []Mount{{Source: "/w"}, {Source: "/a", ReadOnly: true}, {Source: "/w/bin/x", ReadOnly: true}}
	if !slices.Equal(got, want) {
		t.Fatalf("got %v", got)
	}
}

func TestDetect(t *testing.T) {
	withLinux(t)
	oldLook, oldRun, oldShim := lookPath, runProbe, podmanShim
	t.Cleanup(func() {
		lookPath, runProbe, podmanShim = oldLook, oldRun, oldShim
		detectAt = detectAt.AddDate(-1, 0, 0)
	})
	shim := true
	lookPath = func(name string) (string, error) { return "/usr/bin/" + name, nil }
	podmanShim = func(string) bool { return shim }
	runProbe = func(_ context.Context, bin string, args ...string) (string, error) {
		switch {
		case strings.HasSuffix(bin, "podman") && args[0] == "version":
			return "6.2.0", nil
		case strings.HasSuffix(bin, "podman"):
			return "true", nil
		case args[0] == "version":
			return "28.0.1", nil
		default:
			return "[name=seccomp,profile=builtin name=rootless name=cgroupns]", nil
		}
	}
	got, complete := probeRuntimes(context.Background())
	if len(got) != 1 || got[0].Name != "podman" || !got[0].Rootless || got[0].Version != "6.2.0" || !complete {
		t.Fatalf("podman with podman-docker's shim: %+v", got)
	}
	shim = false
	got, complete = probeRuntimes(context.Background())
	if len(got) != 2 || got[0].Name != "podman" || got[1].Name != "docker" || !got[1].Rootless || !complete {
		t.Fatalf("both: %+v", got)
	}
	goos = "darwin"
	if rs := Detect(context.Background()); rs != nil {
		t.Fatalf("not offered off Linux: %+v", rs)
	}
}

// A cancelled or failed probe must not hide an installed runtime for detectTTL.
func TestDetectDoesNotKeepAFailedProbe(t *testing.T) {
	withLinux(t)
	oldLook, oldRun := lookPath, runProbe
	t.Cleanup(func() {
		lookPath, runProbe = oldLook, oldRun
		detectAt = time.Time{}
	})
	detectAt = time.Time{}
	lookPath = func(name string) (string, error) {
		if name == "podman" {
			return "/usr/bin/podman", nil
		}
		return "", exec.ErrNotFound
	}
	fail := true
	runProbe = func(ctx context.Context, _ string, args ...string) (string, error) {
		if err := ctx.Err(); err != nil {
			return "", err
		}
		if fail {
			return "", errors.New("timed out")
		}
		if args[0] == "version" {
			return "6.2.0", nil
		}
		return "true", nil
	}

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if rs := Detect(ctx); len(rs) != 0 {
		t.Fatalf("cancelled: %+v", rs)
	}
	fail = false
	if rs := Detect(context.Background()); len(rs) != 1 {
		t.Fatalf("after a cancelled probe: %+v", rs)
	}

	detectAt, fail = time.Time{}, true
	if rs := Detect(context.Background()); len(rs) != 0 {
		t.Fatalf("failing probe: %+v", rs)
	}
	if detectFor != detectRetryTTL {
		t.Fatalf("a failed probe is kept for %s, want %s", detectFor, detectRetryTTL)
	}
}

func TestRuntimeOrder(t *testing.T) {
	rs := []protocol.ContainerRuntime{{Name: "docker"}, {Name: "podman"}, {Name: "docker", Rootless: true}, {Name: "podman", Rootless: true}}
	sortRuntimes(rs)
	got := []string{}
	for _, r := range rs {
		got = append(got, r.Name+map[bool]string{true: "-rootless", false: ""}[r.Rootless])
	}
	if !slices.Equal(got, []string{"podman-rootless", "podman", "docker-rootless", "docker"}) {
		t.Fatalf("got %v", got)
	}
}

// The compose command matches the runtime that loads the images: podman-compose (or
// podman's own compose with a provider) for Podman, the plugin (or docker-compose) for
// Docker; none of the other runtime.
func TestComposeCommand(t *testing.T) {
	oldLook, oldRun := lookPath, runProbe
	t.Cleanup(func() { lookPath, runProbe = oldLook, oldRun })
	onPath := map[string]bool{}
	providers := map[string]bool{}
	lookPath = func(name string) (string, error) {
		if onPath[name] {
			return "/usr/bin/" + name, nil
		}
		return "", errors.New("not found")
	}
	runProbe = func(_ context.Context, bin string, args ...string) (string, error) {
		if providers[bin] && args[0] == "compose" {
			return "2.40.3", nil
		}
		return "", errors.New("no compose provider")
	}
	podman := protocol.ContainerRuntime{Name: "podman", Path: "/usr/bin/podman"}
	docker := protocol.ContainerRuntime{Name: "docker", Path: "/usr/bin/docker"}
	ctx := context.Background()
	if _, err := ComposeCommand(ctx, podman); err == nil || !strings.Contains(err.Error(), "podman-compose") {
		t.Fatalf("podman with nothing: %v", err)
	}
	onPath["docker-compose"] = true // Docker's standalone binary does not drive Podman by itself
	if _, err := ComposeCommand(ctx, podman); err == nil {
		t.Fatal("podman took docker-compose")
	}
	providers["/usr/bin/podman"] = true
	if got, err := ComposeCommand(ctx, podman); err != nil || !slices.Equal(got, []string{"/usr/bin/podman", "compose"}) {
		t.Fatalf("podman compose: %v %v", got, err)
	}
	onPath["podman-compose"] = true
	if got, err := ComposeCommand(ctx, podman); err != nil || !slices.Equal(got, []string{"/usr/bin/podman-compose"}) {
		t.Fatalf("podman-compose first: %v %v", got, err)
	}
	if got, err := ComposeCommand(ctx, docker); err != nil || !slices.Equal(got, []string{"/usr/bin/docker-compose"}) {
		t.Fatalf("docker-compose: %v %v", got, err)
	}
	providers["/usr/bin/docker"] = true
	if got, err := ComposeCommand(ctx, docker); err != nil || !slices.Equal(got, []string{"/usr/bin/docker", "compose"}) {
		t.Fatalf("the plugin first: %v %v", got, err)
	}
}
