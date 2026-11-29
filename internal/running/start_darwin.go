package running

import (
	"errors"
	"fmt"
	"os"
	"strings"

	"golang.org/x/sys/unix"
)

// szomb is a zombie's p_stat (sys/proc.h).
const szomb = 5

// ProcessStart is pid's start time (kern.proc.pid's p_starttime), an error when there
// is no such process or it has exited.
func ProcessStart(pid int) (string, error) {
	if pid <= 0 {
		return "", errors.New("no pid")
	}
	kp, err := unix.SysctlKinfoProc("kern.proc.pid", pid)
	if err != nil {
		return "", err
	}
	if int(kp.Proc.P_pid) != pid || kp.Proc.P_stat == szomb {
		return "", fmt.Errorf("no process %d", pid)
	}
	t := kp.Proc.P_starttime
	return fmt.Sprintf("%d.%06d", t.Sec, t.Usec), nil
}

// DetectService reports the logon service that started this process: launchd sets
// XPC_SERVICE_NAME to the job's label (Syre's labels start with dev.syre.).
func DetectService(name func(mechanism string) string) *Service {
	if v := os.Getenv("XPC_SERVICE_NAME"); strings.HasPrefix(v, "dev.syre.") {
		return &Service{Mechanism: Launchd, Name: v}
	}
	return nil
}
