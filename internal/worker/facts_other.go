//go:build !darwin && !linux && !windows

package worker

import (
	"context"
	"runtime"

	"github.com/BryanSant/syre/internal/protocol"
)

func collectPlatformFacts(f *protocol.MachineFacts) {
	f.OSName = runtime.GOOS
}

func probePlatformFacts(context.Context) func(*protocol.MachineFacts) { return nil }
