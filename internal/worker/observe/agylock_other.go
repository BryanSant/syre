//go:build !(darwin || linux || freebsd || netbsd || openbsd || dragonfly || windows)

package observe

// agyLockProbe can't tell on this OS: liveness comes from the agy processes instead.
func agyLockProbe(string) agyLock { return agyLockUnknown }
