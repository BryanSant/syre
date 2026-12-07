package install

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"

	"github.com/BryanSant/syre/internal/running"
)

// LogonService is a per-user logon service other than a syred instance: the hub that
// `syre setup` registers (SYR-14MKP). It uses the same mechanisms as syred: a systemd
// user unit, a LaunchAgent, or a hidden logon Scheduled Task.
type LogonService struct {
	// Name is the systemd unit stem, Task Scheduler task name and record file stem,
	// e.g. "syre-hub".
	Name string
	// Label is the launchd label, e.g. "dev.syre.hub".
	Label string
	// Description is the unit description / task description.
	Description string
	// Argv is the absolute program path and its arguments.
	Argv []string
	// WorkDir is the working directory ("" leaves the home directory).
	WorkDir string
	// LogPath is where launchd sends stdout and stderr (macOS). Linux logs to the
	// journal; on Windows the program itself must write its log (conhost --headless
	// discards the console).
	LogPath string
	// NoLinger skips `loginctl enable-linger` on Linux.
	NoLinger bool
	// TerminalExit, when not 0, is the exit status after which the service manager does
	// not start the program again (the hub's running.ExitRefused). systemd honours it
	// (RestartPreventExitStatus); launchd cannot express it (the hub unloads its own
	// job), and the Windows task's keep-alive fires anyway (the hub declines at once).
	TerminalExit int
	// Home is the Syre home of the hub it runs: installing the service starts it, so it
	// removes the hub's stop marker there (`syre stop`; on Windows the marker would make
	// the task's hub exit at once).
	Home string
}

// LogonServiceState is what LogonServiceStatus found.
type LogonServiceState struct {
	// DefinitionPath is the unit file, plist or task name.
	DefinitionPath string
	// Installed: the definition exists (and, on Windows, the task is registered).
	Installed bool
	// Current: the installed definition is the one LogonServiceDefinition renders now.
	Current bool
	// Running: the service is running now.
	Running bool
	Detail  string
}

// serviceGOOS is the OS the service functions target: GOOS when set (tests), else the
// running one.
func (in *Installer) serviceGOOS() string {
	if in.GOOS != "" {
		return in.GOOS
	}
	return runtime.GOOS
}

// hubTaskStartBoundary is the fixed start of a LogonService task's every-minute keep-alive
// trigger: in the past, so the first firing is due at once, and fixed, so rendering the
// same definition twice gives the same bytes (setup compares them to stay a no-op).
const hubTaskStartBoundary = "2024-01-01T00:00:00"

