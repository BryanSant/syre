package setup

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/BryanSant/syre/internal/release"
)

// A package-managed install (Binaries.Managed): Homebrew, mise, winget or a system
// package owns syre and syred, so setup copies nothing, and the services and the
// launcher run the package manager's stable path (internal/pkgmgr).

// PackageStampPath records the checksums of the package's binaries setup last set the
// services up with. A package manager upgrade changes them, and the next setup
// restarts the hub and syred on the new version.
func (l Layout) PackageStampPath() string {
	return filepath.Join(l.ConfigDir, "package-binaries.sha256")
}

// packageLine says what setup detected (setup, --dry-run, --status).
func (s *Setup) packageLine(status bool) {
	if !s.Bin.Managed {
		return
	}
	pkg := s.Bin.Package
	detail := fmt.Sprintf("%s: %s, %s (not copied)", pkg.Manager, s.Bin.Syre, s.Bin.Syred)
	if pkg.DesktopFile != "" {
		detail += "; launcher " + pkg.DesktopFile
	}
	state, verb := OK.String(), "use"
	if pkg.Warning != "" {
		state, verb = Warn.String(), "warning"
		detail += " (" + pkg.Warning + ")"
	}
	if status {
		s.printf("%-9s %-8s %-8s %s\n", PartBinaries, state, "package", detail)
		return
	}
	s.printf("  %-8s %-9s %-8s %s\n", verb, PartBinaries, "package", detail)
}

// packageSum is the checksum line of the package's syre and syred.
func (s *Setup) packageSum() (string, error) {
	var b strings.Builder
	for _, p := range []string{s.Bin.Syre, s.Bin.Syred} {
		sum, err := release.FileSHA256(p)
		if err != nil {
			return "", err
		}
		fmt.Fprintf(&b, "%s  %s\n", sum, p)
	}
	return b.String(), nil
}

// packageSteps replace the copy steps: a stamp of the package's binaries, so the
// services restart after a package upgrade, and the removal of copies an earlier
// setup (install.sh, a downloaded archive) made, which would otherwise shadow the
// package's syre on PATH.
func (s *Setup) packageSteps() []*step {
	stamp := s.Layout.PackageStampPath()
	steps := []*step{{
		part: PartBinaries, kind: "package", target: s.Bin.Syre,
		check: func(context.Context) (State, string) {
			want, err := s.packageSum()
			if err != nil {
				return Warn, err.Error()
			}
			have, err := os.ReadFile(stamp)
			if err != nil {
				return Missing, s.Bin.Package.Manager + " installed it"
			}
			if string(have) != want {
				return Outdated, s.Bin.Package.Manager + " upgraded it: restart the services on it"
			}
			return OK, s.Bin.Package.Manager
		},
		apply: func(context.Context) error {
			sum, err := s.packageSum()
			if err != nil {
				return err
			}
			return writeAtomic(stamp, []byte(sum), 0o644)
		},
		remove: func(context.Context) error { return removeIfExists(stamp) },
	}}
	for _, name := range []string{"syre", "syred"} {
		old := filepath.Join(s.Layout.BinDir, s.Layout.Exe(name))
		pkg := s.Bin.Syre
		if name == "syred" {
			pkg = s.Bin.Syred
		}
		steps = append(steps, s.supersededStep(PartBinaries, old, pkg, "an earlier copy; "+s.Bin.Package.Manager+"'s "+pkg+" replaces it", true))
	}
	return steps
}

// supersededStep removes a file an earlier setup made that the package replaces. It
// is ok when the file is gone (or is keep itself). bestEffort: a file that cannot be
// removed (a running .exe) is a warning, not a failed setup.
func (s *Setup) supersededStep(part, target, keep, why string, bestEffort bool) *step {
	return &step{
		part: part, kind: "file", target: target, quiet: true,
		check: func(context.Context) (State, string) {
			if _, err := os.Lstat(target); err != nil {
				return OK, ""
			}
			if keep != "" && sameFile(target, keep) {
				return OK, ""
			}
			return Outdated, "remove: " + why
		},
		apply: func(context.Context) error {
			err := removeIfExists(target)
			if err != nil && bestEffort {
				s.printf("  (could not remove %s: %v)\n", target, err)
				return nil
			}
			return err
		},
	}
}
