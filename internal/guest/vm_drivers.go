package guest

import (
	"bytes"
	"context"
	"encoding/json/v2"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/BryanSant/syre/internal/executil"
)

const vmListTimeout = 2 * time.Second

// --- Lima / Colima ---

type limaDriver struct {
	lookFn func(string) (string, error)
}

func newLimaDriver() *limaDriver { return &limaDriver{lookFn: exec.LookPath} }

func (d *limaDriver) Kind() Kind { return KindLima }

func (d *limaDriver) resolveBin() (string, error) {
	fn := d.lookFn
	if fn == nil {
		fn = exec.LookPath
	}
	return fn("limactl")
}

func (d *limaDriver) Available(_ context.Context) bool {
	if _, err := d.resolveBin(); err != nil {
		return false
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return false
	}
	st, err := os.Stat(filepath.Join(home, ".lima"))
	return err == nil && st.IsDir()
}

func (d *limaDriver) List(ctx context.Context) ([]DiscoveredGuest, error) {
	bin, err := d.resolveBin()
	if err != nil {
		return nil, err
	}
	lctx, cancel := context.WithTimeout(ctx, vmListTimeout)
	defer cancel()
	out, err := executil.CommandContext(lctx, bin, "list", "--json").Output()
	if err != nil {
		return nil, err
	}
	return parseLimaList(out)
}

func (d *limaDriver) ProbeArch(ctx context.Context, target, user string) (string, string, error) {
	out, err := d.RunCommand(ctx, target, user, []string{"sh", "-c", "uname -s && uname -m"}, nil)
	if err != nil {
		return "", "", err
	}
	return ParseUname(out)
}

func (d *limaDriver) InstallBinary(ctx context.Context, target, _ string, binReader io.Reader) (string, error) {
	return runShellInstall(ctx, d, target, "", binReader)
}

func (d *limaDriver) RunCommand(ctx context.Context, target, _ string, argv []string, stdin []byte) (string, error) {
	bin, err := d.resolveBin()
	if err != nil {
		return "", err
	}
	args := append([]string{"shell", target, "--"}, argv...)
	return runSimpleCmd(ctx, bin, args, stdin, "lima "+target)
}

func (d *limaDriver) AttachCmd(ctx context.Context, entry Entry) (*exec.Cmd, error) {
	bin, err := d.resolveBin()
	if err != nil {
		return nil, err
	}
	exe := entry.Exe
	if exe == "" {
		exe = "syred"
	}
	return executil.CommandContext(ctx, bin, "shell", entry.Target, "--", exe, "attach", entry.WorkerID), nil
}

type limaEntry struct {
	Name   string `json:"name"`
	Status string `json:"status"`
	Arch   string `json:"arch"`
}

func parseLimaList(raw []byte) ([]DiscoveredGuest, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return nil, nil
	}
	var out []DiscoveredGuest
	for _, line := range bytes.Split(trimmed, []byte("\n")) {
		line = bytes.TrimSpace(line)
		if len(line) == 0 {
			continue
		}
		var e limaEntry
		if err := json.Unmarshal(line, &e); err != nil || strings.TrimSpace(e.Name) == "" {
			continue
		}
		arch := ""
		switch strings.ToLower(e.Arch) {
		case "x86_64", "amd64":
			arch = "amd64"
		case "aarch64", "arm64":
			arch = "arm64"
		}
		out = append(out, DiscoveredGuest{
			Kind:   KindLima,
			Target: e.Name,
			Label:  e.Name,
			OS:     "linux",
			Arch:   arch,
			State:  normalizeGuestState(e.Status),
		})
	}
	return out, nil
}

// --- OrbStack (macOS) ---

type orbStackDriver struct {
	lookFn func(string) (string, error)
}

func newOrbStackDriver() *orbStackDriver { return &orbStackDriver{lookFn: exec.LookPath} }

func (d *orbStackDriver) Kind() Kind { return KindOrbStack }

