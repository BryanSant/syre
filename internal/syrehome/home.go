// Package syrehome is where Syre keeps everything per-user (SYR-EBTWV): one directory,
// the Syre home, ~/.syre (%USERPROFILE%\.syre on Windows). Another location, such as
// /var/tmp/syre-dev for development, comes only from --home or $SYRE_HOME; nothing is
// ever resolved relative to the working directory.
//
// The layout is flat:
//
//	<home>/syre.db, syre-tokens.yaml, syre-secret.key, hub.yaml   the hub
//	<home>/local-hub.yaml, credentials.yaml                        the syre CLI
//	<home>/syred.yaml, syred-<instance>.yaml                       `syred install`
//	<home>/spool, run, scrollback, worker-id-*, logs, ...          syred's state
//
// $SYRE_CONFIG_DIR (the hub and CLI files) and $SYRE_STATE_DIR (syred's state and
// config) narrow the home for one side; tests and the e2e suite use them. Unset, both
// are the home.
package syrehome

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
)

const (
	// Env overrides the Syre home (the --home flag of syre and syred sets it, so child
	// processes inherit it).
	Env = "SYRE_HOME"
	// ConfigDirEnv narrows the home for the hub's and the CLI's files.
	ConfigDirEnv = "SYRE_CONFIG_DIR"
	// StateDirEnv narrows the home for syred's state and config.
	StateDirEnv = "SYRE_STATE_DIR"
	// DirName is the home's name in the user's home directory.
	DirName = ".syre"
)

// Default is ~/.syre, the home without --home or $SYRE_HOME.
func Default() (string, error) {
	h, err := os.UserHomeDir()
	if err != nil || h == "" {
		return "", errors.New("cannot determine your home directory: set " + Env + " or pass --home")
	}
	return filepath.Join(h, DirName), nil
}

// Home is the Syre home: $SYRE_HOME, else ~/.syre. A relative $SYRE_HOME is made
// absolute (Set does that once at startup, so it never depends on a later cwd).
func Home() (string, error) {
	if v := strings.TrimSpace(os.Getenv(Env)); v != "" {
		return filepath.Abs(v)
	}
	return Default()
}

// Overridden reports whether the home, or a part of it, is not the default: $SYRE_HOME,
// $SYRE_CONFIG_DIR or $SYRE_STATE_DIR is set. Migration from the old per-OS config
// directories only runs for the default home.
func Overridden() bool {
	for _, k := range []string{Env, ConfigDirEnv, StateDirEnv} {
		if strings.TrimSpace(os.Getenv(k)) != "" {
			return true
		}
	}
	return false
}

// Set makes dir the home for this process and its children (the --home flag). It
// returns the absolute path; relative reports whether dir had to be resolved against
// the working directory, which the caller logs.
func Set(dir string) (abs string, relative bool, err error) {
	dir = strings.TrimSpace(dir)
	if dir == "" {
		return "", false, errors.New("--home is empty")
	}
	abs, err = filepath.Abs(dir)
	if err != nil {
		return "", false, err
	}
	return abs, !filepath.IsAbs(dir), os.Setenv(Env, abs)
}

// NormalizeEnv makes a relative $SYRE_HOME, $SYRE_CONFIG_DIR or $SYRE_STATE_DIR
// absolute once, at startup, and returns a line per change for the caller to log.
func NormalizeEnv() []string {
	var notes []string
	for _, k := range []string{Env, ConfigDirEnv, StateDirEnv} {
		v := strings.TrimSpace(os.Getenv(k))
		if v == "" || filepath.IsAbs(v) {
			continue
		}
		if abs, err := filepath.Abs(v); err == nil {
			_ = os.Setenv(k, abs)
			notes = append(notes, "$"+k+" "+v+" is relative; using "+abs)
		}
	}
	return notes
}

// ConfigDir holds the hub's data and config and the CLI's config: $SYRE_CONFIG_DIR,
// else the home.
func ConfigDir() (string, error) {
	if v := strings.TrimSpace(os.Getenv(ConfigDirEnv)); v != "" {
		return filepath.Abs(v)
	}
	return Home()
}

// StateDir holds syred's state and the configs `syred install` writes:
// $SYRE_STATE_DIR, else the home ("" when neither is known).
func StateDir() string {
	if v := strings.TrimSpace(os.Getenv(StateDirEnv)); v != "" {
		if abs, err := filepath.Abs(v); err == nil {
			return abs
		}
		return v
	}
	h, err := Home()
	if err != nil {
		return ""
	}
	return h
}

// HomeArgs are the flags a service definition needs so that the part of the home it
// uses is dir: none when dir is the default home, else --home <dir>. A hub service
// passes ConfigDir(), a syred service StateDir(): a development hub run with
// SYRE_HOME=<dev> SYRE_STATE_DIR=~/.syre installs this machine's syred in the default
// home, exactly as `syred install` by hand would.
func HomeArgs(dir string) []string {
	if dir == "" {
		return nil
	}
	if def, err := Default(); err == nil && samePath(def, dir) {
		return nil
	}
	return []string{"--home", dir}
}
