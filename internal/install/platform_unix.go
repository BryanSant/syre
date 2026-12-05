//go:build darwin || linux

package install

import (
	"fmt"
	"os"
	"os/user"
	"path/filepath"
	"runtime"

	"github.com/BryanSant/syre/internal/syrehome"
)

// DefaultEnv returns the current user's environment.
func DefaultEnv() (Env, error) {
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		return Env{}, fmt.Errorf("cannot determine your home directory: %v", err)
	}
	env := Env{
		Home:       home,
		UID:        os.Getuid(),
		PATH:       CleanPATH(os.Getenv("PATH"), os.PathListSeparator),
		ManagedBin: filepath.Join(home, ".local", "bin", "syred"),
	}
	if u, err := user.Current(); err == nil {
		env.User = u.Username
	} else {
		env.User = os.Getenv("USER")
	}
	// Configs and logs live in the Syre home (SYR-EBTWV), next to syred's state.
	env.ConfigDir = syrehome.StateDir()
	if env.ConfigDir == "" {
		return Env{}, fmt.Errorf("cannot determine the Syre home: set %s", syrehome.Env)
	}
	env.LogDir = filepath.Join(env.ConfigDir, "logs")
	if runtime.GOOS == "darwin" {
		env.UnitDir = filepath.Join(home, "Library", "LaunchAgents")
		env.LockDir = filepath.Join(home, "Library", "Caches", "syre", "locks")
		return env, nil
	}
	// Not $XDG_CACHE_HOME: a hub's service and a login shell may see it differently, and
	// every syred install of this user must find the same locks.
	env.LockDir = filepath.Join(home, ".cache", "syre", "locks")
	cfg := os.Getenv("XDG_CONFIG_HOME")
	if cfg == "" || !filepath.IsAbs(cfg) {
		cfg = filepath.Join(home, ".config")
	}
	env.UnitDir = filepath.Join(cfg, "systemd", "user")
	return env, nil
}

func defaultBackend() (backend, error) {
	if runtime.GOOS == "darwin" {
		return launchdBackend{}, nil
	}
	return systemdBackend{}, nil
}