func (d *orbStackDriver) resolveBin() (string, error) {
	fn := d.lookFn
	if fn == nil {
		fn = exec.LookPath
	}
	return fn("orb")
}

func (d *orbStackDriver) Available(_ context.Context) bool {
	_, err := d.resolveBin()
	return err == nil
}

func (d *orbStackDriver) List(ctx context.Context) ([]DiscoveredGuest, error) {
	bin, err := d.resolveBin()
	if err != nil {
		return nil, err
	}
	lctx, cancel := context.WithTimeout(ctx, vmListTimeout)
	defer cancel()
	out, err := executil.CommandContext(lctx, bin, "list", "-f", "json").Output()
	if err != nil {
		return nil, err
	}
	return parseOrbList(out)
}

func (d *orbStackDriver) ProbeArch(ctx context.Context, target, user string) (string, string, error) {
	out, err := d.RunCommand(ctx, target, user, []string{"sh", "-c", "uname -s && uname -m"}, nil)
	if err != nil {
		return "", "", err
	}
	return ParseUname(out)
}

func (d *orbStackDriver) InstallBinary(ctx context.Context, target, user string, binReader io.Reader) (string, error) {
	return runShellInstall(ctx, d, target, user, binReader)
}

func (d *orbStackDriver) RunCommand(ctx context.Context, target, user string, argv []string, stdin []byte) (string, error) {
	bin, err := d.resolveBin()
	if err != nil {
		return "", err
	}
	args := []string{"-m", target}
	if strings.TrimSpace(user) != "" {
		args = append(args, "-u", strings.TrimSpace(user))
	}
	args = append(args, argv...)
	return runSimpleCmd(ctx, bin, args, stdin, "orb "+target)
}

func (d *orbStackDriver) AttachCmd(ctx context.Context, entry Entry) (*exec.Cmd, error) {
	bin, err := d.resolveBin()
	if err != nil {
		return nil, err
	}
	exe := entry.Exe
	if exe == "" {
		exe = "syred"
	}
	args := []string{"-m", entry.Target}
	if strings.TrimSpace(entry.User) != "" {
		args = append(args, "-u", strings.TrimSpace(entry.User))
	}
	args = append(args, exe, "attach", entry.WorkerID)
	return executil.CommandContext(ctx, bin, args...), nil
}

type orbEntry struct {
	Name    string `json:"name"`
	State   string `json:"state"`
	Default bool   `json:"default"`
	Image   struct {
		Distro  string `json:"distro"`
		Version string `json:"version"`
		Arch    string `json:"arch"`
	} `json:"image"`
}

func parseOrbList(raw []byte) ([]DiscoveredGuest, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return nil, nil
	}
	var entries []orbEntry
	if err := json.Unmarshal(trimmed, &entries); err != nil {
		return nil, err
	}
	out := make([]DiscoveredGuest, 0, len(entries))
	for _, e := range entries {
		if strings.TrimSpace(e.Name) == "" {
			continue
		}
		out = append(out, DiscoveredGuest{
			Kind:      KindOrbStack,
			Target:    e.Name,
			Label:     e.Name,
			OS:        "linux",
			Arch:      e.Image.Arch,
			State:     normalizeGuestState(e.State),
			IsDefault: e.Default,
		})
	}
	return out, nil
}

// --- Podman Machine ---

type podmanMachineDriver struct {
	lookFn func(string) (string, error)
}

func newPodmanMachineDriver() *podmanMachineDriver {
	return &podmanMachineDriver{lookFn: exec.LookPath}
}

func (d *podmanMachineDriver) Kind() Kind { return KindPodmanMachine }

func (d *podmanMachineDriver) resolveBin() (string, error) {
	fn := d.lookFn
	if fn == nil {
		fn = exec.LookPath
	}
	return fn("podman")
}

func (d *podmanMachineDriver) Available(_ context.Context) bool {
	_, err := d.resolveBin()
	return err == nil
}

