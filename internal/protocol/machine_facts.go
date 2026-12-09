package protocol

import (
	"encoding/json/v2"
	"strings"
)

// DecodeMachineFacts decodes a machine's stored facts JSON; nil when it is empty or
// does not parse.
func DecodeMachineFacts(raw string) *MachineFacts {
	if strings.TrimSpace(raw) == "" {
		return nil
	}
	var f MachineFacts
	if err := json.Unmarshal([]byte(raw), &f); err != nil {
		return nil
	}
	return &f
}

// NormalizeOS maps an OS name's common spellings (mac, macos, osx; win, win32) to
// darwin or windows, and lowercases and trims any other.
func NormalizeOS(osName string) string {
	switch strings.ToLower(strings.TrimSpace(osName)) {
	case "mac", "macos", "osx", "darwin":
		return "darwin"
	case "win", "win32", "windows":
		return "windows"
	default:
		return strings.ToLower(strings.TrimSpace(osName))
	}
}
