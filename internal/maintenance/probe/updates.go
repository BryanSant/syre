package probe

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"runtime"
	"strconv"
	"strings"

	"github.com/BryanSant/syre/internal/executil"
	"github.com/BryanSant/syre/internal/protocol"
)

// Commands runs the read-only commands an updates check needs (tests use a fake).
type Commands interface {
	// LookPath finds an executable (a name on PATH, or an absolute path).
	LookPath(file string) (string, error)
	// Output runs a command to its end and returns what it wrote. A command that ran and
	// exited non-zero returns its output and an *exec.ExitError.
	Output(ctx context.Context, name string, args ...string) (stdout, stderr []byte, err error)
}

// System runs commands on this machine, in the C locale (their output is parsed).
type System struct{}

func (System) LookPath(file string) (string, error) { return exec.LookPath(file) }

func (System) Output(ctx context.Context, name string, args ...string) ([]byte, []byte, error) {
	cmd := executil.CommandContext(ctx, name, args...)
	cmd.Env = append(os.Environ(), "LC_ALL=C", "LANG=C")
	var out, errb bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errb
	err := cmd.Run()
	return out.Bytes(), errb.Bytes(), err
}

// AptCheck is update-notifier's counter on Ubuntu (and Debian with update-notifier-common):
// it prints "<updates>;<security updates>" on stderr.
const AptCheck = "/usr/lib/update-notifier/apt-check"

// ErrNoPackageManager: neither apt nor dnf is on the machine.
var ErrNoPackageManager = errors.New("no apt or dnf on this machine: pending security updates are read on Debian, Ubuntu, Fedora and RHEL")

// Updates counts the security updates this machine's package manager has pending, from
// what it last fetched (apt's lists, dnf's metadata cache): it never refreshes them, so it
// needs no root and no network. In order: apt-check (Ubuntu), a simulated `apt-get
// upgrade` (Debian), `dnf updateinfo --security` from the cache (Fedora, RHEL).
func Updates(ctx context.Context, c Commands) (protocol.UpdatesMeasure, error) {
	if runtime.GOOS != "linux" {
		return protocol.UpdatesMeasure{}, fmt.Errorf("pending security updates are read on Linux machines only; this machine runs %s", runtime.GOOS)
	}
	return updates(ctx, c)
}

func updates(ctx context.Context, c Commands) (protocol.UpdatesMeasure, error) {
	if p, err := c.LookPath(AptCheck); err == nil {
		_, stderr, err := c.Output(ctx, p)
		if err == nil {
			total, sec, perr := ParseAptCheck(stderr)
			if perr == nil {
				return protocol.UpdatesMeasure{Security: sec, Total: total, Source: "apt-check"}, nil
			}
		}
		// apt-check failed (a broken python, a held lock): apt-get says the same.
	}
	if p, err := c.LookPath("apt-get"); err == nil {
		out, stderr, err := c.Output(ctx, p, "-s", "-q", "upgrade")
		if err != nil {
			return protocol.UpdatesMeasure{}, fmt.Errorf("apt-get -s upgrade: %w: %s", err, firstLine(stderr))
		}
		total, sec := ParseAptSimulate(out)
		return protocol.UpdatesMeasure{Security: sec, Total: total, Source: "apt-get"}, nil
	}
	if p, err := c.LookPath("dnf"); err == nil {
		out, stderr, err := c.Output(ctx, p, "-q", "-C", "updateinfo", "list", "--security")
		if err != nil {
			return protocol.UpdatesMeasure{}, fmt.Errorf("dnf -C updateinfo list --security (from the metadata cache; `dnf makecache` fills it): %w: %s", err, firstLine(stderr))
		}
		return protocol.UpdatesMeasure{Security: ParseDNFSecurity(out), Source: "dnf"}, nil
	}
	return protocol.UpdatesMeasure{}, ErrNoPackageManager
}

// ParseAptCheck reads apt-check's "<updates>;<security updates>".
func ParseAptCheck(out []byte) (total, security int, err error) {
	s := strings.TrimSpace(string(out))
	if i := strings.LastIndexByte(s, '\n'); i >= 0 {
		s = strings.TrimSpace(s[i+1:]) // warnings come first
	}
	a, b, ok := strings.Cut(s, ";")
	if !ok {
		return 0, 0, fmt.Errorf("apt-check printed %q, not <updates>;<security updates>", s)
	}
	if total, err = strconv.Atoi(a); err != nil {
		return 0, 0, fmt.Errorf("apt-check printed %q: %w", s, err)
	}
	if security, err = strconv.Atoi(b); err != nil {
		return 0, 0, fmt.Errorf("apt-check printed %q: %w", s, err)
	}
	return total, security, nil
}

// ParseAptSimulate counts what a simulated `apt-get upgrade` would install ("Inst" lines)
// and how many of those come from a security archive (an origin like
// "Ubuntu:24.04/noble-security" or "Debian-Security:12/stable-security").
func ParseAptSimulate(out []byte) (total, security int) {
	for line := range strings.Lines(string(out)) {
		if !strings.HasPrefix(line, "Inst ") {
			continue
		}
		total++
		if strings.Contains(strings.ToLower(line), "security") {
			security++
		}
	}
	return total, security
}

// ParseDNFSecurity counts the packages `dnf updateinfo list --security` lists: dnf 4
// prints "<advisory> <severity>/Sec. <package>", dnf 5 "<advisory> security <severity>
// <package> <issued>" under a header. A package fixed by several advisories counts once.
func ParseDNFSecurity(out []byte) int {
	pkgs := map[string]bool{}
	for line := range strings.Lines(string(out)) {
		f := strings.Fields(line)
		switch {
		case len(f) >= 3 && strings.HasSuffix(f[1], "/Sec."):
			pkgs[f[2]] = true
		case len(f) >= 4 && f[1] == "security":
			pkgs[f[3]] = true
		}
	}
	return len(pkgs)
}

func firstLine(b []byte) string {
	s, _, _ := strings.Cut(strings.TrimSpace(string(b)), "\n")
	if len(s) > 200 {
		s = s[:200]
	}
	return s
}
