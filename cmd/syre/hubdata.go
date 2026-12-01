package main

import (
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"

	"github.com/BryanSant/syre/internal/config"
	"github.com/BryanSant/syre/internal/controller"
	"github.com/BryanSant/syre/internal/syrehome"
)

// Where a hub keeps its data when nothing says otherwise. `syre serve` used to default
// --db to the relative "syre.db", so the database, tokens file and secret key landed in
// whatever directory the hub happened to start in (SYR-M11SV). Everything per-user now
// lives in the Syre home (SYR-EBTWV): ~/.syre, or --home / $SYRE_HOME (or
// $SYRE_CONFIG_DIR), flat:
//
//	<home>/syre.db, syre-tokens.json, syre-secret.key   the hub's data
//	<home>/hub.toml                                      read by `syre serve` without --config
//
// No default is ever relative, and a relative path given explicitly (a flag, an env
// var) is made absolute once at startup and logged; one in hub.toml is relative to
// hub.toml.

const defaultDBName = "syre.db"

// hubDataDir is the hub's per-user data dir: the Syre home.
func hubDataDir() (string, error) { return configDir() }

// defaultDBPath is the database a hub uses without --db, db_path or $SYRE_DB_PATH
// ("" when the home is unknown).
func defaultDBPath() string {
	dir, err := hubDataDir()
	if err != nil {
		return ""
	}
	return filepath.Join(dir, defaultDBName)
}

// defaultSessionsDir is where saved sessions go without --sessions-dir or
// $SYRE_SESSIONS_DIR ("" when the home is unknown).
func defaultSessionsDir() string {
	dir, err := hubDataDir()
	if err != nil {
		return ""
	}
	return filepath.Join(dir, "sessions")
}

// defaultHubConfig is <home>/hub.toml when it exists ("" otherwise).
func defaultHubConfig() string {
	dir, err := configDir()
	if err != nil {
		return ""
	}
	p := setupHubConfig(dir)
	if _, err := os.Stat(p); err != nil {
		return ""
	}
	return p
}

// loadServeConfig loads the hub config with the per-user default database. Without
// configPath it reads <home>/hub.toml when there is one. With no default (no home
// directory) DBPath stays "" unless the config, env or a flag sets it.
func loadServeConfig(configPath string) (config.ControllerConfig, error) {
	if configPath == "" {
		configPath = defaultHubConfig()
	}
	base := config.DefaultControllerConfig()
	base.DBPath = defaultDBPath()
	base.SessionsDir = defaultSessionsDir()
	cfg, err := config.LoadControllerConfigOver(configPath, base)
	if err != nil {
		return cfg, err
	}
	// A path in the file is relative to the file, never to the working directory.
	if configPath != "" {
		dir := filepath.Dir(configPath)
		for _, f := range []struct {
			p   *string
			env string
		}{{&cfg.DBPath, "SYRE_DB_PATH"}, {&cfg.TokensFile, "SYRE_TOKENS_FILE"}, {&cfg.SecretKeyFile, "SYRE_SECRET_KEY_FILE"},
			{&cfg.SyredHome, syrehome.SyredHomeEnv}, {&cfg.SessionsDir, "SYRE_SESSIONS_DIR"}} {
			if *f.p != "" && !filepath.IsAbs(*f.p) && strings.TrimSpace(os.Getenv(f.env)) == "" {
				*f.p = filepath.Join(dir, *f.p)
			}
		}
	}
	return cfg, nil
}

// absPath makes an explicitly given path absolute (against the working directory, once,
// at startup) and maps a path in an old config dir that was moved into the home to its
// new place (services registered by an older syre: syrehome.Moved). note receives what
// changed, for the log.
func absPath(p, what string, note func(string)) string {
	if p == "" {
		return p
	}
	if !filepath.IsAbs(p) {
		if abs, err := filepath.Abs(p); err == nil {
			note(fmt.Sprintf("%s %s is relative; using %s", what, p, abs))
			p = abs
		}
	}
	if moved := syrehome.Moved(p); moved != p {
		note(fmt.Sprintf("%s %s was moved to the Syre home; using %s", what, p, moved))
		p = moved
	}
	return p
}

// absServePaths applies absPath to the hub's file paths.
func absServePaths(cfg *config.ControllerConfig, note func(string)) {
	cfg.DBPath = absPath(cfg.DBPath, "the database path", note)
	cfg.TokensFile = absPath(cfg.TokensFile, "the tokens file", note)
	cfg.SecretKeyFile = absPath(cfg.SecretKeyFile, "the secret key file", note)
	cfg.SyredHome = absPath(cfg.SyredHome, "syred_home", note)
	cfg.SessionsDir = absPath(cfg.SessionsDir, "the sessions directory", note)
}

// errNoHome is serve's error when neither the home nor --db is known.
var errNoHome = errors.New("cannot find the Syre home for the hub's database: pass --home or --db")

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
