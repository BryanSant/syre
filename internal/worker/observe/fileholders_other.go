//go:build !windows

package observe

// fileHolderPIDs is only implemented on Windows (via NtQueryInformationFile).
// Linux uses /proc/<pid>/fd via OpenFiles instead.
func fileHolderPIDs(string) []int { return nil }
