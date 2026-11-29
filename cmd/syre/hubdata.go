package main

import (
	"fmt"
	"log/slog"
	"os"
	"path/filepath"

	"github.com/BryanSant/syre/internal/config"
	"github.com/BryanSant/syre/internal/controller"
)

// Where a hub keeps its data when nothing says otherwise (SYR-M11SV). `syre serve` used
// to default --db to the relative "syre.db", so the database, tokens file and secret
// key landed in whatever directory the hub happened to start in. The default is now
// the per-user data dir `syre setup` uses for its hub (setup.Layout.HubDir):
// <config dir>/hub, which is ~/Library/Application Support/syre/hub on macOS,
// $XDG_CONFIG_HOME/syre/hub (~/.config/syre/hub) on Linux and %APPDATA%\syre\hub on
// Windows, or $SYRE_CONFIG_DIR/hub.

const defaultDBName = "syre.db"

// hubDataDir is the hub's per-user data dir.
func hubDataDir() (string, error) {
	dir, err := configDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(dir, "hub"), nil
}

// defaultDBPath is the database a hub uses without --db, db_path or $SYRE_DB_PATH
// ("" when the data dir is unknown).
func defaultDBPath() string {
	dir, err := hubDataDir()
	if err != nil {
		return ""
	}
	return filepath.Join(dir, defaultDBName)
}

// loadServeConfig loads the hub config with the per-user default database. With no
// default (no home directory) DBPath stays "" unless the config, env or a flag sets it.
func loadServeConfig(configPath string) (config.ControllerConfig, error) {
	base := config.DefaultControllerConfig()
	base.DBPath = defaultDBPath()
	return config.LoadControllerConfigOver(configPath, base)
}

// warnLegacyDB warns when the hub uses the default database for the first time while
// an old cwd-relative one (what `syre serve` used before SYR-M11SV) sits in cwd: the
// hub would otherwise start empty without a word. It never moves anything.
func warnLegacyDB(cfg config.ControllerConfig, logger *slog.Logger) {
	def := defaultDBPath()
	if def == "" || cfg.DBPath != def {
		return
	}
	if _, err := os.Stat(def); err == nil {
		return
	}
	old, err := filepath.Abs(defaultDBName)
	if err != nil || old == def {
		return
	}
	if fi, err := os.Stat(old); err != nil || fi.IsDir() {
		return
	}
	logger.Warn(fmt.Sprintf("Found a database from an older syre in the working directory, %s, but the hub now keeps its data in %s and is starting with a new, empty database there. "+
		"To keep the old data, stop the hub and move %s, %s and %s from %s to %s, or run syre serve --db %s.",
		old, def, defaultDBName, tokensFileName, controller.SecretKeyFileName, filepath.Dir(old), filepath.Dir(def), old),
		"old_db", old, "new_db", def)
}
