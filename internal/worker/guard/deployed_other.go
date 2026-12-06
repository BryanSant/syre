//go:build !linux

package guard

// DeployedPIDs is nil: syred deploys services on Linux only.
func DeployedPIDs() map[int]bool { return nil }
