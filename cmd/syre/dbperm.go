package main

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"github.com/BryanSant/syre/internal/install"
)

// prepareDBFile creates the SQLite database file private to the current user (mode
// 0600 on Unix, a user-and-SYSTEM DACL on Windows) if it does not exist yet. SQLite
// creates its -wal and -shm files with the database file's permissions on Unix, so
// this keeps all three private regardless of the process umask; secureDBFiles covers
// them on Windows, where they inherit the directory's ACL instead.
func prepareDBFile(path string) error {
	if path == "" || path == ":memory:" || strings.HasPrefix(path, "file:") {
		return nil
	}
	if dir := filepath.Dir(path); dir != "" {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return fmt.Errorf("create database directory: %w", err)
		}
	}
	f, err := os.OpenFile(path, os.O_RDWR|os.O_CREATE|os.O_EXCL, 0o600)
	switch {
	case err == nil:
		if err := f.Close(); err != nil {
			return fmt.Errorf("create database file: %w", err)
		}
		if err := install.RestrictFile(path); err != nil {
			return fmt.Errorf("restrict database file: %w", err)
		}
		return nil
	case errors.Is(err, fs.ErrExist):
		return nil
	default:
		return fmt.Errorf("create database file: %w", err)
	}
}

// secureDBFiles makes the database and its -wal/-shm companions private to the
// current user. The DB holds session data in plaintext; secrets such as the LLM API
// key are stored sealed.
func secureDBFiles(path string) error {
	if path == "" || path == ":memory:" || strings.HasPrefix(path, "file:") {
		return nil
	}
	var errs []error
	for _, p := range []string{path, path + "-wal", path + "-shm"} {
		if _, err := os.Stat(p); errors.Is(err, fs.ErrNotExist) {
			continue
		} else if err != nil {
			errs = append(errs, err)
			continue
		}
		if install.CheckPrivate(p) == nil {
			continue
		}
		if err := install.RestrictFile(p); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}
