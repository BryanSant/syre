package guest

import (
	"context"
	"fmt"
	"io"
	"os"
	"regexp"
	"strings"
	"time"

	"github.com/BryanSant/syre/internal/install"
	"github.com/BryanSant/syre/internal/protocol"
)

var uuidLineRe = regexp.MustCompile(`(?m)^\s*([0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12})\s*$`)

// BootstrapOptions configures installing and starting syred inside a guest.
type BootstrapOptions struct {
	Driver     Driver
	Target     string
	User       string
	Name       string
	HostGroup  string
	StateDir   string
	Sandbox    bool
	EnableMock bool
	// AcquireBinary returns an io.ReadCloser for the syred binary matching (goos, goarch).
	AcquireBinary func(ctx context.Context, goos, goarch string) (io.ReadCloser, error)
	// OnStage receives progress updates.
	OnStage func(stage, label string, status protocol.StageStatus, detail string)
}

// BootstrapResult is the outcome of Bootstrap.
type BootstrapResult struct {
	Entry          Entry
	OS             string
	Arch           string
	ServiceMode    string // "systemd" | "launchd" | "nohup"
	HooksInstalled bool
}

func defaultGuestName(target string) string {
	host, _ := os.Hostname()
	host = strings.TrimSpace(host)
	cleanTarget := strings.TrimSpace(target)
	if host == "" {
		return cleanTarget
	}
	return host + "-" + cleanTarget
}

