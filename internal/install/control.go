package install

import (
	"context"
	"fmt"
	"html"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/BryanSant/syre/internal/running"
)

// ServiceSuffixEnv, when set, is appended to the names of the services syred install
// and syre setup register (the launchd label, systemd unit and Scheduled Task), so a
// test can install a hub and a syred next to a real install without touching it. The
// definitions pass it on, so a hub run by its service installs its syred the same way.
// Only tests set it.
const ServiceSuffixEnv = "SYRE_SERVICE_SUFFIX"

// ServiceSuffix is $SYRE_SERVICE_SUFFIX as a name-safe slug, with its separator:
// "-<slug>" ("" when unset).
func ServiceSuffix() string {
	var b strings.Builder
	for _, r := range strings.ToLower(strings.TrimSpace(os.Getenv(ServiceSuffixEnv))) {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') || r == '-' {
			b.WriteRune(r)
		}
	}
	if s := strings.Trim(b.String(), "-"); s != "" {
		return "-" + s
	}
	return ""
}

// serviceEnv adds $SYRE_SERVICE_SUFFIX to a service definition's environment.
func serviceEnv(env map[string]string) map[string]string {
	if s := ServiceSuffix(); s != "" {
		env[ServiceSuffixEnv] = strings.TrimPrefix(s, "-")
	}
	return env
}

// ServiceControl stops and starts installed logon services for `syre stop`, `syred
// stop` and `syre open` (running.Services). Stopping leaves the service installed.
type ServiceControl struct {
	In *Installer
}

var _ running.Services = ServiceControl{}

// locked runs fn holding the registration lock of the syred instance svc runs (lock.go);
// the hub's service has no such lock.
func (c ServiceControl) locked(ctx context.Context, svc running.Service, op string, fn func() error) error {
	instance, ok := syredInstanceOf(svc)
	if !ok {
		return fn()
	}
	il, err := c.In.lockInstance(ctx, instance, op)
	if err != nil {
		return err
	}
	defer il.release()
	return fn()
}

// Stop implements running.Services. Stopping a syred holds its registration lock, so it
// never interleaves with an install.
func (c ServiceControl) Stop(ctx context.Context, svc running.Service) error {
	return c.locked(ctx, svc, "stop", func() error { return c.stop(ctx, svc) })
}

func (c ServiceControl) stop(ctx context.Context, svc running.Service) error {
	in := c.In
	switch svc.Mechanism {
	case running.Launchd:
		// bootout unloads the job (KeepAlive no longer applies) and waits for it to
		// exit; the plist stays, so launchd loads it again at the next login.
		_, err := in.Runner.Run(ctx, "", "launchctl", "bootout", in.domain()+"/"+svc.Name)
		return err
	case running.Systemd:
		_, err := in.Runner.Run(ctx, "", "systemctl", "--user", "stop", svc.Name)
		return err
	case running.Schtasks:
		// The caller has left the stop marker, which keeps the every-minute keep-alive
		// trigger from starting it again (running.SuppressedByStop).
		_, err := in.Runner.Run(ctx, "", "schtasks", "/End", "/TN", svc.Name)
		return err
	case running.WinSvc:
		return stopWindowsService(ctx, svc.Name)
	}
	return fmt.Errorf("unknown service mechanism %q", svc.Mechanism)
}

// Start implements running.Services. Starting a syred holds its registration lock.
func (c ServiceControl) Start(ctx context.Context, svc running.Service) error {
	return c.locked(ctx, svc, "start", func() error { return c.start(ctx, svc) })
}

func (c ServiceControl) start(ctx context.Context, svc running.Service) error {
	in := c.In
	switch svc.Mechanism {
	case running.Launchd:
		target := in.domain() + "/" + svc.Name
		if _, err := in.Runner.Run(ctx, "", "launchctl", "print", target); err == nil {
			_, err := in.Runner.Run(ctx, "", "launchctl", "kickstart", target)
			return err
		}
		plist := filepath.Join(in.Env.UnitDir, svc.Name+".plist")
		if !fileExists(plist) {
			return fmt.Errorf("%s is no longer installed (no %s)", svc.Name, plist)
		}
		return in.launchdBootstrap(ctx, svc.Name, plist)
	case running.Systemd:
		_, err := in.Runner.Run(ctx, "", "systemctl", "--user", "start", svc.Name)
		return err
	case running.Schtasks:
		_, err := in.Runner.Run(ctx, "", "schtasks", "/Run", "/TN", svc.Name)
		return err
	case running.WinSvc:
		return startWindowsService(ctx, svc.Name)
	}
	return fmt.Errorf("unknown service mechanism %q", svc.Mechanism)
}

