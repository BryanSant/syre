package worker

import (
	"testing"

	"github.com/BryanSant/syre/internal/protocol"
)

func TestStartModeOf(t *testing.T) {
	for _, c := range []struct {
		service, batch bool
		session        uint32
		want           protocol.StartMode
	}{
		{true, false, 0, protocol.StartModeService},
		{false, true, 0, protocol.StartModeBackgroundTask},
		{false, false, 1, protocol.StartModeUserSession},
		{false, false, 0, ""},
	} {
		if got := startModeOf(c.service, c.batch, c.session); got != c.want {
			t.Errorf("startModeOf(%v, %v, %d) = %q, want %q", c.service, c.batch, c.session, got, c.want)
		}
	}
}
