//go:build !windows

package guest

import (
	"context"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"github.com/BryanSant/syre/internal/executil"
)

// Lima, OrbStack and Apple container run guests on macOS and Linux hosts only.

func newAppleContainerDriver() *cliContainerDriver {
	return &cliContainerDriver{kind: KindAppleContainer, bin: "container", lookFn: exec.LookPath}
}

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
	out, err := executil.Probe(lctx, vmListTimeout, bin, "list", "--json")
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
	out, err := executil.Probe(lctx, vmListTimeout, bin, "list", "-f", "json")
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
