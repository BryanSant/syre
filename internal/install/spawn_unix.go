//go:build !windows

package install

import "errors"

// ScheduleDeleteOnExit is only needed on Windows (Unix unlinks running executables directly).
func ScheduleDeleteOnExit(string, string) error {
	return errors.New("scheduled delete on exit is Windows-only")
}
