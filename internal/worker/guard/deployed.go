package guard

import (
	"bufio"
	"bytes"
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

// Deployed services (docs/design/guardrails.md, "Deployed services"). Services syred
// deploys (internal/worker/deploy) run as systemd user units in their own slice,
// syre-deploys.slice, beside the worker slice that holds agent sessions' scopes and never
// in it. The guard never makes them sessions, so the watchdog never sheds one, the
// worker slice's MemoryHigh and swap cap never bind them, its PSI never counts them, and
// the stale-scope sweep never stops one. Their processes are not syred's descendants
// (the user's systemd starts them), so the load split counts them as other load, which
// is what admission sees; DeployedPIDs names them so that stays true whatever their
// ancestry.

const (
	// DeploySlice is the slice deployed services run in.
	DeploySlice = "syre-deploys.slice"
	// DeployUnitPrefix starts every deployed service's unit name:
	// syre-deploy-<project>.<environment>.<service>.service.
	DeployUnitPrefix = "syre-deploy-"
)

// IsDeployUnit reports whether unit is a deployed service's unit (a .service, never a
// session's .scope).
func IsDeployUnit(unit string) bool {
	return strings.HasPrefix(unit, DeployUnitPrefix) && strings.HasSuffix(unit, ".service")
}

// deploySliceDir is the deploy slice's cgroup directory for uid's user manager under a
// cgroup v2 root.
func deploySliceDir(root string, uid int) string {
	u := strconv.Itoa(uid)
	return filepath.Join(root, "user.slice", "user-"+u+".slice", "user@"+u+".service", DeploySlice)
}

// cgroupProcs lists the processes in dir and every cgroup below it (nil when dir does
// not exist: nothing is deployed). A cgroup that goes away during the walk is skipped:
// its processes are gone too.
func cgroupProcs(dir string) map[int]bool {
	var out map[int]bool
	var walk func(dir string)
	walk = func(dir string) {
		if raw, err := os.ReadFile(filepath.Join(dir, "cgroup.procs")); err == nil {
			sc := bufio.NewScanner(bytes.NewReader(raw))
			for sc.Scan() {
				if pid, err := strconv.Atoi(strings.TrimSpace(sc.Text())); err == nil && pid > 0 {
					if out == nil {
						out = map[int]bool{}
					}
					out[pid] = true
				}
			}
		}
		entries, err := os.ReadDir(dir)
		if err != nil {
			return
		}
		for _, e := range entries {
			if e.IsDir() {
				walk(filepath.Join(dir, e.Name()))
			}
		}
	}
	walk(dir)
	return out
}
