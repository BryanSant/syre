//go:build !windows

package setup

// SystemRegistry is the Windows registry; there is none on this OS.
func SystemRegistry() Registry { return nil }
