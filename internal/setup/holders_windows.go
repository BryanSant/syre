//go:build windows

package setup

import "fmt"

// FileHolders names the processes that have path open, as the Restart Manager reports
// them (nil when it cannot tell).
func FileHolders(path string) []string {
	var out []string
	for _, u := range filesUsers(path) {
		if u.name != "" {
			out = append(out, fmt.Sprintf("%s (pid %d)", u.name, u.pid))
		} else {
			out = append(out, fmt.Sprintf("pid %d", u.pid))
		}
	}
	return out
}
