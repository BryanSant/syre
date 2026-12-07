package guest

import (
	"bytes"
	"context"
	"encoding/json/v2"
	"fmt"
	"io"
	"os/exec"
	"strings"
	"time"

	"github.com/BryanSant/syre/internal/executil"
	"github.com/BryanSant/syre/internal/protocol"
)

const containerListTimeout = 2 * time.Second

// cliContainerDriver implements Driver for Docker, Podman, and Apple container CLIs.
type cliContainerDriver struct {
	kind   Kind
	bin    string
	lookFn func(string) (string, error)
}

func newDockerDriver() *cliContainerDriver {
	return &cliContainerDriver{kind: KindDocker, bin: "docker", lookFn: exec.LookPath}
}

func newPodmanDriver() *cliContainerDriver {
	return &cliContainerDriver{kind: KindPodman, bin: "podman", lookFn: exec.LookPath}
}

func (d *cliContainerDriver) Kind() Kind { return d.kind }

func (d *cliContainerDriver) resolveBin() (string, error) {
	fn := d.lookFn
	if fn == nil {
		fn = exec.LookPath
	}
	return fn(d.bin)
}

func (d *cliContainerDriver) Available(_ context.Context) bool {
	_, err := d.resolveBin()
	return err == nil
}

func (d *cliContainerDriver) List(ctx context.Context) ([]DiscoveredGuest, error) {
	bin, err := d.resolveBin()
	if err != nil {
		return nil, err
	}
	lctx, cancel := context.WithTimeout(ctx, containerListTimeout)
	defer cancel()
	var args []string
	if d.kind == KindAppleContainer {
		args = []string{"ls", "--all", "--format", "json"}
	} else {
		args = []string{"ps", "-a", "--format", "json"}
	}
	out, err := executil.Probe(lctx, containerListTimeout, bin, args...)
	if err != nil {
		return nil, err
	}
	switch d.kind {
	case KindAppleContainer:
		return parseAppleContainerList(out)
	case KindPodman:
		return parsePodmanPS(out)
	case KindDocker: // docker ps, below
	case KindWSL, KindLima, KindOrbStack, KindPodmanMachine: // not CLI container drivers
	}
	return parseDockerPS(out)
}

func (d *cliContainerDriver) execBaseArgs(target, user string) []string {
	args := []string{"exec", "-i"}
	if strings.TrimSpace(user) != "" {
		args = append(args, "-u", strings.TrimSpace(user))
	}
	return append(args, target)
}

func (d *cliContainerDriver) ProbeArch(ctx context.Context, target, user string) (string, string, error) {
	out, err := d.RunCommand(ctx, target, user, []string{"sh", "-c", "uname -s && uname -m"}, nil)
	if err != nil {
		return "", "", err
	}
	return ParseUname(out)
}

func (d *cliContainerDriver) InstallBinary(ctx context.Context, target, user string, binReader io.Reader) (string, error) {
	bin, err := d.resolveBin()
	if err != nil {
		return "", err
	}
	args := append(d.execBaseArgs(target, user), "sh", "-c", installBinaryShellScript)
	cmd := executil.CommandContext(ctx, bin, args...)
	cmd.Stdin = binReader
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		msg := strings.TrimSpace(stderr.String())
		if msg == "" {
			msg = err.Error()
		}
		return "", fmt.Errorf("install syred in %s %q: %s", d.kind, target, msg)
	}
	exe := strings.TrimSpace(stdout.String())
	if exe == "" {
		return "", fmt.Errorf("install syred in %s %q: empty destination path", d.kind, target)
	}
	return exe, nil
}

func (d *cliContainerDriver) RunCommand(ctx context.Context, target, user string, argv []string, stdin []byte) (string, error) {
	bin, err := d.resolveBin()
	if err != nil {
		return "", err
	}
	args := append(d.execBaseArgs(target, user), argv...)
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
		return stdout.String(), fmt.Errorf("%s %s: %s", d.kind, target, msg)
	}
	return stdout.String(), nil
}

func (d *cliContainerDriver) AttachCmd(ctx context.Context, entry Entry) (*exec.Cmd, error) {
	bin, err := d.resolveBin()
	if err != nil {
		return nil, err
	}
	exe := strings.TrimSpace(entry.Exe)
	if exe == "" {
		exe = "syred"
	}
	args := append(d.execBaseArgs(entry.Target, entry.User), exe, "attach", entry.WorkerID)
	return executil.CommandContext(ctx, bin, args...), nil
}

// --- JSON parsers ---

