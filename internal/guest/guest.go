package guest

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os/exec"
	"strings"
	"time"

	"github.com/BryanSant/syre/internal/protocol"
)

// Kind identifies a host-managed guest runtime.
type Kind string

const (
	KindWSL            Kind = "wsl"
	KindDocker         Kind = "docker"
	KindPodman         Kind = "podman"
	KindAppleContainer Kind = "apple-container"
	KindLima           Kind = "lima"
	KindOrbStack       Kind = "orbstack"
	KindPodmanMachine  Kind = "podman-machine"
)

// ValidKind reports whether k is a supported guest runtime kind.
func ValidKind(k Kind) bool {
	switch k {
	case KindWSL, KindDocker, KindPodman, KindAppleContainer, KindLima, KindOrbStack, KindPodmanMachine:
		return true
	}
	return false
}

// IsContainerKind reports whether k represents raw application containers (Docker/Podman)
// rather than full Linux distros or VMs. UIs group raw containers separately so large
// Compose stacks do not crowd out WSL/VM targets.
func IsContainerKind(k Kind) bool {
	return k == KindDocker || k == KindPodman
}

// DiscoveredGuest is one guest instance found on a host.
type DiscoveredGuest struct {
	Kind           Kind                `json:"kind"`
	Target         string              `json:"target"`
	Label          string              `json:"label"`
	OS             string              `json:"os"`
	Arch           string              `json:"arch,omitempty"`
	State          protocol.GuestState `json:"state"`
	IsDefault      bool                `json:"is_default,omitzero"`
	IsDevContainer bool                `json:"is_dev_container,omitzero"`
	WorkerID       string              `json:"worker_id,omitempty"`
}

// Entry is one registered guest in the host's guests.json.
type Entry struct {
	WorkerID string `json:"worker_id"`
	Kind     Kind   `json:"kind"`
	Target   string `json:"target"`
	User     string `json:"user,omitempty"`
	Exe      string `json:"exe"`
	Name     string `json:"name,omitempty"`
	// HostGroup, Sandbox and EnableMock are what the guest's syred was bootstrapped
	// with; StartGuest starts it with them again.
	HostGroup  string    `json:"host_group,omitempty"`
	Sandbox    bool      `json:"sandbox,omitzero"`
	EnableMock bool      `json:"enable_mock_driver,omitzero"`
	AddedAt    time.Time `json:"added_at,omitzero"`
}

// Driver abstracts a host-to-guest runtime (WSL, Docker, Podman, Apple container, Lima, OrbStack).
type Driver interface {
	Kind() Kind
	// Available is a cheap, non-waking check (LookPath, registry key, or socket stat).
	Available(ctx context.Context) bool
	// List enumerates guests without starting stopped VMs or daemons.
	List(ctx context.Context) ([]DiscoveredGuest, error)
	// ProbeArch returns the guest's GOOS/GOARCH (may start a stopped guest at bootstrap time).
	ProbeArch(ctx context.Context, target, user string) (goos, goarch string, err error)
	// InstallBinary streams the syred binary into the guest and returns its guest path.
	InstallBinary(ctx context.Context, target, user string, bin io.Reader) (exe string, err error)
	// RunCommand executes a short command inside the guest (syred id, install-hooks, install).
	RunCommand(ctx context.Context, target, user string, argv []string, stdin []byte) (stdout string, err error)
	// AttachCmd prepares the exec.Cmd that runs `<exe> attach <workerID>` inside the guest.
	AttachCmd(ctx context.Context, entry Entry) (*exec.Cmd, error)
}

// ErrUnknownDriver is returned when no driver is registered for a guest kind.
var ErrUnknownDriver = errors.New("unknown guest driver")

// DefaultDrivers returns all guest drivers compiled for this platform.
func DefaultDrivers() []Driver {
	return platformDrivers()
}

// DriverFor returns the driver matching kind, or nil if unsupported on this platform.
func DriverFor(kind Kind) Driver {
	for _, d := range DefaultDrivers() {
		if d.Kind() == kind {
			return d
		}
	}
	return nil
}

// AvailableRuntimes returns the kinds of guest runtimes cheaply detected on this host.
func AvailableRuntimes(ctx context.Context) []Kind {
	var out []Kind
	for _, d := range DefaultDrivers() {
		if d.Available(ctx) {
			out = append(out, d.Kind())
		}
	}
	return out
}

// ListAll enumerates guests across all available drivers, annotating any guest already
// registered in stateDir's guests.json with its WorkerID.
func ListAll(ctx context.Context, stateDir string) []DiscoveredGuest {
	reg, _ := LoadRegistry(stateDir)
	var out []DiscoveredGuest
	for _, d := range DefaultDrivers() {
		if !d.Available(ctx) {
			continue
		}
		lctx, cancel := context.WithTimeout(ctx, 3*time.Second)
		guests, err := d.List(lctx)
		cancel()
		if err != nil {
			continue
		}
		for i := range guests {
			if reg != nil {
				if e, ok := reg.FindByTarget(guests[i].Kind, guests[i].Target); ok {
					guests[i].WorkerID = e.WorkerID
				}
			}
			out = append(out, guests[i])
		}
	}
	return out
}

// ExecAttach runs driver.AttachCmd for entry, wiring in/out/errOut directly to the child process.
func ExecAttach(ctx context.Context, driver Driver, entry Entry, in io.Reader, out, errOut io.Writer) error {
	if driver == nil {
		return fmt.Errorf("%w: %s", ErrUnknownDriver, entry.Kind)
	}
	cmd, err := driver.AttachCmd(ctx, entry)
	if err != nil {
		return err
	}
	cmd.Stdin = in
	cmd.Stdout = out
	cmd.Stderr = errOut
	return cmd.Run()
}

// installBinaryShellScript installs a syred binary from stdin into $HOME/.local/bin/syred
// atomically and prints the resolved destination path on stdout.
const installBinaryShellScript = `umask 077 && mkdir -p "$HOME/.local/bin" && cat > "$HOME/.local/bin/syred.tmp" && chmod 755 "$HOME/.local/bin/syred.tmp" && mv -f "$HOME/.local/bin/syred.tmp" "$HOME/.local/bin/syred" && printf '%s\n' "$HOME/.local/bin/syred"`

// ParseUname parses the output of `uname -s && uname -m` into Go GOOS/GOARCH values.
func ParseUname(out string) (goos, goarch string, err error) {
	var lines []string
	for _, line := range strings.Split(strings.ReplaceAll(out, "\r", ""), "\n") {
		if s := strings.TrimSpace(line); s != "" {
			lines = append(lines, s)
		}
	}
	if len(lines) < 2 {
		return "", "", fmt.Errorf("unexpected uname output: %q", strings.TrimSpace(out))
	}
	switch strings.ToLower(lines[0]) {
	case "linux":
		goos = "linux"
	case "darwin":
		goos = "darwin"
	default:
		return "", "", fmt.Errorf("unsupported guest OS %q", lines[0])
	}
	switch strings.ToLower(lines[1]) {
	case "x86_64", "amd64":
		goarch = "amd64"
	case "aarch64", "arm64":
		goarch = "arm64"
	default:
		return "", "", fmt.Errorf("unsupported guest architecture %q", lines[1])
	}
	return goos, goarch, nil
}

// ShQuote single-quotes s for a POSIX shell.
func ShQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}
