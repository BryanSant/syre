//go:build windows

package install

import "errors"

var errNoDetached = errors.New("a detached syred is for POSIX hosts without a systemd user manager; on Windows use syred install")

func terminate(int) error { return errNoDetached }

func spawnLogged(string, string, ...string) (int, error) { return 0, errNoDetached }
