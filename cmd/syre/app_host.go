package main

import (
	"bytes"
	"os"
	"path/filepath"
)

// installAppHost writes bin (the Linux app's host, cmd/syre-app) to
// <dir>/app/syre-app, mode 0755, unless that file already holds exactly bin. It writes
// a temp file and renames it over the old one, so a running host keeps its own copy.
func installAppHost(dir string, bin []byte) (string, error) {
	appDir := filepath.Join(dir, "app")
	path := filepath.Join(appDir, "syre-app")
	if cur, err := os.ReadFile(path); err == nil && bytes.Equal(cur, bin) {
		if st, err := os.Stat(path); err == nil && st.Mode().Perm() == 0o755 {
			return path, nil
		}
	}
	if err := os.MkdirAll(appDir, 0o700); err != nil {
		return "", err
	}
	f, err := os.CreateTemp(appDir, ".syre-app-*")
	if err != nil {
		return "", err
	}
	tmp := f.Name()
	defer os.Remove(tmp) // a no-op after the rename
	if _, err := f.Write(bin); err != nil {
		_ = f.Close()
		return "", err
	}
	if err := f.Chmod(0o755); err != nil {
		_ = f.Close()
		return "", err
	}
	if err := f.Close(); err != nil {
		return "", err
	}
	if err := os.Rename(tmp, path); err != nil {
		return "", err
	}
	return path, nil
}