// Runs implements running.Services.
func (c ServiceControl) Runs(ctx context.Context, svc running.Service, e running.Entry) bool {
	in := c.In
	switch svc.Mechanism {
	case running.Launchd:
		out, err := in.Runner.Run(ctx, "", "launchctl", "print", in.domain()+"/"+svc.Name)
		if err != nil {
			return false // not loaded: it runs nothing
		}
		m := launchdPIDRe.FindStringSubmatch(out)
		return m != nil && m[1] == strconv.Itoa(e.PID)
	case running.Systemd:
		out, err := in.Runner.Run(ctx, "", "systemctl", "--user", "show", svc.Name, "--property=MainPID")
		if err != nil {
			return false
		}
		return strings.TrimSpace(parseProps(out)["MainPID"]) == strconv.Itoa(e.PID)
	case running.Schtasks:
		q, err := in.Runner.Run(ctx, "", "schtasks", "/Query", "/TN", svc.Name, "/FO", "CSV", "/NH")
		if err != nil {
			return false
		}
		if _, state := parseSchtasksQuery(q, svc.Name); !schtasksStateRunning(state) {
			return false
		}
		def, err := in.Runner.Run(ctx, "", "schtasks", "/Query", "/TN", svc.Name, "/XML")
		return err == nil && taskRunsCommand(def, e.Exe, e.Args)
	case running.WinSvc:
		pid, ok := windowsServicePID(svc.Name)
		return ok && pid == e.PID
	}
	return false
}

// taskRunsCommand reports whether a task definition (schtasks /Query /XML) runs exe
// with args: each appears in its Arguments, ignoring case.
func taskRunsCommand(def, exe string, args []string) bool {
	_, rest, ok := strings.Cut(def, "<Arguments>")
	if !ok || exe == "" {
		return false
	}
	have, _, _ := strings.Cut(rest, "</Arguments>")
	have = strings.ToLower(html.UnescapeString(have))
	for _, w := range append([]string{exe}, args...) {
		if w != "" && !strings.Contains(have, strings.ToLower(w)) {
			return false
		}
	}
	return true
}

// The hub's logon service (`syre setup`), before ServiceSuffix.
const (
	HubServiceName  = "syre-hub"
	HubLaunchdLabel = "dev.syre.hub"
)

// HubServiceNames are the hub service's systemd unit stem and task name, and its
// launchd label.
func HubServiceNames() (name, label string) {
	sfx := ServiceSuffix()
	return HubServiceName + sfx, HubLaunchdLabel + strings.Replace(sfx, "-", ".", 1)
}

// ServiceNameOf is the name of kind's service under mechanism: the hub's, or a syred
// instance's.
func ServiceNameOf(kind, mechanism, instance string) string {
	if kind == running.KindHub {
		name, label := HubServiceNames()
		switch mechanism {
		case running.Launchd:
			return label
		case running.Schtasks:
			return `\` + name
		case running.Systemd:
			return name + ".service"
		}
		return name
	}
	switch mechanism {
	case running.Launchd:
		return LaunchdLabel(instance)
	case running.Systemd:
		return SystemdUnit(instance)
	case running.Schtasks:
		return TaskName(instance)
	}
	return unitBase(instance)
}

// NewStopper returns a running.Stopper for this user's processes and services;
// service commands print to out.
func NewStopper(out io.Writer) (*running.Stopper, error) {
	env, err := DefaultEnv()
	if err != nil {
		return nil, err
	}
	return &running.Stopper{
		Procs:    running.OSProcs{},
		Services: NewServiceControl(env, out),
		// A task or a Windows service cannot tell its process its name (and a task's
		// environment lacks $SYRE_SERVICE_SUFFIX): name it as this command sees it.
		ServiceOf: func(e running.Entry) *running.Service {
			if e.Service == nil {
				return nil
			}
			s := *e.Service
			if s.Mechanism == running.Schtasks || s.Mechanism == running.WinSvc {
				s.Name = ServiceNameOf(e.Kind, s.Mechanism, e.Instance)
			}
			return &s
		},
	}, nil
}

// NewServiceControl is ServiceControl for env, running the real commands.
func NewServiceControl(env Env, out io.Writer) ServiceControl {
	return ServiceControl{In: &Installer{Runner: ExecRunner{}, Env: env, Out: out}}
}
