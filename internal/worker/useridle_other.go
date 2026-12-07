//go:build !linux && !darwin && !windows

package worker

import (
	"context"
	"time"

	"github.com/BryanSant/syre/internal/protocol"
)

func platformUserIdle(context.Context) (time.Duration, protocol.IdleSource, bool) {
	return 0, "", false
}
