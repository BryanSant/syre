//go:build windows

package guest

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sort"
	"strings"

	"github.com/BryanSant/syre/internal/executil"
	"github.com/BryanSant/syre/internal/protocol"
	"golang.org/x/sys/windows/registry"
)

const wslLxssKey = `Software\Microsoft\Windows\CurrentVersion\Lxss`

func platformDrivers() []Driver {
	return []Driver{
		&WSLDriver{},
		newPodmanMachineDriver(),
		newDockerDriver(),
		newPodmanDriver(),
	}
}

// DefaultWSLDistro returns the current Windows user's default WSL distribution name
// directly from HKCU\...\Lxss (< 1 ms, no subprocess, never wakes WSL).
func DefaultWSLDistro() (string, bool) {
	def, _, ok := readWSLLxssRegistry()
	return def, ok && def != ""
}

// wslRegDistro is one installed WSL distribution read from HKCU\...\Lxss.
type wslRegDistro struct {
	GUID      string
	Name      string
	Version   uint64
	IsDefault bool
}

// readWSLLxssRegistry reads installed WSL distros from the current user's Registry hive.
// Package variable allows unit tests to stub Registry access.
var readWSLLxssRegistry = readWSLLxssRegistryLive

func readWSLLxssRegistryLive() (defaultDistro string, distros []wslRegDistro, ok bool) {
	k, err := registry.OpenKey(registry.CURRENT_USER, wslLxssKey, registry.ENUMERATE_SUB_KEYS|registry.QUERY_VALUE)
	if err != nil {
		return "", nil, false
	}
	defer k.Close()

	defGUID, _, _ := k.GetStringValue("DefaultDistribution")
	subkeys, err := k.ReadSubKeyNames(-1)
	if err != nil {
		return "", nil, false
	}
	for _, guid := range subkeys {
		sk, err := registry.OpenKey(k, guid, registry.QUERY_VALUE)
		if err != nil {
			continue
		}
		name, _, nerr := sk.GetStringValue("DistributionName")
		ver, _, _ := sk.GetIntegerValue("Version")
		state, _, serr := sk.GetIntegerValue("State")
		sk.Close()
		if nerr != nil || isInternalWSLDistro(name) {
			continue
		}
		// State 1 = installed; skip distros mid-install/uninstall when State is present and != 1.
		if serr == nil && state != 1 {
			continue
		}
		isDef := defGUID != "" && strings.EqualFold(guid, defGUID)
		if isDef {
			defaultDistro = name
		}
		distros = append(distros, wslRegDistro{
			GUID:      guid,
			Name:      name,
			Version:   ver,
			IsDefault: isDef,
		})
	}
	sort.Slice(distros, func(i, j int) bool {
		if distros[i].IsDefault != distros[j].IsDefault {
			return distros[i].IsDefault
		}
		return strings.ToLower(distros[i].Name) < strings.ToLower(distros[j].Name)
	})
	if defaultDistro == "" && len(distros) > 0 {
		distros[0].IsDefault = true
		defaultDistro = distros[0].Name
	}
	return defaultDistro, distros, len(distros) > 0
}

// WSLDriver manages WSL distributions on Windows.
type WSLDriver struct {
	// WSLBin overrides the wsl.exe path (tests).
	WSLBin string
}

func (d *WSLDriver) Kind() Kind { return KindWSL }

func (d *WSLDriver) wslPath() (string, error) {
	if d.WSLBin != "" {
		return d.WSLBin, nil
	}
	if p, err := exec.LookPath("wsl.exe"); err == nil {
		return p, nil
	}
	if root := os.Getenv("SystemRoot"); root != "" {
		cand := filepath.Join(root, "System32", "wsl.exe")
		if _, err := os.Stat(cand); err == nil {
			return cand, nil
		}
	}
	return "", errors.New("wsl.exe not found")
}

func (d *WSLDriver) Available(_ context.Context) bool {
	if _, err := d.wslPath(); err != nil {
		return false
	}
	_, distros, ok := readWSLLxssRegistry()
	return ok && len(distros) > 0
}

func (d *WSLDriver) List(_ context.Context) ([]DiscoveredGuest, error) {
	_, distros, ok := readWSLLxssRegistry()
	if !ok {
		return nil, nil
	}
	out := make([]DiscoveredGuest, 0, len(distros))
	for _, dist := range distros {
		out = append(out, DiscoveredGuest{
			Kind:      KindWSL,
			Target:    dist.Name,
			Label:     dist.Name,
			OS:        "linux",
			Arch:      runtime.GOARCH,
			State:     protocol.GuestStateUnknown,
			IsDefault: dist.IsDefault,
		})
	}
	return out, nil
}

func (d *WSLDriver) wslBaseArgs(target, user string) []string {
	args := []string{"-d", target}
	if strings.TrimSpace(user) != "" {
		args = append(args, "-u", strings.TrimSpace(user))
	}
	return args
}

func withWSLUTF8(env []string) []string {
	out := make([]string, 0, len(env)+1)
	for _, kv := range env {
		if strings.HasPrefix(strings.ToUpper(kv), "WSL_UTF8=") {
			continue
		}
		out = append(out, kv)
	}
	return append(out, "WSL_UTF8=1")
}

func (d *WSLDriver) ProbeArch(ctx context.Context, target, user string) (string, string, error) {
	out, err := d.RunCommand(ctx, target, user, []string{"sh", "-c", "uname -s && uname -m"}, nil)
	if err != nil {
		return "", "", err
	}
	return ParseUname(out)
}

func (d *WSLDriver) InstallBinary(ctx context.Context, target, user string, bin io.Reader) (string, error) {
	wsl, err := d.wslPath()
	if err != nil {
		return "", err
	}
	args := append(d.wslBaseArgs(target, user), "--", "sh", "-c", installBinaryShellScript)
	cmd := executil.CommandContext(ctx, wsl, args...)
	cmd.Env = withWSLUTF8(os.Environ())
	cmd.Stdin = bin
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		msg := strings.TrimSpace(stderr.String())
		if msg == "" {
			msg = err.Error()
		}
		return "", fmt.Errorf("install syred in WSL %q: %s", target, msg)
	}
	exe := strings.TrimSpace(stdout.String())
	if exe == "" {
		return "", fmt.Errorf("install syred in WSL %q: empty destination path", target)
	}
	return exe, nil
}

func (d *WSLDriver) RunCommand(ctx context.Context, target, user string, argv []string, stdin []byte) (string, error) {
	wsl, err := d.wslPath()
	if err != nil {
		return "", err
	}
	args := append(d.wslBaseArgs(target, user), "--")
	args = append(args, argv...)
	cmd := executil.CommandContext(ctx, wsl, args...)
	cmd.Env = withWSLUTF8(os.Environ())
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
		return stdout.String(), fmt.Errorf("wsl %s: %s", target, msg)
	}
	return stdout.String(), nil
}

func (d *WSLDriver) AttachCmd(ctx context.Context, entry Entry) (*exec.Cmd, error) {
	wsl, err := d.wslPath()
	if err != nil {
		return nil, err
	}
	exe := strings.TrimSpace(entry.Exe)
	if exe == "" {
		exe = "syred"
	}
	args := append(d.wslBaseArgs(entry.Target, entry.User), "--", exe, "attach", entry.WorkerID)
	cmd := executil.CommandContext(ctx, wsl, args...)
	cmd.Env = withWSLUTF8(os.Environ())
	return cmd, nil
}
