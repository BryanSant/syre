package controller

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/BryanSant/syre/internal/pkgmgr"
	"github.com/BryanSant/syre/internal/release"
	"github.com/BryanSant/syre/internal/selfupdate"
)

// A package-manager install never runs the upgrade for a release with another
// database schema: the staged release is checked first, and the package manager left
// alone, so the installed binary still opens the hub's database.
func TestPackageUpdateChecksSchemaBeforeUpgrading(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the fake syre is a shell script")
	}
	site := updateSite(t)
	syre := []byte("#!/bin/sh\ncase \"$1\" in\n--version) echo 'syre 0.6.0' ;;\n" + selfupdate.SchemaCommand + ") echo def ;;\nesac\n")
	if err := site.Publish("0.6.0", []release.Platform{hubPlatform}, map[string][]byte{"syre": syre, "syred": []byte("d")}, true); err != nil {
		t.Fatal(err)
	}
	th := updateHub(t, site, "0.5.0")
	u := th.h.updates
	u.host.Home = "/h/.syre"
	u.host.SchemaChecksum = "abc"
	ctx := context.Background()
	s, err := u.stage(ctx, "0.6.0", true)
	if err != nil {
		t.Fatal(err)
	}
	marker := filepath.Join(t.TempDir(), "upgraded")
	pkg := selfupdate.Package{Install: pkgmgr.Install{Manager: pkgmgr.Homebrew, Upgrade: "touch " + marker}}
	err = u.applyPackage(ctx, s, pkg)
	var sc *schemaChangeError
	if !errors.As(err, &sc) {
		t.Fatalf("applyPackage = %v, want a schema change", err)
	}
	if _, err := os.Stat(marker); !os.IsNotExist(err) {
		t.Fatal("the package manager upgraded to a release that cannot open the hub's database")
	}
}
