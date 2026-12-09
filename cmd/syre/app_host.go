package main

import (
	"bytes"
	"os"
	"path/filepath"

	"github.com/BryanSant/syre/internal/atomicfile"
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
	if err := atomicfile.Write(path, bin, 0o755); err != nil {
		return "", err
	}
	return path, nil
}
