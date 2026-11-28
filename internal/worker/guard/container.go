package guard

import (
	"context"
	"log/slog"
	"os/exec"
	"strconv"
	"strings"
	"time"
)

// containerTimeout bounds one runtime command the guard runs (inspect, pause, kill, rm).
const containerTimeout = 20 * time.Second

// runtimeCmd runs the container runtime with args and returns its trimmed stdout.
func runtimeCmd(ref *ContainerRef, args ...string) (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), containerTimeout)
	defer cancel()
	out, err := exec.CommandContext(ctx, ref.Path, args...).Output()
	return strings.TrimSpace(string(out)), err
}

// removeArgs removes the container whether it is running, stopped or already gone.
func removeArgs(ref *ContainerRef) []string {
	if ref.Runtime == "podman" {
		return []string{"rm", "--force", "--ignore", "--time", "0", ref.Name}
	}
	return []string{"rm", "--force", ref.Name}
}

// removeContainer deletes a released session's container. `run --rm` normally does it;
// a shed (the whole tree killed at once, the runtime's monitor included) or a crash of
// the runtime client can leave the container behind.
func removeContainer(ref *ContainerRef, logger *slog.Logger) {
	if ref == nil || ref.Path == "" || ref.Name == "" {
		return
	}
	if _, err := runtimeCmd(ref, removeArgs(ref)...); err != nil && ref.Runtime == "podman" {
		logger.Debug("guardrails: container remove failed", "container", ref.Name, "err", err)
	}
}

// containerPID is the container's init process on the host (0 when not running).
func containerPID(ref *ContainerRef) int {
	if ref == nil {
		return 0
	}
	out, err := runtimeCmd(ref, "inspect", "--format", "{{.State.Pid}}", ref.Name)
	if err != nil {
		return 0
	}
	pid, _ := strconv.Atoi(out)
	return max(pid, 0)
}