// LogonServiceDefinition renders def for this OS: the file path (task name on Windows) and
// the definition content.
func (in *Installer) LogonServiceDefinition(def LogonService) (string, []byte, error) {
	if len(def.Argv) == 0 || !isAbsAnyOS(def.Argv[0]) {
		return "", nil, fmt.Errorf("service %s: program path %q is not absolute", def.Name, firstOr(def.Argv))
	}
	env := serviceEnv(map[string]string{})
	if in.Env.PATH != "" {
		env["PATH"] = in.Env.PATH
	}
	work := def.WorkDir
	if work == "" {
		work = in.Env.Home
	}
	switch in.serviceGOOS() {
	case "linux":
		unit := RenderUnit(def.Description, def.Argv, env, work, def.TerminalExit)
		unit = bytes.Replace(unit, []byte("`syred install`; remove with `syred uninstall`"),
			[]byte("`syre setup`; remove with `syre uninstall`"), 1)
		return filepath.Join(in.Env.UnitDir, def.Name+".service"), unit, nil
	case "darwin":
		return filepath.Join(in.Env.UnitDir, def.Label+".plist"),
			RenderPlist(def.Label, def.Argv, env, work, def.LogPath), nil
	case "windows":
		if in.Env.UserSID == "" {
			return "", nil, fmt.Errorf("current user SID unknown")
		}
		s := schtasksBackend{}
		args := append([]string{"--headless"}, def.Argv...)
		xml := RenderTaskXML(TaskXMLParams{
			URI:           `\` + def.Name,
			Description:   def.Description,
			UserSID:       in.Env.UserSID,
			Command:       s.conhost(in),
			Arguments:     WindowsJoinArgs(args),
			WorkDir:       work,
			StartBoundary: hubTaskStartBoundary,
			LogonType:     TaskLogonInteractive,
		})
		xml = strings.Replace(xml, "<Author>syred install</Author>", "<Author>syre setup</Author>", 1)
		return `\` + def.Name, []byte(xml), nil
	}
	return "", nil, fmt.Errorf("services are not supported on %s", in.serviceGOOS())
}

// taskRecordPath is where the rendered task XML is kept on Windows, so a later setup
// can tell whether the registered task is current without parsing schtasks output.
func (in *Installer) taskRecordPath(def LogonService) string {
	return filepath.Join(in.Env.ConfigDir, def.Name+".task.xml")
}

// LogonServiceStatus reports whether def is installed, current and running.
func (in *Installer) LogonServiceStatus(ctx context.Context, def LogonService) (LogonServiceState, error) {
	path, want, err := in.LogonServiceDefinition(def)
	if err != nil {
		return LogonServiceState{}, err
	}
	st := LogonServiceState{DefinitionPath: path}
	switch in.serviceGOOS() {
	case "linux":
		have, err := os.ReadFile(path)
		st.Installed = err == nil
		st.Current = st.Installed && bytes.Equal(have, want)
		if !st.Installed {
			return st, nil
		}
		out, _ := in.Runner.Run(ctx, "", "systemctl", "--user", "show", def.Name+".service",
			"--property=ActiveState,SubState,UnitFileState")
		props := parseProps(out)
		st.Running = props["ActiveState"] == "active"
		if props["UnitFileState"] != "enabled" {
			st.Current = false
		}
		st.Detail = fmt.Sprintf("%s (%s), %s", props["ActiveState"], props["SubState"], props["UnitFileState"])
	case "darwin":
		have, err := os.ReadFile(path)
		st.Installed = err == nil
		st.Current = st.Installed && bytes.Equal(have, want)
		out, err := in.Runner.Run(ctx, "", "launchctl", "print", in.domain()+"/"+def.Label)
		if err != nil {
			st.Detail = "not loaded"
			st.Current = false
			return st, nil //nolint:nilerr // launchctl print fails when the job is not loaded
		}
		if m := launchdStateRe.FindStringSubmatch(out); m != nil {
			st.Detail = "state " + m[1]
			st.Running = m[1] == "running"
		}
	case "windows":
		out, err := in.Runner.Run(ctx, "", "schtasks", "/Query", "/TN", path, "/FO", "CSV", "/NH")
		if err != nil {
			return st, nil //nolint:nilerr // schtasks /Query fails when there is no task
		}
		st.Installed = true
		if _, state := parseSchtasksQuery(out, path); state != "" {
			st.Detail = state
			st.Running = schtasksStateRunning(state)
		}
		have, err := os.ReadFile(in.taskRecordPath(def))
		st.Current = err == nil && bytes.Equal(have, want)
	}
	return st, nil
}

// InstallLogonService writes def, enables it at logon and (re)starts it. A hub of
// def.Home that runs (under this service, or started by hand or by `syre open`) is
// stopped first, and the new one starts only once it has exited (replaceHubs).
func (in *Installer) InstallLogonService(ctx context.Context, def LogonService) error {
	path, content, err := in.LogonServiceDefinition(def)
	if err != nil {
		return err
	}
	running.ClearStopped(def.Home, running.KindHub)
	switch in.serviceGOOS() {
	case "linux":
		sb := systemdBackend{}
		if err := sb.checkUserManager(ctx, in); err != nil {
			return err
		}
		if err := writeFile(path, content, 0o644); err != nil {
			return fmt.Errorf("write %s: %w", path, err)
		}
		in.printf("Wrote systemd user unit %s\n", path)
		unit := def.Name + ".service"
		if _, err := in.Runner.Run(ctx, "", "systemctl", "--user", "daemon-reload"); err != nil {
			return err
		}
		if _, err := in.Runner.Run(ctx, "", "systemctl", "--user", "enable", unit); err != nil {
			return err
		}
		if err := in.replaceHubs(ctx, def, running.Service{Mechanism: running.Systemd, Name: unit}, func() {
			_, _ = in.Runner.Run(ctx, "", "systemctl", "--user", "stop", unit)
		}); err != nil {
			return err
		}
		if _, err := in.Runner.Run(ctx, "", "systemctl", "--user", "start", unit); err != nil {
			return err
		}
		in.printf("Enabled and started %s; logs: journalctl --user -u %s -f\n", unit, unit)
		if !def.NoLinger {
			sb.enableLinger(ctx, in)
		}
	case "darwin":
		if def.LogPath != "" {
			if err := mkdirAll(filepath.Dir(def.LogPath)); err != nil {
				return err
			}
		}
		// bootout can return before the job's process has exited: wait for it.
		if err := in.replaceHubs(ctx, def, running.Service{Mechanism: running.Launchd, Name: def.Label}, func() {
			_, _ = in.Runner.Run(ctx, "", "launchctl", "bootout", in.domain()+"/"+def.Label)
		}); err != nil {
			return err
		}
		if err := writeFile(path, content, 0o644); err != nil {
			return fmt.Errorf("write %s: %w", path, err)
		}
		in.printf("Wrote LaunchAgent %s\n", path)
		if err := in.launchdBootstrap(ctx, def.Label, path); err != nil {
			return fmt.Errorf("load LaunchAgent: %w", err)
		}
		in.printf("Loaded %s into %s\n", def.Label, in.domain())
	case "windows":
		s := schtasksBackend{}
		if !fileExists(s.conhost(in)) {
			return fmt.Errorf("%s not found: the hidden logon task needs conhost.exe --headless (Windows 10 1809 or later)", s.conhost(in))
		}
		staging := filepath.Join(in.Env.ConfigDir, def.Name+".task-utf16.xml")
		if err := writeFile(staging, EncodeUTF16(string(content)), 0o644); err != nil {
			return fmt.Errorf("write %s: %w", staging, err)
		}
		defer func() { _, _ = removeFile(staging) }()
		// /End only ends the task's conhost; the hub notices and shuts down a moment
		// later, holding its port until then: wait for it. The task stays disabled until
		// the new definition is registered, so its keep-alive trigger cannot start a hub
		// meanwhile (ended.go).
		hold, err := in.disableTask(ctx, path)
		if err != nil {
			return err
		}
		defer hold.release(ctx)
		if err := in.replaceHubs(ctx, def, running.Service{Mechanism: running.Schtasks, Name: path}, func() {
			_, _ = in.Runner.Run(ctx, "", "schtasks", "/End", "/TN", path)
		}); err != nil {
			return err
		}
		if _, err := in.Runner.Run(ctx, "", "schtasks", "/Create", "/TN", path, "/XML", staging, "/F"); err != nil {
			return fmt.Errorf("register scheduled task: %w", err)
		}
		hold.reregistered()
		if err := writeFile(in.taskRecordPath(def), content, 0o644); err != nil {
			return err
		}
		in.printf("Registered scheduled task %s (at logon of the current user, hidden, not elevated)\n", path)
		if _, err := in.Runner.Run(ctx, "", "schtasks", "/Run", "/TN", path); err != nil {
			return fmt.Errorf("start scheduled task: %w", err)
		}
		in.printf("Started %s\n", path)
	default:
		return fmt.Errorf("services are not supported on %s", in.serviceGOOS())
	}
	return nil
}

// RemoveLogonService stops def and removes its definition. A missing service is not an error.
func (in *Installer) RemoveLogonService(ctx context.Context, def LogonService) error {
	path, _, err := in.LogonServiceDefinition(def)
	if err != nil {
		return err
	}
	switch in.serviceGOOS() {
	case "linux":
		unit := def.Name + ".service"
		if fileExists(path) {
			_, _ = in.Runner.Run(ctx, "", "systemctl", "--user", "disable", "--now", unit)
		}
		removed, err := removeFile(path)
		if err != nil {
			return fmt.Errorf("remove %s: %w", path, err)
		}
		if removed {
			in.printf("Stopped and removed %s\n", path)
			_, _ = in.Runner.Run(ctx, "", "systemctl", "--user", "daemon-reload")
			_, _ = in.Runner.Run(ctx, "", "systemctl", "--user", "reset-failed", unit)
		}
	case "darwin":
		if _, err := in.Runner.Run(ctx, "", "launchctl", "bootout", in.domain()+"/"+def.Label); err == nil {
			in.printf("Stopped and unloaded %s\n", def.Label)
		}
		removed, err := removeFile(path)
		if err != nil {
			return fmt.Errorf("remove %s: %w", path, err)
		}
		if removed {
			in.printf("Removed %s\n", path)
		}
	case "windows":
		if err := in.endAndDeleteTask(ctx, path); err != nil {
			return err
		}
		_, _ = removeFile(in.taskRecordPath(def))
	}
	return nil
}

func parseProps(out string) map[string]string {
	props := map[string]string{}
	for _, line := range strings.Split(out, "\n") {
		if k, v, ok := strings.Cut(strings.TrimSpace(line), "="); ok {
			props[k] = v
		}
	}
	return props
}

// isAbsAnyOS reports an absolute path of any OS (a service may be rendered for another
// GOOS than the host's, as setup's tests do).
func isAbsAnyOS(p string) bool {
	return strings.HasPrefix(p, "/") || isWindowsAbs(p) || filepath.IsAbs(p)
}

func firstOr(s []string) string {
	if len(s) == 0 {
		return ""
	}
	return s[0]
}

// replaceHubs stops every running hub of def.Home and waits until they have all exited,
// so the hub the service starts next can bind the port and open the database. stop is
// the mechanism's own stop of the hub svc runs; a hub started any other way is asked to
// stop directly (ended.go). The service must not be able to start a hub again until the
// install starts the new one (disableTask); a hub that runs once the wait is over
// started meanwhile, some other way, and the install fails, naming it.
func (in *Installer) replaceHubs(ctx context.Context, def LogonService, svc running.Service, stop func()) error {
	olds := liveRecords(def.Home, running.KindHub, nil)
	stop()
	in.endOthers(olds, svc)
	if err := in.waitHubsGone(ctx, olds); err != nil {
		return err
	}
	if late := newcomers(liveRecords(def.Home, running.KindHub, nil), olds); len(late) > 0 {
		return fmt.Errorf("a hub (pid %d, %s) started while the previous one was being replaced, and it competes for the port and the database the new one needs; end it (syre stop, or kill pid %d) and run syre setup again",
			late[0].PID, startedBy(late[0]), late[0].PID)
	}
	return nil
}
