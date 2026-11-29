//go:build !(darwin || linux || freebsd || netbsd || openbsd || dragonfly)

package observe

// agyLockProbe can't tell on this OS (Windows: how agy locks its presence file is not
// known): liveness comes from the agy processes instead.
func agyLockProbe(string) agyLock { return agyLockUnknown }
