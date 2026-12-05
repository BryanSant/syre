//go:build !darwin && !linux && !windows

package main

import "github.com/BryanSant/syre/internal/setup"

// appProcesses finds nothing here: there is no app window on this OS.
func appProcesses(string, string) []setup.Proc { return nil }

func quitAppProcess(string, setup.Proc) error { return nil }