// Bootstrap probes a guest, installs syred into it via stdin, learns its worker ID,
// installs agent hooks, starts the guest daemon, and records it in stateDir/guests.json.
func Bootstrap(ctx context.Context, opts BootstrapOptions) (BootstrapResult, error) {
	if opts.Driver == nil {
		return BootstrapResult{}, ErrUnknownDriver
	}
	if strings.TrimSpace(opts.Target) == "" {
		return BootstrapResult{}, fmt.Errorf("guest target is required")
	}
	if opts.AcquireBinary == nil {
		return BootstrapResult{}, fmt.Errorf("AcquireBinary callback is required")
	}
	notify := func(stage, label string, status protocol.StageStatus, detail string) {
		if opts.OnStage != nil {
			opts.OnStage(stage, label, status, detail)
		}
	}

	// 1. Probe OS/arch
	notify("probing", "Probing guest", protocol.StageRunning, fmt.Sprintf("Checking %s (%s)", opts.Target, opts.Driver.Kind()))
	rOS, rArch, err := opts.Driver.ProbeArch(ctx, opts.Target, opts.User)
	if err != nil {
		notify("probing", "Probing guest", protocol.StageError, err.Error())
		return BootstrapResult{}, fmt.Errorf("probe guest %s: %w", opts.Target, err)
	}
	notify("probing", "Probing guest", protocol.StageOK, fmt.Sprintf("%s/%s", rOS, rArch))

	// 2. Acquire and inject syred binary
	notify("installing_daemon", "Installing syred", protocol.StageRunning, fmt.Sprintf("Transferring syred (%s/%s) into %s", rOS, rArch, opts.Target))
	rc, err := opts.AcquireBinary(ctx, rOS, rArch)
	if err != nil {
		notify("installing_daemon", "Installing syred", protocol.StageError, err.Error())
		return BootstrapResult{}, fmt.Errorf("acquire syred binary (%s/%s): %w", rOS, rArch, err)
	}
	exe, ierr := opts.Driver.InstallBinary(ctx, opts.Target, opts.User, rc)
	_ = rc.Close()
	if ierr != nil {
		notify("installing_daemon", "Installing syred", protocol.StageError, ierr.Error())
		return BootstrapResult{}, ierr
	}
	notify("installing_daemon", "Installing syred", protocol.StageOK, exe)

	// 3. Learn worker ID
	name := strings.TrimSpace(opts.Name)
	if name == "" {
		name = defaultGuestName(opts.Target)
	}
	hostGroup := strings.TrimSpace(opts.HostGroup)
	if hostGroup == "" {
		hostGroup, _ = os.Hostname()
	}
	idOut, err := opts.Driver.RunCommand(ctx, opts.Target, opts.User, []string{exe, "id", "--name", name}, nil)
	if err != nil {
		return BootstrapResult{}, fmt.Errorf("read guest worker id: %w", err)
	}
	m := uuidLineRe.FindStringSubmatch(idOut)
	if len(m) < 2 {
		return BootstrapResult{}, fmt.Errorf("unexpected syred id output: %q", strings.TrimSpace(idOut))
	}
	workerID := strings.ToLower(m[1])

	// 4. Install agent hooks (best-effort)
	notify("installing_hooks", "Installing agent hooks", protocol.StageRunning, "Configuring agent hooks inside guest")
	hooksOK := false
	if _, herr := opts.Driver.RunCommand(ctx, opts.Target, opts.User, []string{exe, "install-hooks"}, nil); herr == nil {
		hooksOK = true
		notify("installing_hooks", "Installing agent hooks", protocol.StageOK, "Hooks configured")
	} else {
		notify("installing_hooks", "Installing agent hooks", protocol.StageSkipped, herr.Error())
	}

	// 5. Start guest daemon (the OS's user service if available, else detached)
	entry := Entry{
		WorkerID:   workerID,
		Kind:       opts.Driver.Kind(),
		Target:     opts.Target,
		User:       opts.User,
		Exe:        exe,
		Name:       name,
		HostGroup:  hostGroup,
		Sandbox:    opts.Sandbox,
		EnableMock: opts.EnableMock,
		AddedAt:    time.Now().UTC(),
	}
	notify("starting_daemon", "Starting daemon", protocol.StageRunning, "Starting syred inside guest")
	detached, err := startDaemonInGuest(ctx, opts.Driver, entry)
	if err != nil {
		notify("starting_daemon", "Starting daemon", protocol.StageError, err.Error())
		return BootstrapResult{}, err
	}
	serviceMode := "nohup"
	if !detached {
		serviceMode = map[string]string{"linux": "systemd", "darwin": "launchd"}[rOS]
	}
	notify("starting_daemon", "Starting daemon", protocol.StageOK, "Running ("+serviceMode+")")

	// 6. Persist guests.json entry
	if err := UpdateRegistry(opts.StateDir, func(reg *Registry) error {
		reg.Put(entry)
		return nil
	}); err != nil {
		return BootstrapResult{}, err
	}

	notify("ready", "Ready", protocol.StageOK, name)
	return BootstrapResult{
		Entry:          entry,
		OS:             rOS,
		Arch:           rArch,
		ServiceMode:    serviceMode,
		HooksInstalled: hooksOK,
	}, nil
}

// startDaemonInGuest registers and starts the guest's syred with `syred install` (a
// systemd user unit on Linux, a LaunchAgent on macOS), or, when the guest has no systemd user manager
// (a container, WSL without systemd), detached from a config it writes. It runs from
// entry's own settings, so a restart starts the daemon the bootstrap set up. detached
// reports the fallback.
func startDaemonInGuest(ctx context.Context, drv Driver, entry Entry) (detached bool, err error) {
	argv := []string{entry.Exe, "install", "--name", entry.Name}
	if entry.HostGroup != "" {
		argv = append(argv, "--host-group", entry.HostGroup)
	}
	if entry.Sandbox {
		argv = append(argv, "--sandbox")
	}
	if entry.EnableMock {
		argv = append(argv, "--enable-mock-driver")
	}
	_, err = drv.RunCommand(ctx, entry.Target, entry.User, argv, nil)
	if err == nil {
		return false, nil
	}
	if !install.NoUserManager(err) {
		return false, fmt.Errorf("start guest syred: %w", err)
	}
	base := install.NohupBase(entry.Name)
	cfg, err := install.NohupConfig{
		Name:             entry.Name,
		HostGroup:        entry.HostGroup,
		Sandbox:          entry.Sandbox,
		EnableMockDriver: entry.EnableMock,
	}.Marshal()
	if err != nil {
		return false, err
	}
	if _, err := drv.RunCommand(ctx, entry.Target, entry.User, []string{"sh", "-c", install.WriteNohupConfigCmd(base)}, cfg); err != nil {
		return false, fmt.Errorf("write guest nohup config: %w", err)
	}
	if _, err := drv.RunCommand(ctx, entry.Target, entry.User, []string{"sh", "-c", install.NohupStartCmd(entry.Exe, base)}, nil); err != nil {
		return false, fmt.Errorf("start guest syred via nohup: %w", err)
	}
	return true, nil
}

