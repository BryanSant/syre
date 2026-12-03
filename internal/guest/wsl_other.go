//go:build !windows

package guest

import "runtime"

func platformDrivers() []Driver {
	if runtime.GOOS == "darwin" {
		return []Driver{
			newAppleContainerDriver(),
			newOrbStackDriver(),
			newLimaDriver(),
			newPodmanMachineDriver(),
			newDockerDriver(),
			newPodmanDriver(),
		}
	}
	return []Driver{
		newLimaDriver(),
		newDockerDriver(),
		newPodmanDriver(),
	}
}

// DefaultWSLDistro returns ("", false) on non-Windows platforms.
func DefaultWSLDistro() (string, bool) {
	return "", false
}
