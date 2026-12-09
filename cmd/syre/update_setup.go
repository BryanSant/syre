package main

import (
	"log/slog"
	"os"

	"path/filepath"
	"runtime"

	"github.com/BryanSant/syre/internal/executil"
	"github.com/BryanSant/syre/internal/fleetupdate"
	"github.com/BryanSant/syre/internal/setup"
)

// refreshAfterUpdate runs `syre setup --no-open --no-service` once after a self-update
// (SYR-Y59BQ), the way the installers run setup on every upgrade: Syre.app's launcher,
// the desktop entries and icons then match the new binary. Services are left alone (the
// hub already runs on the new binary; syred updates through worker.update). Only a hub
// that setup installed does this: setup on another install would install things.
func refreshAfterUpdate(home, exe string, logger *slog.Logger) {
	marker := fleetupdate.SetupPendingFile(home)
	if _, err := os.Stat(marker); err != nil {
		return
	}
	_ = os.Remove(marker)
	l, err := setup.DefaultLayout(runtime.GOOS, home)
	if err != nil {
		return
	}
	installed := filepath.Join(l.BinDir, l.Exe("syre"))
	if a, err := filepath.EvalSymlinks(installed); err == nil {
		installed = a
	}
	if filepath.Clean(installed) != filepath.Clean(exe) {
		logger.Info("updated hub was not installed by syre setup; not refreshing the launcher", "exe", exe)
		return
	}
	logs := filepath.Join(home, "logs")
	_ = os.MkdirAll(logs, 0o700)
	f, err := os.OpenFile(filepath.Join(logs, "update-setup.log"), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return
	}
	defer f.Close()
	cmd := executil.Command(exe, "setup", "--no-open", "--no-service")
	cmd.Stdout, cmd.Stderr = f, f
	detach(cmd)
	if err := cmd.Start(); err != nil {
		logger.Warn("could not refresh the launcher after the update", "err", err)
		return
	}
	logger.Info("refreshing the launcher and desktop integration after the update (logs/update-setup.log)")
	_ = cmd.Process.Release()
}