func (d *podmanMachineDriver) List(ctx context.Context) ([]DiscoveredGuest, error) {
	bin, err := d.resolveBin()
	if err != nil {
		return nil, err
	}
	lctx, cancel := context.WithTimeout(ctx, vmListTimeout)
	defer cancel()
	out, err := executil.CommandContext(lctx, bin, "machine", "list", "--format", "json").Output()
	if err != nil {
		return nil, err
	}
	return parsePodmanMachineList(out)
}

func (d *podmanMachineDriver) ProbeArch(ctx context.Context, target, user string) (string, string, error) {
	out, err := d.RunCommand(ctx, target, user, []string{"sh", "-c", "uname -s && uname -m"}, nil)
	if err != nil {
		return "", "", err
	}
	return ParseUname(out)
}

func (d *podmanMachineDriver) InstallBinary(ctx context.Context, target, user string, binReader io.Reader) (string, error) {
	return runShellInstall(ctx, d, target, user, binReader)
}

func (d *podmanMachineDriver) RunCommand(ctx context.Context, target, _ string, argv []string, stdin []byte) (string, error) {
	bin, err := d.resolveBin()
	if err != nil {
		return "", err
	}
	args := append([]string{"machine", "ssh", target}, argv...)
	return runSimpleCmd(ctx, bin, args, stdin, "podman machine "+target)
}

func (d *podmanMachineDriver) AttachCmd(ctx context.Context, entry Entry) (*exec.Cmd, error) {
	bin, err := d.resolveBin()
	if err != nil {
		return nil, err
	}
	exe := entry.Exe
	if exe == "" {
		exe = "syred"
	}
	return executil.CommandContext(ctx, bin, "machine", "ssh", entry.Target, exe, "attach", entry.WorkerID), nil
}

type podmanMachineEntry struct {
	Name    string `json:"Name"`
	Default bool   `json:"Default"`
	Running bool   `json:"Running"`
}

func parsePodmanMachineList(raw []byte) ([]DiscoveredGuest, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return nil, nil
	}
	var entries []podmanMachineEntry
	if err := json.Unmarshal(trimmed, &entries); err != nil {
		return nil, err
	}
	out := make([]DiscoveredGuest, 0, len(entries))
	for _, e := range entries {
		name := strings.TrimSuffix(strings.TrimSpace(e.Name), "*")
		if name == "" {
			continue
		}
		state := "stopped"
		if e.Running {
			state = "running"
		}
		out = append(out, DiscoveredGuest{
			Kind:      KindPodmanMachine,
			Target:    name,
			Label:     name,
			OS:        "linux",
			State:     state,
			IsDefault: e.Default,
		})
	}
	return out, nil
}

// --- shared helpers ---

func runSimpleCmd(ctx context.Context, bin string, args []string, stdin []byte, label string) (string, error) {
	cmd := executil.CommandContext(ctx, bin, args...)
	if len(stdin) > 0 {
		cmd.Stdin = bytes.NewReader(stdin)
	}
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		msg := strings.TrimSpace(stderr.String())
		if msg == "" {
			msg = strings.TrimSpace(stdout.String())
		}
		if msg == "" {
			msg = err.Error()
		}
		return stdout.String(), fmt.Errorf("%s: %s", label, msg)
	}
	return stdout.String(), nil
}

func runShellInstall(ctx context.Context, drv Driver, target, user string, binReader io.Reader) (string, error) {
	data, err := io.ReadAll(binReader)
	if err != nil {
		return "", err
	}
	out, err := drv.RunCommand(ctx, target, user, []string{"sh", "-c", installBinaryShellScript}, data)
	if err != nil {
		return "", err
	}
	exe := strings.TrimSpace(out)
	if exe == "" {
		return "", fmt.Errorf("install syred in %s %q: empty destination path", drv.Kind(), target)
	}
	return exe, nil
}
