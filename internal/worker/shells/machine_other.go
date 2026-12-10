//go:build !linux

package shells

// MachineNS names the machine this process runs on among those that share one process
// table; only Linux containers share one, so it is "" here.
func MachineNS() string { return "" }
