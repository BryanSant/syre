package chat

// Probes run an agent's CLI (initialize + session/new, status, version, usage) and the CLI
// creates its folders in the account's home on first start. On a machine where that agent
// was never used those folders (~/.gemini, ~/.cursor, an empty ~/.config, ~/.local/state/gh)
// are Syre's doing and must not outlive the probe (SYR-F5AC0). Probes cannot run with a
// scratch HOME: logins live in the real home (and its Keychain).

import (
	"io/fs"
	"os"
	"path/filepath"
)

// probeHome is the home folder the account's CLI runs in.
func probeHome(acct Account) string {
	if h := acct.Env["HOME"]; h != "" {
		return h
	}
	h, err := os.UserHomeDir()
	if err != nil {
		return ""
	}
	return h
}

// probeHomeDirs lists the folders in home a probed CLI may create, parents before children.
func probeHomeDirs(acct Account) []string {
	home := probeHome(acct)
	if home == "" {
		return nil
	}
	pick := func(key, def string) string {
		if v := acct.Env[key]; v != "" {
			return v
		}
		return filepath.Join(home, def)
	}
	return []string{
		filepath.Join(home, ".config"),
		filepath.Join(home, ".local"),
		filepath.Join(home, ".local", "state"),
		filepath.Join(home, ".local", "state", "gh"),
		filepath.Join(home, ".gemini"),
		pick("CURSOR_CONFIG_DIR", ".cursor"),
		pick("GROK_HOME", ".grok"),
		pick("COPILOT_HOME", ".copilot"),
	}
}

// pruneNewProbeDirs notes which of the account's agent folders exist now and returns a
// func that removes the ones a probe created since, as long as they hold no files. A
// folder that existed before, or that holds any file (a login, a setting), stays.
func pruneNewProbeDirs(acct Account) func() {
	dirs := probeHomeDirs(acct)
	existed := make([]bool, len(dirs))
	for i, d := range dirs {
		_, err := os.Lstat(d)
		existed[i] = err == nil
	}
	return func() {
		for i := len(dirs) - 1; i >= 0; i-- { // children first, so a parent can then be empty
			if !existed[i] {
				removeIfNoFiles(dirs[i])
			}
		}
	}
}

// removeIfNoFiles removes dir when it is a real directory holding only directories.
func removeIfNoFiles(dir string) {
	if fi, err := os.Lstat(dir); err != nil || !fi.IsDir() {
		return
	}
	var subdirs []string
	hasFile := false
	_ = filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		switch {
		case err != nil:
			hasFile = true
			return fs.SkipAll
		case d.IsDir():
			subdirs = append(subdirs, p)
		default:
			hasFile = true
			return fs.SkipAll
		}
		return nil
	})
	if hasFile {
		return
	}
	for i := len(subdirs) - 1; i >= 0; i-- {
		_ = os.Remove(subdirs[i])
	}
}

// removeProbeDirs deletes the per-cwd folders a probe's CLI made for its scratch cwd,
// whether or not the probe got as far as a session id.
func (a *acpAdapter) removeProbeDirs(acct Account, cwd string) {
	home := probeHome(acct)
	if a.probePaths == nil || home == "" {
		return
	}
	for _, p := range a.probePaths(home, acct.Env, cwd) {
		_ = os.RemoveAll(p)
	}
}
