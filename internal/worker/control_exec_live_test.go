package worker

import (
	"cmp"
	"os"
	"os/exec"
	"testing"

	"github.com/BryanSant/syre/internal/protocol"
)

// TestExecLiveUnderAServiceManager is the two halves of a check that a fleet command
// outlives the service that runs syred (docs/design/fleet-exec.md). It runs only when
// asked, as the main process of a scratch service:
//
//	SYRE_EXEC_LIVE=serve  start a 25 s command as syred does, then stay up until killed
//	SYRE_EXEC_LIVE=adopt  after that service was stopped: adopt the command and wait for its end
//
// SYRE_EXEC_LIVE_DIR is the state directory both share; SYRE_EXEC_LIVE_SCOPE=1 starts the
// host in a systemd user scope, as a syred run by a systemd unit does.
func TestExecLiveUnderAServiceManager(t *testing.T) {
	mode, dir := os.Getenv("SYRE_EXEC_LIVE"), os.Getenv("SYRE_EXEC_LIVE_DIR")
	if mode == "" || dir == "" {
		t.Skip("set SYRE_EXEC_LIVE and SYRE_EXEC_LIVE_DIR to run")
	}
	var evs execEvents
	s := newExecSupervisor(dir, evs.emit, nil)
	s.scope = os.Getenv("SYRE_EXEC_LIVE_SCOPE") == "1"
	s.host = func(runDir string) (*exec.Cmd, error) {
		exe, err := os.Executable()
		if err != nil {
			return nil, err
		}
		cmd := exec.Command(exe)
		cmd.Env = append(os.Environ(), execHostHelperEnv+"="+runDir)
		return cmd, nil
	}
	switch mode {
	case "serve":
		// SYRE_EXEC_LIVE_SHELL and SYRE_EXEC_LIVE_COMMAND replace the shell and the command.
		command := cmp.Or(os.Getenv("SYRE_EXEC_LIVE_COMMAND"), "echo start; sleep 25; echo done")
		res := s.Run(protocol.ExecRunPayload{ExecID: "live", Shell: os.Getenv("SYRE_EXEC_LIVE_SHELL"), Command: command, TimeoutSeconds: 120, OriginChatID: "chat-live"})
		st := execWaitStarted(t, dir, "live")
		t.Logf("serve: %s, host pid %d, command pid %d", res.Status, st.HolderPID, st.ChildPID)
		select {} // until the service manager stops this process
	case "adopt":
		s.Adopt()
		t.Logf("adopt: status %+v", s.Status(protocol.ExecControlPayload{ExecID: "live"}))
		ev := evs.wait(t, 1)[0]
		t.Logf("adopt: event %+v", ev)
		if ev.Status != protocol.ExecStatusCompleted {
			t.Fatalf("the command did not outlive the service: %s (%s)", ev.Status, ev.Error)
		}
		s.StopWatching()
	default:
		t.Fatalf("SYRE_EXEC_LIVE=%q", mode)
	}
}
