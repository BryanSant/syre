package main

import (
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"syscall"

	"github.com/BryanSant/syre/internal/running"
	"github.com/BryanSant/syre/internal/setup"
)

// appProcesses are this user's app windows of home: the processes that run the host
// `syre app` writes to <home>/app/syre-app (and execs), the current file or one a
// newer build replaced.
func appProcesses(home, _ string) []setup.Proc {
	host := filepath.Join(home, "app", "syre-app")
	ents, err := os.ReadDir("/proc")
	if err != nil {
		return nil
	}
	uid := os.Getuid()
	var out []setup.Proc
	for _, d := range ents {
		pid, err := strconv.Atoi(d.Name())
		if err != nil || pid == os.Getpid() {
			continue
		}
		dir := filepath.Join("/proc", d.Name())
		if fi, err := os.Stat(dir); err != nil {
			continue
		} else if st, ok := fi.Sys().(*syscall.Stat_t); !ok || int(st.Uid) != uid {
			continue
		}
		exe, err := os.Readlink(filepath.Join(dir, "exe"))
		if err != nil || (exe != host && exe != host+" (deleted)") {
			continue
		}
		start, err := running.ProcessStart(pid)
		if err != nil {
			continue
		}
		out = append(out, setup.Proc{PID: pid, Start: start, What: "the Syre app window (syre-app)"})
	}
	return out
}

// quitAppProcess asks the app to quit with SIGTERM: the host has no other channel a
// process outside it can use (its socket only brings the window forward).
func quitAppProcess(_ string, p setup.Proc) error {
	return ignoreGone(syscall.Kill(p.PID, syscall.SIGTERM))
}

func ignoreGone(err error) error {
	if errors.Is(err, syscall.ESRCH) {
		return nil
	}
	return err
}
