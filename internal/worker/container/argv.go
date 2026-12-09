// Package container runs a managed session's agent inside a container for the
// hermetic_container guardrail mode (SYR-4HJ5Q, docs/design/guardrails.md).
//
// The image is the project's (an image reference, or a Containerfile in the repo that
// syred builds); the agent CLI and its login directory come from the host, bind-mounted
// at the same paths, so no image has to install an agent. The checkout is mounted at
// its own path, so paths in prompts, transcripts and diffs mean the same thing inside
// and out. Linux only: rootless Podman first, then Docker.
//
// Limits follow the guardrails philosophy: a soft memory reservation, never a hard
// memory cap that would SIGKILL a bursty build; swap capped; CPU shares below the
// default. The host watchdog sheds the container as one session (internal/worker/guard).
package container

import (
	"encoding/csv"
	"fmt"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
)

// Mount is one bind mount, at the same path inside the container unless Target is set.
type Mount struct {
	Source   string
	Target   string
	ReadOnly bool
}

func (m Mount) target() string {
	if m.Target != "" {
		return m.Target
	}
	return m.Source
}

// Limits are the container's resource flags.
type Limits struct {
	// MemoryReservation is the soft floor (cgroup memory.low): reclaimed last, never a
	// cap.
	MemoryReservation uint64
	// Memory is required by the runtimes to cap swap; it is set to the host's RAM, so it
	// never binds before the host itself is out of memory.
	Memory uint64
	// MemorySwap is memory plus swap (the runtimes' convention): Memory + swap cap.
	MemorySwap uint64
	// CPUShares weighs the container against other work (1024 is the default).
	CPUShares int
}

const (
	mib = uint64(1) << 20
	gib = uint64(1) << 30

	reservationFloor = 256 * mib
	reservationCap   = 2 * gib
	// cpuShares is half the default weight: agent work yields to the person's own.
	cpuShares = 512
)

// SwapCap is how much swap a container may use: min(25% RAM, 2 GiB), the same budget
// the Linux worker slice's MemorySwapMax sets.
func SwapCap(totalRAM uint64) uint64 { return min(totalRAM/4, 2*gib) }

// DefaultLimits are the soft limits for a host with totalRAM: a reservation of 1/16 of
// RAM (256 MiB to 2 GiB), memory at the host's RAM, swap capped, half CPU shares.
func DefaultLimits(totalRAM uint64) Limits {
	l := Limits{CPUShares: cpuShares}
	if totalRAM == 0 {
		return l
	}
	l.MemoryReservation = min(max(totalRAM/16, reservationFloor), reservationCap, totalRAM/2)
	l.Memory = totalRAM
	l.MemorySwap = totalRAM + SwapCap(totalRAM)
	return l
}

// RunOptions is one `run` of an agent in a container.
type RunOptions struct {
	Runtime  string // "podman" or "docker"
	Rootless bool
	Image    string
	Name     string
	Labels   map[string]string
	Workdir  string
	Mounts   []Mount
	// EnvKeys are passed by name (--env KEY): the runtime copies each value from its own
	// environment, so tokens never appear on a command line.
	EnvKeys []string
	// TTY allocates a terminal (agent tasks run in a PTY); chats use stdin/stdout only.
	TTY      bool
	UID, GID int
	Limits   Limits
	Binary   string
	Args     []string
}

// RunArgs is the runtime argv (after the runtime's own binary) for o.
func RunArgs(o RunOptions) []string {
	args := []string{"run", "--rm", "--interactive"}
	if o.TTY {
		args = append(args, "--tty")
	}
	args = append(args,
		"--name", o.Name,
		"--init",
		// The host network: Syre's hooks, MCP relay and the agent's own API traffic reach
		// the same endpoints as on the host. Isolation here is the toolchain and the
		// filesystem, not the network.
		"--network", "host",
		// Bind mounts of the home directory must not be relabelled (SELinux): a :Z would
		// lock the host's own agent out of its login directory.
		"--security-opt", "label=disable",
		"--log-driver", "none",
	)
	switch {
	case o.Runtime == "podman" && o.Rootless:
		args = append(args, "--userns", "keep-id") // the host user, its uid and home
	case o.Runtime == "docker" && o.Rootless:
		// Rootless Docker maps the container's root to the host user.
	default:
		args = append(args, "--user", fmt.Sprintf("%d:%d", o.UID, o.GID))
	}
	if l := o.Limits; l.MemoryReservation > 0 {
		args = append(args, "--memory-reservation", strconv.FormatUint(l.MemoryReservation, 10))
	}
	if l := o.Limits; l.Memory > 0 && l.MemorySwap >= l.Memory {
		args = append(args,
			"--memory", strconv.FormatUint(l.Memory, 10),
			"--memory-swap", strconv.FormatUint(l.MemorySwap, 10))
	}
	if o.Limits.CPUShares > 0 {
		args = append(args, "--cpu-shares", strconv.Itoa(o.Limits.CPUShares))
	}
	keys := slices.Sorted(func(yield func(string) bool) {
		for k := range o.Labels {
			if !yield(k) {
				return
			}
		}
	})
	for _, k := range keys {
		args = append(args, "--label", k+"="+o.Labels[k])
	}
	for _, m := range o.Mounts {
		fields := []string{"type=bind", "source=" + m.Source, "target=" + m.target()}
		if m.ReadOnly {
			fields = append(fields, "readonly")
		}
		args = append(args, "--mount", csvLine(fields))
	}
	for _, k := range o.EnvKeys {
		args = append(args, "--env", k)
	}
	if o.Workdir != "" {
		args = append(args, "--workdir", o.Workdir)
	}
	args = append(args, "--entrypoint", "", o.Image, o.Binary)
	return append(args, o.Args...)
}

// csvLine joins a --mount value's fields as Docker and Podman read it, a CSV record: a
// field holding a comma or a quote (a path with a comma in it) is quoted.
func csvLine(fields []string) string {
	var b strings.Builder
	w := csv.NewWriter(&b)
	_ = w.Write(fields) // a strings.Builder does not fail
	w.Flush()
	return strings.TrimSuffix(b.String(), "\n")
}

// BuildArgs is the runtime argv that builds containerfile (in contextDir) as tag.
func BuildArgs(tag, containerfile, contextDir string) []string {
	return []string{"build", "--tag", tag, "--file", containerfile, "--label", LabelManaged + "=1", contextDir}
}

// Labels on every container and built image.
const (
	LabelManaged = "io.syre.managed"
	LabelOwner   = "io.syre.owner"
	LabelKind    = "io.syre.kind"
)

// Name is the container name for a session: syre-<kind>-<owner>-<suffix>, with the
// owner reduced to the characters runtimes allow.
func Name(kind, owner, suffix string) string {
	clean := func(s string) string {
		s = strings.Map(func(r rune) rune {
			if r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '-' || r == '_' || r == '.' {
				return r
			}
			return '-'
		}, s)
		return strings.Trim(s, "-.")
	}
	k, o := clean(kind), clean(owner)
	if k == "" {
		k = "session"
	}
	if len(o) > 40 {
		o = o[:40]
	}
	if o == "" {
		return fmt.Sprintf("syre-%s-%s", k, suffix)
	}
	return fmt.Sprintf("syre-%s-%s-%s", k, o, suffix)
}

// systemDirs hold binaries every image has its own copy of (sh for the mock driver,
// git): the image's is used, by name, rather than the host's mounted in.
var systemDirs = []string{"/bin", "/sbin", "/usr/bin", "/usr/sbin"}

func isSystemBinary(path string) bool {
	return slices.Contains(systemDirs, filepath.Dir(path))
}
