package main

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/BryanSant/syre/internal/config"
	"github.com/BryanSant/syre/internal/syrehome"
)

// Where a hub keeps its data when nothing says otherwise. Everything per-user lives in
// the Syre home (SYR-EBTWV): ~/.syre, or --home / $SYRE_HOME (or $SYRE_CONFIG_DIR), flat:
//
//	<home>/syre.db, syre-tokens.json, syre-secret.key   the hub's data
//	<home>/blobs                                         the hub's blob store
//	<home>/git                                           the repos the hub hosts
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

// defaultBlobsDir is where the hub keeps blobs without [blobs] dir or $SYRE_BLOBS_DIR
// ("" when the home is unknown).
func defaultBlobsDir() string {
	dir, err := hubDataDir()
	if err != nil {
		return ""
	}
	return filepath.Join(dir, "blobs")
}

// defaultGitDir is where the hub keeps the repos it hosts without [git] dir or
// $SYRE_GIT_DIR ("" when the home is unknown).
func defaultGitDir() string {
	dir, err := hubDataDir()
	if err != nil {
		return ""
	}
	return filepath.Join(dir, "git")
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
	return loadServeConfigIn(configPath, filepath.Dir(configPath))
}

// loadServeConfigIn is loadServeConfig with the relative paths of the file at
// configPath ("" for none) taken relative to relDir (a restore reads the backup's
// hub.toml before it is in its place).
func loadServeConfigIn(configPath, relDir string) (config.ControllerConfig, error) {
	base := config.DefaultControllerConfig()
	base.DBPath = defaultDBPath()
	base.SessionsDir = defaultSessionsDir()
	base.Blobs.Dir = defaultBlobsDir()
	base.Git.Dir = defaultGitDir()
	cfg, err := config.LoadControllerConfigOver(configPath, base)
	if err != nil {
		return cfg, err
	}
	// A path in the file is relative to the file, never to the working directory.
	if configPath != "" {
		dir := relDir
		for _, f := range []struct {
			p   *string
			env string
		}{{&cfg.DBPath, "SYRE_DB_PATH"}, {&cfg.TokensFile, "SYRE_TOKENS_FILE"}, {&cfg.SecretKeyFile, "SYRE_SECRET_KEY_FILE"},
			{&cfg.SyredHome, syrehome.SyredHomeEnv}, {&cfg.SessionsDir, "SYRE_SESSIONS_DIR"}, {&cfg.Blobs.Dir, "SYRE_BLOBS_DIR"},
			{&cfg.Git.Dir, "SYRE_GIT_DIR"}} {
			if *f.p != "" && !filepath.IsAbs(*f.p) && strings.TrimSpace(os.Getenv(f.env)) == "" {
				*f.p = filepath.Join(dir, *f.p)
			}
		}
	}
	return cfg, nil
}

// absPath makes an explicitly given path absolute (against the working directory, once,
// at startup). note receives what changed, for the log.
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
	return p
}

// absServePaths applies absPath to the hub's file paths.
func absServePaths(cfg *config.ControllerConfig, note func(string)) {
	cfg.DBPath = absPath(cfg.DBPath, "the database path", note)
	cfg.TokensFile = absPath(cfg.TokensFile, "the tokens file", note)
	cfg.SecretKeyFile = absPath(cfg.SecretKeyFile, "the secret key file", note)
	cfg.SyredHome = absPath(cfg.SyredHome, "syred_home", note)
	cfg.SessionsDir = absPath(cfg.SessionsDir, "the sessions directory", note)
	cfg.Blobs.Dir = absPath(cfg.Blobs.Dir, "the blobs directory", note)
	cfg.Git.Dir = absPath(cfg.Git.Dir, "the git directory", note)
}

// errNoHome is serve's error when neither the home nor --db is known.
var errNoHome = errors.New("cannot find the Syre home for the hub's database: pass --home or --db")
