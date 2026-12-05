//go:build windows

package install

import (
	"fmt"
	"os"
	"path/filepath"

	"github.com/BryanSant/syre/internal/syrehome"
)

// DefaultEnv returns the current user's environment. Config, logs and the task record
// go in the Syre home, %USERPROFILE%\.syre (SYR-EBTWV).
func DefaultEnv() (Env, error) {
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		return Env{}, fmt.Errorf("cannot determine your profile directory: %v", err)
	}
	local := os.Getenv("LOCALAPPDATA")
	if local == "" {
		local = filepath.Join(home, "AppData", "Local")
	}
	sid, err := currentUserSID()
	if err != nil {
		return Env{}, err
	}
	dir := syrehome.StateDir()
	if dir == "" {
		return Env{}, fmt.Errorf("cannot determine the Syre home: set %s", syrehome.Env)
	}
	return Env{
		Home:       home,
		ConfigDir:  dir,
		LogDir:     filepath.Join(dir, "logs"),
		UnitDir:    dir,
		User:       os.Getenv("USERNAME"),
		UserSID:    sid,
		SystemRoot: os.Getenv("SystemRoot"),
		Elevated:   IsElevated(),
		PATH:       CleanPATH(os.Getenv("PATH"), os.PathListSeparator),
		ManagedBin: filepath.Join(local, "Programs", "syred", "syred.exe"),
		LockDir:    filepath.Join(local, "syre", "locks"),
	}, nil
}

func defaultBackend() (backend, error) { return schtasksBackend{}, nil }
