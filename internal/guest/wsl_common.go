package guest

import "strings"

// isInternalWSLDistro filters Docker Desktop's internal WSL helper distros.
func isInternalWSLDistro(name string) bool {
	low := strings.ToLower(strings.TrimSpace(name))
	return low == "" || low == "docker-desktop" || low == "docker-desktop-data"
}

// wslRegDistro is one installed WSL distribution read from HKCU\...\Lxss.
type wslRegDistro struct {
	GUID      string
	Name      string
	Version   uint64
	IsDefault bool
}
