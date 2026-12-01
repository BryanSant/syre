package selfupdate

import (
	"context"
	"strings"
	"testing"

	"github.com/BryanSant/syre/internal/pkgmgr"
)

// Package-manager installs update through their package manager (SYR-CXR0R): never
// over the package's files, and only when that needs no elevation.
func TestPackageUpgradePolicy(t *testing.T) {
	cases := []struct {
		in      pkgmgr.Install
		canSelf bool
	}{
		{pkgmgr.Install{Manager: pkgmgr.Homebrew, Upgrade: "/opt/homebrew/bin/brew upgrade syre"}, true},
		{pkgmgr.Install{Manager: pkgmgr.Homebrew, Upgrade: "/opt/homebrew/bin/brew upgrade --cask syre"}, true},
		{pkgmgr.Install{Manager: pkgmgr.Mise, Upgrade: "mise upgrade syre"}, true},
		{pkgmgr.Install{Manager: pkgmgr.Winget, Upgrade: "winget upgrade --id JumpKick.Syre"}, true},
		{pkgmgr.Install{Manager: pkgmgr.Dpkg, Upgrade: "sudo apt upgrade syre"}, false},
		{pkgmgr.Install{Manager: pkgmgr.RPM, Upgrade: "sudo dnf upgrade syre"}, false},
		{pkgmgr.Install{Manager: pkgmgr.Pacman}, false},
	}
	for _, c := range cases {
		p := Package{c.in}
		if got := p.CanUpgrade(); got != c.canSelf {
			t.Errorf("%s %q: CanUpgrade = %v, want %v", c.in.Manager, c.in.Upgrade, got, c.canSelf)
		}
		if h := p.Hint(); h == "" || (c.in.Upgrade != "" && h != c.in.Upgrade) {
			t.Errorf("%s: hint %q", c.in.Manager, h)
		}
		if !c.canSelf {
			if _, err := p.RunUpgrade(context.Background()); err == nil || !strings.Contains(err.Error(), "elevation") {
				t.Errorf("%s: an elevated upgrade ran (or said nothing): %v", c.in.Manager, err)
			}
		}
	}
}

func TestDetectPackageLeavesPlainBinaries(t *testing.T) {
	if _, ok := DetectPackage(t.TempDir() + "/syred"); ok {
		t.Fatal("a binary in a plain directory counts as a package install")
	}
}
