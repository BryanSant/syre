package worker

import "github.com/BryanSant/syre/internal/protocol"

// startModeOf classifies a Windows token: a service, a batch logon (S4U task), or an
// interactive session; "" for anything else (an SSH session, run by hand).
func startModeOf(service, batch bool, session uint32) protocol.StartMode {
	switch {
	case service:
		return protocol.StartModeService
	case batch:
		return protocol.StartModeBackgroundTask
	case session != 0:
		return protocol.StartModeUserSession
	}
	return ""
}
