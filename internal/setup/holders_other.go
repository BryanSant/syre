//go:build !windows && !linux

package setup

// FileHolders finds nothing here: macOS has no /proc, and the process list a user can
// read without a private API does not say which files a process has open. A --purge
// that fails names the Syre processes of the home that still run instead.
func FileHolders(string) []string { return nil }
