package install

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/BryanSant/syre/internal/running"
)

// A POSIX host without a systemd user manager (a container, WSL without systemd) runs
// syred detached, with no service manager: the SSH bootstrap writes its config to
// <home>/<NohupBase>.toml and runs `syred start-detached --config <that file>`, which
// (re)starts it here, under the same registration lock as every install, so two
// bootstraps (or a bootstrap and an uninstall) never interleave their end-and-start.

// IsNohupConfig reports whether path is a detached daemon's config (NohupBase).
func IsNohupConfig(path string) bool {
	base := filepath.Base(path)
	return strings.HasPrefix(base, nohupPrefix) && filepath.Ext(base) == ".toml"
}

// StartDetached (re)starts the detached daemon of configPath, a NohupBase config, with
// the syred binary exe: it ends the one running from that config (SIGTERM), waits until
// it is gone (ended.go), and starts `exe run -c configPath` in its own session, logging
// to <base>.log and recording its pid in <base>.pid next to the config.
func (in *Installer) StartDetached(ctx context.Context, exe, configPath string) error {
	if !filepath.IsAbs(exe) || !filepath.IsAbs(configPath) {
		return fmt.Errorf("syred binary %q and config %q must be absolute paths", exe, configPath)
	}
	if !IsNohupConfig(configPath) {
		return fmt.Errorf("%s is not a detached daemon's config (%s<name>.toml)", configPath, nohupPrefix)
	}
	if _, err := os.Stat(configPath); err != nil {
		return err
	}
	stem := strings.TrimSuffix(configPath, ".toml")
	il, err := in.lockRegistration(ctx, filepath.Base(stem), "start")
	if err != nil {
		return err
	}
	defer il.release()
	olds := detachedDaemons(in.Env.ConfigDir, configPath)
	for _, e := range olds {
		if err := terminate(e.PID); err != nil {
			return fmt.Errorf("end the running syred (pid %d): %w", e.PID, err)
		}
	}
	if err := in.waitDaemonsGone(ctx, olds); err != nil {
		return err
	}
	pid, err := spawnLogged(stem+".log", exe, "run", "-c", configPath)
	if err != nil {
		return fmt.Errorf("start syred: %w", err)
	}
	if err := os.WriteFile(stem+".pid", []byte(fmt.Sprintf("%d\n", pid)), 0o600); err != nil {
		return err
	}
	in.printf("Started syred (pid %d) from %s; logs: %s\n", pid, configPath, stem+".log")
	return nil
}

// detachedDaemons are the running syred processes of home started by hand or detached
// (no service) from configPath.
func detachedDaemons(home, configPath string) []running.Entry {
	var out []running.Entry
	for _, e := range running.List(home, running.KindSyred) {
		if e.Service != nil || e.PID == os.Getpid() || !runsConfig(e.Args, configPath) {
			continue
		}
		if start, err := running.ProcessStart(e.PID); err == nil && start == e.Start {
			out = append(out, e)
		}
	}
	return out
}

// runsConfig reports whether a `syred run` command line (after the binary) reads path.
func runsConfig(args []string, path string) bool {
	for i, a := range args {
		switch {
		case (a == "-c" || a == "--config") && i+1 < len(args) && running.SameFile(args[i+1], path):
			return true
		case strings.HasPrefix(a, "--config=") && running.SameFile(strings.TrimPrefix(a, "--config="), path),
			strings.HasPrefix(a, "-c=") && running.SameFile(strings.TrimPrefix(a, "-c="), path):
			return true
		}
	}
	return false
}

// NohupStartCmd is the POSIX shell command a bootstrap runs to (re)start the detached
// daemon of the config it wrote to ~/.syre/<base>.toml (base: NohupBase): `syred
// start-detached` (StartDetached), so the start holds the registration lock.
func NohupStartCmd(exe, base string) string {
	return "'" + strings.ReplaceAll(exe, "'", `'\''`) + `' start-detached --config "$HOME/.syre/` + base + `.toml"`
}
