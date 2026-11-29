package running

import (
	"errors"
	"fmt"
	"os"
	"path"
	"strconv"
	"strings"
)

// ProcessStart is pid's start time (/proc/<pid>/stat's starttime, in clock ticks since
// boot), an error when there is no such process or it is a zombie.
func ProcessStart(pid int) (string, error) {
	if pid <= 0 {
		return "", errors.New("no pid")
	}
	raw, err := os.ReadFile("/proc/" + strconv.Itoa(pid) + "/stat")
	if err != nil {
		return "", err
	}
	return parseStat(string(raw))
}

// parseStat reads the state and start time from a /proc/<pid>/stat line. The command
// name (field 2) is in parentheses and may contain spaces and parentheses itself.
func parseStat(stat string) (string, error) {
	i := strings.LastIndexByte(stat, ')')
	if i < 0 {
		return "", errors.New("malformed /proc stat")
	}
	f := strings.Fields(stat[i+1:])
	// f[0] is field 3 (state); starttime is field 22.
	if len(f) < 20 {
		return "", errors.New("malformed /proc stat")
	}
	if f[0] == "Z" || f[0] == "X" {
		return "", fmt.Errorf("process has exited (state %s)", f[0])
	}
	return f[19], nil
}

// DetectService reports the systemd user unit that started this process: systemd sets
// INVOCATION_ID, and the process's cgroup is the unit's, under user@<uid>.service.
func DetectService(name func(mechanism string) string) *Service {
	if os.Getenv("INVOCATION_ID") == "" {
		return nil
	}
	raw, err := os.ReadFile("/proc/self/cgroup")
	if err != nil {
		return nil
	}
	if unit := unitOfCgroup(string(raw)); unit != "" {
		return &Service{Mechanism: Systemd, Name: unit}
	}
	return nil
}

// unitOfCgroup is the user unit in a /proc/self/cgroup listing ("" when the process is
// not in one).
func unitOfCgroup(cgroup string) string {
	for _, line := range strings.Split(cgroup, "\n") {
		parts := strings.SplitN(strings.TrimSpace(line), ":", 3)
		if len(parts) != 3 || !strings.Contains(parts[2], "/user@") {
			continue
		}
		if base := path.Base(parts[2]); strings.HasSuffix(base, ".service") && !strings.HasPrefix(base, "user@") {
			return base
		}
	}
	return ""
}