// StartGuest restarts a previously registered guest's syred daemon, with the name, host
// group, sandbox and mock driver it was bootstrapped with.
func StartGuest(ctx context.Context, stateDir, workerID string) error {
	return startGuest(ctx, stateDir, workerID, DriverFor)
}

func startGuest(ctx context.Context, stateDir, workerID string, driverFor func(Kind) Driver) error {
	reg, err := LoadRegistry(stateDir)
	if err != nil {
		return err
	}
	entry, ok := reg.Get(workerID)
	if !ok {
		return fmt.Errorf("guest %s not found in registry", workerID)
	}
	drv := driverFor(entry.Kind)
	if drv == nil {
		return fmt.Errorf("%w: %s", ErrUnknownDriver, entry.Kind)
	}
	if entry.Name == "" {
		entry.Name = defaultGuestName(entry.Target)
	}
	_, err = startDaemonInGuest(ctx, drv, entry)
	return err
}

// StopGuest stops a previously registered guest's syred daemon.
func StopGuest(ctx context.Context, stateDir, workerID string) error {
	reg, err := LoadRegistry(stateDir)
	if err != nil {
		return err
	}
	entry, ok := reg.Get(workerID)
	if !ok {
		return fmt.Errorf("guest %s not found in registry", workerID)
	}
	drv := DriverFor(entry.Kind)
	if drv == nil {
		return fmt.Errorf("%w: %s", ErrUnknownDriver, entry.Kind)
	}
	_, err = drv.RunCommand(ctx, entry.Target, entry.User, []string{entry.Exe, "stop"}, nil)
	return err
}

// StatusGuest runs `syred status --json --name <name>` in a registered guest and
// returns what it printed (running.Report): why the guest's syred is not running.
func StatusGuest(ctx context.Context, stateDir, workerID string) (string, error) {
	reg, err := LoadRegistry(stateDir)
	if err != nil {
		return "", err
	}
	entry, ok := reg.Get(workerID)
	if !ok {
		return "", fmt.Errorf("guest %s not found in registry", workerID)
	}
	drv := DriverFor(entry.Kind)
	if drv == nil {
		return "", fmt.Errorf("%w: %s", ErrUnknownDriver, entry.Kind)
	}
	name := entry.Name
	if name == "" {
		name = defaultGuestName(entry.Target)
	}
	out, err := drv.RunCommand(ctx, entry.Target, entry.User, []string{entry.Exe, "status", "--json", "--name", name}, nil)
	return strings.TrimSpace(out), err
}

// RemoveGuest deletes workerID from guests.json (and best-effort stops syred inside the guest).
func RemoveGuest(ctx context.Context, stateDir, workerID string) error {
	reg, err := LoadRegistry(stateDir)
	if err != nil {
		return err
	}
	entry, ok := reg.Get(workerID)
	if !ok {
		return nil
	}
	if drv := DriverFor(entry.Kind); drv != nil {
		_, _ = drv.RunCommand(ctx, entry.Target, entry.User, []string{entry.Exe, "uninstall", "--worker", workerID}, nil)
	}
	return UpdateRegistry(stateDir, func(reg *Registry) error {
		reg.Delete(workerID)
		return nil
	})
}
