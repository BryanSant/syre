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
	// SyredHomeEnv is the home a hub gives the syred it manages on its own machine
	// (SYR-9CXHJ); nothing else reads it. A hub never passes its own home on: without
	// this (or hub.yaml's syred_home) that syred keeps its default, ~/.syre.
	SyredHomeEnv = "SYRED_HOME"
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
	for _, k := range []string{Env, ConfigDirEnv, StateDirEnv, SyredHomeEnv} {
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

// SyredEnv is the environment for a syred a hub starts, installs or queries on its own
// machine (SYR-9CXHJ): environ without the hub's home ($SYRE_HOME, $SYRE_CONFIG_DIR) and
// without $SYRED_HOME, so that syred uses its own default, ~/.syre. syredHome, when set
// (the hub's syred_home or $SYRED_HOME), becomes its $SYRE_HOME. $SYRE_STATE_DIR names
// syred's state and none of the hub's files, so it is passed on as given: tests and the
// e2e suite isolate a hub's syred with it.
func SyredEnv(environ []string, syredHome string) []string {
	out := make([]string, 0, len(environ)+1)
	for _, kv := range environ {
		k, _, _ := strings.Cut(kv, "=")
		switch strings.ToUpper(k) {
		case Env, ConfigDirEnv, SyredHomeEnv:
			continue
		}
		out = append(out, kv)
	}
	if syredHome = strings.TrimSpace(syredHome); syredHome != "" {
		out = append(out, Env+"="+syredHome)
	}
	return out
}

// SyredStateDir is the state directory of the syred a hub manages on its own machine,
// where the hub dials its socket: $SYRE_STATE_DIR, else syredHome, else ~/.syre (""
// when none is known). It is StateDir as seen by a syred run with SyredEnv.
func SyredStateDir(syredHome string) string {
	for _, v := range []string{os.Getenv(StateDirEnv), syredHome} {
		if v = strings.TrimSpace(v); v != "" {
			if abs, err := filepath.Abs(v); err == nil {
				return abs
			}
			return v
		}
	}
	def, err := Default()
	if err != nil {
		return ""
	}
	return def
}

// HomeArgs are the flags a service definition needs so that the part of the home it
// uses is dir: none when dir is the default home, else --home <dir>. A hub service
// passes ConfigDir(), a syred service StateDir(). A hub never passes its own home to
// the syred it installs (SyredEnv), so `SYRE_HOME=<dev> syre serve` installs this
// machine's syred in the default home, exactly as `syred install` by hand would.
func HomeArgs(dir string) []string {
	if dir == "" {
		return nil
	}
	if def, err := Default(); err == nil && samePath(def, dir) {
		return nil
	}
	return []string{"--home", dir}
}
