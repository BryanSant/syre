package setup

import (
	"context"
	"os"
	"runtime"
	"strings"
	"time"

	"github.com/BryanSant/syre/internal/install"
	"github.com/BryanSant/syre/internal/running"
)

// SystemSyred manages this machine's default syred instance with internal/install and
// the installed syred binary.
type SystemSyred struct {
	Installer *install.Installer
	Runner    install.Runner
	// Exe is the installed syred; Hostname names the instance the way the hub does
	// (`syred install --name <hostname>` is the default instance).
	Exe      string
	Hostname string
}

// Status implements Syred.
func (s SystemSyred) Status(ctx context.Context) (SyredStatus, error) {
	st, err := s.Installer.Status(ctx, "")
	if err != nil {
		return SyredStatus{DefinitionPath: st.DefinitionPath, LogPath: st.LogPath}, err
	}
	out := SyredStatus{DefinitionPath: st.DefinitionPath, Installed: st.Installed, Running: st.Running, Detail: st.Detail, LogPath: st.LogPath}
	if !st.Installed {
		return out, nil
	}
	var def string
	if runtime.GOOS == "windows" {
		def, _ = s.Runner.Run(ctx, "", "schtasks", "/Query", "/TN", st.Name, "/XML")
	} else if b, err := os.ReadFile(st.DefinitionPath); err == nil {
		def = string(b)
	}
	exe := s.Exe
	if runtime.GOOS == "windows" {
		def, exe = strings.ToLower(def), strings.ToLower(exe)
	}
	out.Current = strings.Contains(def, exe)
	return out, nil
}

// Failure implements Syred.
func (s SystemSyred) Failure(since time.Time) (running.Failure, bool) {
	return running.LastFailure(running.OSProcs{}, s.Installer.Env.ConfigDir, running.KindSyred, install.InstanceFor(s.Hostname, s.Hostname), since)
}

// Install implements Syred.
func (s SystemSyred) Install(ctx context.Context) error {
	out, err := s.Runner.Run(ctx, "", s.Exe, "install", "--name", s.Hostname)
	if err != nil {
		return err
	}
	s.echo(out)
	return nil
}

// Unregister implements Syred.
func (s SystemSyred) Unregister(ctx context.Context) error {
	return s.Installer.Uninstall(ctx, "")
}

// Purge implements Syred.
func (s SystemSyred) Purge(ctx context.Context) error {
	if _, err := os.Stat(s.Exe); err != nil {
		return s.Installer.Uninstall(ctx, "")
	}
	out, err := s.Runner.Run(ctx, "", s.Exe, "uninstall", "--name", s.Hostname)
	s.echo(out)
	return err
}

func (s SystemSyred) echo(out string) {
	if s.Installer.Out != nil {
		_, _ = s.Installer.Out.Write([]byte(indent(out)))
	}
}
