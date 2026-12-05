//go:build !windows && !linux

package setup

// PreviousBuildProcesses finds nothing here: macOS keeps no trace of a running binary
// that was replaced on disk that a process of the same user can read without a
// private API. The tray, the hub and syred are replaced and verified on every OS; a
// running Syre.app keeps its build until it is reopened.
func PreviousBuildProcesses([]string) []string { return nil }