type dockerPSEntry struct {
	ID     string `json:"ID"`
	Names  string `json:"Names"`
	Image  string `json:"Image"`
	State  string `json:"State"`
	Labels string `json:"Labels"`
}

// parseDockerPS parses NDJSON (one JSON object per line) or a JSON array from `docker ps -a --format json`.
func parseDockerPS(raw []byte) ([]DiscoveredGuest, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return nil, nil
	}
	var entries []dockerPSEntry
	if trimmed[0] == '[' {
		if err := json.Unmarshal(trimmed, &entries); err != nil {
			return nil, err
		}
	} else {
		for _, line := range bytes.Split(trimmed, []byte("\n")) {
			line = bytes.TrimSpace(line)
			if len(line) == 0 {
				continue
			}
			var e dockerPSEntry
			if err := json.Unmarshal(line, &e); err == nil {
				entries = append(entries, e)
			}
		}
	}
	out := make([]DiscoveredGuest, 0, len(entries))
	for _, e := range entries {
		name := strings.TrimPrefix(strings.TrimSpace(e.Names), "/")
		if name == "" {
			name = strings.TrimSpace(e.ID)
		}
		if name == "" {
			continue
		}
		label := name
		if e.Image != "" {
			label = fmt.Sprintf("%s (%s)", name, e.Image)
		}
		out = append(out, DiscoveredGuest{
			Kind:           KindDocker,
			Target:         name,
			Label:          label,
			OS:             "linux",
			State:          normalizeGuestState(e.State),
			IsDevContainer: strings.Contains(strings.ToLower(e.Labels), "devcontainer."),
		})
	}
	return out, nil
}

type podmanPSEntry struct {
	ID     string            `json:"Id"`
	Names  []string          `json:"Names"`
	Image  string            `json:"Image"`
	State  string            `json:"State"`
	Labels map[string]string `json:"Labels"`
}

func parsePodmanPS(raw []byte) ([]DiscoveredGuest, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return nil, nil
	}
	var entries []podmanPSEntry
	if err := json.Unmarshal(trimmed, &entries); err != nil {
		return nil, err
	}
	out := make([]DiscoveredGuest, 0, len(entries))
	for _, e := range entries {
		name := ""
		if len(e.Names) > 0 {
			name = strings.TrimSpace(e.Names[0])
		}
		if name == "" {
			name = strings.TrimSpace(e.ID)
		}
		if name == "" {
			continue
		}
		isDev := false
		for k := range e.Labels {
			if strings.HasPrefix(strings.ToLower(k), "devcontainer.") {
				isDev = true
				break
			}
		}
		label := name
		if e.Image != "" {
			label = fmt.Sprintf("%s (%s)", name, e.Image)
		}
		out = append(out, DiscoveredGuest{
			Kind:           KindPodman,
			Target:         name,
			Label:          label,
			OS:             "linux",
			State:          normalizeGuestState(e.State),
			IsDevContainer: isDev,
		})
	}
	return out, nil
}

type appleContainerEntry struct {
	Configuration struct {
		ID    string `json:"id"`
		Image struct {
			Reference string `json:"reference"`
		} `json:"image"`
	} `json:"configuration"`
	ID     string `json:"id"`
	Status string `json:"status"`
	State  string `json:"state"`
}

func parseAppleContainerList(raw []byte) ([]DiscoveredGuest, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return nil, nil
	}
	var entries []appleContainerEntry
	if err := json.Unmarshal(trimmed, &entries); err != nil {
		return nil, err
	}
	out := make([]DiscoveredGuest, 0, len(entries))
	for _, e := range entries {
		id := strings.TrimSpace(e.Configuration.ID)
		if id == "" {
			id = strings.TrimSpace(e.ID)
		}
		if id == "" {
			continue
		}
		state := e.Status
		if state == "" {
			state = e.State
		}
		label := id
		if ref := strings.TrimSpace(e.Configuration.Image.Reference); ref != "" {
			label = fmt.Sprintf("%s (%s)", id, ref)
		}
		out = append(out, DiscoveredGuest{
			Kind:   KindAppleContainer,
			Target: id,
			Label:  label,
			OS:     "linux",
			State:  normalizeGuestState(state),
		})
	}
	return out, nil
}

func normalizeGuestState(s string) protocol.GuestState {
	low := strings.ToLower(strings.TrimSpace(s))
	switch {
	case strings.Contains(low, "run") || low == "up":
		return protocol.GuestRunning
	case low == "" || low == "unknown":
		return protocol.GuestStateUnknown
	default:
		return protocol.GuestStopped
	}
}
