package selfupdate

import (
	"context"
	"errors"
	"fmt"

	"strings"
	"time"

	"github.com/BryanSant/syre/internal/executil"
	"github.com/BryanSant/syre/internal/pkgmgr"
)

// Package is a package-manager install of the running binary (SYR-CXR0R): the package
// manager owns it, so an update goes through the package manager, never over its files.
type Package struct {
	pkgmgr.Install
}

// DetectPackage reports whether the package manager owns exe.
func DetectPackage(exe string) (Package, bool) {
	in, ok := pkgmgr.Detect(pkgmgr.SystemEnv(), exe)
	return Package{in}, ok
}

// CanUpgrade reports whether Syre can run the upgrade itself: it needs no elevation
// (Homebrew, mise, winget); system packages (apt, dnf, pacman) need sudo.
func (p Package) CanUpgrade() bool {
	return p.Upgrade != "" && !strings.HasPrefix(p.Upgrade, "sudo ")
}

// Hint is the command a person runs to update this install.
func (p Package) Hint() string {
	if p.Upgrade != "" {
		return p.Upgrade
	}
	return "your package manager's upgrade"
}

// RunUpgrade runs the package manager's upgrade (CanUpgrade must be true) and returns its
// output.
func (p Package) RunUpgrade(ctx context.Context) (string, error) {
	if !p.CanUpgrade() {
		return "", fmt.Errorf("%s needs elevation: run %s", p.Manager, p.Hint())
	}
	words := strings.Fields(p.Upgrade)
	if len(words) == 0 {
		return "", errors.New("no upgrade command")
	}
	ctx, cancel := context.WithTimeout(ctx, 15*time.Minute)
	defer cancel()
	cmd := executil.CommandContext(ctx, words[0], words[1:]...)
	if p.Manager == pkgmgr.Homebrew {
		// Never let an update turn into a full Homebrew auto-update and cleanup.
		cmd.Env = append(cmd.Environ(), "HOMEBREW_NO_AUTO_UPDATE=1", "HOMEBREW_NO_INSTALL_CLEANUP=1", "HOMEBREW_NO_ENV_HINTS=1")
	}
	out, err := cmd.CombinedOutput()
	if err != nil {
		return string(out), fmt.Errorf("%s: %w: %s", p.Upgrade, err, lastLine(string(out)))
	}
	return string(out), nil
}

// BinaryVersion runs `<bin> --version` and returns its output.
func BinaryVersion(ctx context.Context, bin string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	out, err := executil.CommandContext(ctx, bin, "--version").CombinedOutput()
	if err != nil {
		return strings.TrimSpace(string(out)), err
	}
	return strings.TrimSpace(string(out)), nil
}

// SchemaCommand is the hidden syre command that prints the checksum of the database
// schema its build creates and accepts (sqlite.SchemaChecksum).
const SchemaCommand = "schema-checksum"

// BinarySchema runs `<bin> schema-checksum` and returns the checksum it prints.
func BinarySchema(ctx context.Context, bin string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	out, err := executil.CommandContext(ctx, bin, SchemaCommand).Output()
	if err != nil {
		return "", err
	}
	return lastLine(string(out)), nil
}

func lastLine(s string) string {
	s = strings.TrimSpace(s)
	if i := strings.LastIndexByte(s, '\n'); i >= 0 {
		return s[i+1:]
	}
	return s
}
