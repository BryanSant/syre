//go:build !darwin && !linux && !windows

package worker

import (
	"context"

	"runtime"
	"strings"

	"github.com/BryanSant/syre/internal/executil"
	"github.com/BryanSant/syre/internal/protocol"
)

func collectPlatformFacts(ctx context.Context, f *protocol.MachineFacts) {
	f.OSName = runtime.GOOS
	if runtime.GOOS == "windows" {
		f.OSName = "Windows"
		if out, err := executil.CommandContext(ctx, "cmd", "/C", "ver").Output(); err == nil {
			f.OSVersion = strings.TrimSpace(string(out))
		}
	}
}
