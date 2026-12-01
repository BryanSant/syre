//go:build !darwin && !linux && !windows

package tray

func desktopSession() bool { return false }
