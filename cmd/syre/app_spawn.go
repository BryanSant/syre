//go:build !darwin

package main

import (
	"os"

	"github.com/BryanSant/syre/internal/executil"
	"github.com/BryanSant/syre/internal/syrehome"
)

// startDesktopApp starts `syre app` on its own when this machine can show its window;
// a running app brings its window forward instead (tests replace it).
var startDesktopApp = func(dir, _ string) (bool, error) {
	if !desktopAppAvailable(dir) {
		return false, nil
	}
	self, err := os.Executable()
	if err != nil {
		return false, err
	}
	cmd := executil.Command(self, "app")
	cmd.Dir = syrehome.StartDir()
	detach(cmd)
	if err := cmd.Start(); err != nil {
		return false, err
	}
	return true, cmd.Process.Release()
}
