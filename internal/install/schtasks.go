package install

import (
	"bytes"
	"context"
	"encoding/xml"
	"fmt"
	"path/filepath"
	"strings"
	"time"
	"unicode/utf16"

	"github.com/BryanSant/syre/internal/running"
)

// schtasksBackend registers a Task Scheduler task that runs syred as the current user.
// Which kind depends on whether the install runs elevated (SYR-224K5):
//
//   - Elevated (an administrator over SSH, which is the hub's bootstrap, or an elevated
//     terminal): LogonType S4U, "run whether the user is logged on or not" with no stored
//     password. It runs in session 0 (no desktop) at startup, at logon and every minute,
//     so a headless machine starts syred after a reboot with nobody signed in, and
//     `schtasks /Run` starts it over SSH. S4U has no network credentials (SMB/Kerberos;
//     HTTPS is unaffected). Creating an S4U task needs elevation, and running one needs
//     the batch logon right, which Administrators have and standard users do not. Verified
//     on Windows 11: claude, grok and copilot authenticate under S4U (their logins are
//     plain files, not DPAPI or Credential Manager).
//   - Not elevated: LogonType InteractiveToken, at the user's logon in their interactive
//     session (no stored password, full access to Credential Manager and DPAPI), with a
//     limited token. It only runs while the user is signed in.
//
// A console program started by Task Scheduler in an interactive session gets a visible
// console window (on Windows 11 possibly a Windows Terminal tab). To avoid it, the task
// runs `conhost.exe --headless syred.exe run ...`: conhost is itself a GUI-subsystem
// program, so starting it shows nothing, and in headless mode it hosts a console for
// syred without ever creating a window. syred still has a real console, so the
// git and agent CLI child processes it starts inherit that hidden console instead of
// each popping up a window of their own (which is what a windowsgui build of syred
// would cause). Default-terminal delegation to Windows Terminal does not apply because
// conhost is launched explicitly.
//
// conhost --headless exits 0 whatever syred's exit code was, so Task Scheduler's
// RestartOnFailure never sees a failure. Instead a second trigger fires every minute,
// indefinitely, from install time on, with MultipleInstancesPolicy IgnoreNew: while
// syred runs each firing is ignored, and if it has exited the next one starts it
// again. (A repetition on the logon trigger itself would only begin at the next logon.)
// For an InteractiveToken task, like the logon trigger, it only runs while the user is
// logged on.
type schtasksBackend struct{}

// TaskLogon is a Task Scheduler principal's LogonType, as the task XML names it.
type TaskLogon string

// Task Scheduler logon types syred registers.
const (
	TaskLogonS4U         TaskLogon = "S4U"
	TaskLogonInteractive TaskLogon = "InteractiveToken"
)

// HeadlessHint tells a user whose syred is a logon task how to have it start with
// nobody signed in.
const HeadlessHint = "For headless use (start with nobody signed in), run `syred install` again from an elevated terminal (Run as administrator) or over SSH as an administrator, which registers an S4U task, or use `syred install --service`."

// TaskName is the Task Scheduler task name of an instance (in the root folder, where a
// standard user may create tasks).
func TaskName(instance string) string { return `\` + unitBase(instance) + ServiceSuffix() }

// TaskXMLParams are the inputs to RenderTaskXML.
type TaskXMLParams struct {
	URI         string
	Description string
	UserSID     string
	Command     string
	Arguments   string
	WorkDir     string
	// StartBoundary is the local time (2006-01-02T15:04:05) the every-minute
	// keep-alive trigger starts from.
	StartBoundary string
	// LogonType is TaskLogonS4U (runs whether or not the user is signed in, with a boot
	// trigger as well) or TaskLogonInteractive ("" means interactive).
	LogonType TaskLogon
}

// RenderTaskXML renders the Task Scheduler definition (UTF-8 text; see EncodeUTF16 for
// what schtasks reads).
func RenderTaskXML(p TaskXMLParams) string {
	esc := func(s string) string {
		var e bytes.Buffer
		_ = xml.EscapeText(&e, []byte(s))
		return e.String()
	}
	logon := p.LogonType
	if logon == "" {
		logon = TaskLogonInteractive
	}
	boot := ""
	if logon == TaskLogonS4U {
		boot = `
    <BootTrigger>
      <Enabled>true</Enabled>
    </BootTrigger>`
	}
	work := ""
	if p.WorkDir != "" {
		work = "\n      <WorkingDirectory>" + esc(p.WorkDir) + "</WorkingDirectory>"
	}
	return `<?xml version="1.0" encoding="UTF-16"?>
<Task version="1.2" xmlns="http://schemas.microsoft.com/windows/2004/02/mit/task">
  <RegistrationInfo>
    <Author>syred install</Author>
    <Description>` + esc(p.Description) + `</Description>
    <URI>` + esc(p.URI) + `</URI>
  </RegistrationInfo>
  <Triggers>` + boot + `
    <LogonTrigger>
      <Enabled>true</Enabled>
      <UserId>` + esc(p.UserSID) + `</UserId>
    </LogonTrigger>
    <TimeTrigger>
      <Enabled>true</Enabled>
      <StartBoundary>` + esc(p.StartBoundary) + `</StartBoundary>
      <Repetition>
        <Interval>PT1M</Interval>
        <StopAtDurationEnd>false</StopAtDurationEnd>
      </Repetition>
    </TimeTrigger>
  </Triggers>
  <Principals>
    <Principal id="Author">
      <UserId>` + esc(p.UserSID) + `</UserId>
      <LogonType>` + string(logon) + `</LogonType>
      <RunLevel>LeastPrivilege</RunLevel>
    </Principal>
  </Principals>
  <Settings>
    <MultipleInstancesPolicy>IgnoreNew</MultipleInstancesPolicy>
    <DisallowStartIfOnBatteries>false</DisallowStartIfOnBatteries>
    <StopIfGoingOnBatteries>false</StopIfGoingOnBatteries>
    <AllowHardTerminate>true</AllowHardTerminate>
    <StartWhenAvailable>true</StartWhenAvailable>
    <RunOnlyIfNetworkAvailable>false</RunOnlyIfNetworkAvailable>
    <IdleSettings>
      <StopOnIdleEnd>false</StopOnIdleEnd>
      <RestartOnIdle>false</RestartOnIdle>
    </IdleSettings>
    <AllowStartOnDemand>true</AllowStartOnDemand>
    <Enabled>true</Enabled>
    <Hidden>true</Hidden>
    <RunOnlyIfIdle>false</RunOnlyIfIdle>
    <WakeToRun>false</WakeToRun>
    <ExecutionTimeLimit>PT0S</ExecutionTimeLimit>
    <Priority>5</Priority>
    <RestartOnFailure>
      <Interval>PT1M</Interval>
      <Count>999</Count>
    </RestartOnFailure>
  </Settings>
  <Actions Context="Author">
    <Exec>
      <Command>` + esc(p.Command) + `</Command>
      <Arguments>` + esc(p.Arguments) + `</Arguments>` + work + `
    </Exec>
  </Actions>
</Task>
`
}

// EncodeUTF16 encodes s as UTF-16LE with a byte order mark, the encoding schtasks
// /Create /XML expects (it rejects some UTF-8 files).
func EncodeUTF16(s string) []byte {
	s = strings.ReplaceAll(s, "\r\n", "\n")
	s = strings.ReplaceAll(s, "\n", "\r\n")
	u := utf16.Encode([]rune(s))
	out := make([]byte, 2, 2+2*len(u))
	out[0], out[1] = 0xFF, 0xFE
	for _, c := range u {
		out = append(out, byte(c), byte(c>>8))
	}
	return out
}

// WindowsJoinArgs quotes argv for CreateProcess the way the Microsoft C runtime parses
// it (the same rules as syscall.EscapeArg, available here on every GOOS for tests).
func WindowsJoinArgs(args []string) string {
	parts := make([]string, len(args))
	for i, a := range args {
		parts[i] = windowsEscapeArg(a)
	}
	return strings.Join(parts, " ")
}

func windowsEscapeArg(s string) string {
	if s == "" {
		return `""`
	}
	if !strings.ContainsAny(s, " \t\"") {
		return s
	}
	var b strings.Builder
	b.WriteByte('"')
	slashes := 0
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch c {
		case '\\':
			slashes++
		case '"':
			for ; slashes > 0; slashes-- {
				b.WriteByte('\\')
			}
			b.WriteByte('\\')
		default:
			slashes = 0
		}
		b.WriteByte(c)
	}
	for ; slashes > 0; slashes-- {
		b.WriteByte('\\')
	}
	b.WriteByte('"')
	return b.String()
}

func (schtasksBackend) conhost(in *Installer) string {
	root := in.Env.SystemRoot
	if root == "" {
		root = `C:\Windows`
	}
	return root + `\System32\conhost.exe`
}

func (s schtasksBackend) params(in *Installer, spec Spec) TaskXMLParams {
	args := append([]string{"--headless", spec.Exe}, runArgs(in.ConfigPath(spec.Instance), spec.ExtraArgs, in.LogPath(spec.Instance))...)
	when := "started at logon"
	if s.logonType(in) == TaskLogonS4U {
		when = "started at boot and logon whether or not the user is signed in"
	}
	desc := "Syre worker daemon (syred), " + when + " by `syred install`."
	if spec.Instance != "" {
		desc = "Syre worker daemon (syred, " + spec.Instance + "), " + when + " by `syred install`."
	}
	return TaskXMLParams{
		URI:         TaskName(spec.Instance),
		Description: desc,
		UserSID:     in.Env.UserSID,
		Command:     s.conhost(in),
		Arguments:   WindowsJoinArgs(args),
		WorkDir:     in.Env.Home,
		// A minute in the past, so the first keep-alive firing is due at once.
		StartBoundary: time.Now().Add(-time.Minute).Format("2006-01-02T15:04:05"),
		LogonType:     s.logonType(in),
	}
}

// logonType is S4U when the install runs elevated (only then may it register one),
// else InteractiveToken.
func (schtasksBackend) logonType(in *Installer) TaskLogon {
	if in.Env.Elevated {
		return TaskLogonS4U
	}
	return TaskLogonInteractive
}

func (s schtasksBackend) render(in *Installer, spec Spec) (string, []byte, error) {
	if in.Env.UserSID == "" {
		return "", nil, fmt.Errorf("current user SID unknown")
	}
	return TaskName(spec.Instance), []byte(RenderTaskXML(s.params(in, spec))), nil
}

func (s schtasksBackend) xmlPath(in *Installer, instance string) string {
	return filepath.Join(in.Env.ConfigDir, unitBase(instance)+".task.xml")
}

func (s schtasksBackend) install(ctx context.Context, in *Installer, spec Spec) error {
	_, content, err := s.render(in, spec)
	if err != nil {
		return err
	}
	if !fileExists(s.conhost(in)) {
		return fmt.Errorf("%s not found: the hidden logon task needs conhost.exe --headless (Windows 10 1809 or later); "+
			"use `syred install --service` or run syred from a terminal instead", s.conhost(in))
	}
	if err := mkdirAll(in.Env.LogDir); err != nil {
		return err
	}
	name := TaskName(spec.Instance)
	xmlPath := s.xmlPath(in, spec.Instance)
	if err := writeFile(xmlPath, EncodeUTF16(string(content)), 0o644); err != nil {
		return fmt.Errorf("write %s: %w", xmlPath, err)
	}
	defer func() { _, _ = removeFile(xmlPath) }()
	// Stop a running previous version (and any other daemon of this instance) so the new
	// definition and config take effect, and wait until it is gone: /End only ends its
	// conhost. The task stays disabled until the new definition is registered, so its
	// keep-alive trigger cannot start a syred meanwhile (ended.go).
	hold, err := in.disableTask(ctx, name)
	if err != nil {
		return err
	}
	defer hold.release(ctx)
	if err := in.replaceDaemons(ctx, spec, running.Service{Mechanism: running.Schtasks, Name: name}, func() {
		_, _ = in.Runner.Run(ctx, "", "schtasks", "/End", "/TN", name)
	}); err != nil {
		return err
	}
	if _, err := in.Runner.Run(ctx, "", "schtasks", "/Create", "/TN", name, "/XML", xmlPath, "/F"); err != nil {
		return fmt.Errorf("register scheduled task: %w", err)
	}
	hold.reregistered()
	s4u := s.logonType(in) == TaskLogonS4U
	if s4u {
		in.printf("Registered scheduled task %s (S4U: runs at startup, at logon and every minute whether or not you are signed in; hidden, no stored password)\n", name)
	} else {
		in.printf("Registered scheduled task %s (at logon of the current user, hidden, not elevated)\n", name)
	}
	if spec.NoStart {
		if s4u {
			in.printf("Not started now (--no-start); it starts within a minute, at startup or at logon.\n")
		} else {
			in.printf("Not started now (--no-start); it starts at your next logon.\n")
		}
		return nil
	}
	if _, err := in.Runner.Run(ctx, "", "schtasks", "/Run", "/TN", name); err != nil {
		return fmt.Errorf("start scheduled task: %w", err)
	}
	in.printf("Started %s; logs: %s\n", name, in.LogPath(spec.Instance))
	if !s4u {
		in.printf("syred starts when you sign in to Windows (this logon task only runs while you are signed in; from an SSH session with no desktop sign-in it starts at your next sign-in).\n%s\n", HeadlessHint)
	}
	return nil
}

func (s schtasksBackend) uninstall(ctx context.Context, in *Installer, instance string) error {
	name := TaskName(instance)
	if err := in.endAndDeleteTask(ctx, name); err != nil {
		return err
	}
	_, _ = removeFile(s.xmlPath(in, instance))
	return nil
}

// endAndDeleteTask ends the task name's instance and deletes the task (a task that is not
// registered: nothing to do). It is disabled first: /Delete does not end an instance,
// so one its keep-alive trigger started between /End and /Delete would run on with no
// task to end it.
func (in *Installer) endAndDeleteTask(ctx context.Context, name string) error {
	if _, err := in.Runner.Run(ctx, "", "schtasks", "/Query", "/TN", name); err != nil {
		in.printf("No scheduled task %s\n", name)
		return nil //nolint:nilerr // schtasks /Query fails when there is no task
	}
	if _, err := in.Runner.Run(ctx, "", "schtasks", "/Change", "/TN", name, "/DISABLE"); err != nil {
		return fmt.Errorf("disable scheduled task %s before ending it: %w", name, err)
	}
	_, _ = in.Runner.Run(ctx, "", "schtasks", "/End", "/TN", name)
	if _, err := in.Runner.Run(ctx, "", "schtasks", "/Delete", "/TN", name, "/F"); err != nil {
		return fmt.Errorf("delete scheduled task: %w", err)
	}
	in.printf("Stopped and deleted scheduled task %s\n", name)
	return nil
}

// taskHold is a registered task disabled while the process it runs is replaced
// (disableTask).
type taskHold struct {
	in   *Installer
	name string
	// held: the task was registered, and is disabled until released or re-registered.
	held bool
}

// disableTask disables the registered task name, so that none of its triggers (the
// every-minute keep-alive, logon, startup) nor `schtasks /Run` starts its program until
// the task is registered again: `schtasks /Create /F` of a definition (Enabled true)
// enables it. Disabling leaves a running instance running, and /End still ends it. A
// task that is not registered has nothing to hold.
func (in *Installer) disableTask(ctx context.Context, name string) (*taskHold, error) {
	h := &taskHold{in: in, name: name}
	if _, err := in.Runner.Run(ctx, "", "schtasks", "/Query", "/TN", name); err != nil {
		return h, nil //nolint:nilerr // schtasks /Query fails when there is no task
	}
	if _, err := in.Runner.Run(ctx, "", "schtasks", "/Change", "/TN", name, "/DISABLE"); err != nil {
		return nil, fmt.Errorf("disable scheduled task %s, so that it cannot start the previous process again while it is replaced: %w", name, err)
	}
	h.held = true
	return h, nil
}

// reregistered records that the task was registered again (and so enabled).
func (h *taskHold) reregistered() { h.held = false }

// release enables the task again when the replacement stopped before registering it, so
// a failed install leaves the service as it was rather than disabled.
func (h *taskHold) release(ctx context.Context) {
	if !h.held {
		return
	}
	h.held = false
	if _, err := h.in.Runner.Run(context.WithoutCancel(ctx), "", "schtasks", "/Change", "/TN", h.name, "/ENABLE"); err != nil {
		h.in.printf("Could not enable scheduled task %s again: %v; enable it with `schtasks /Change /TN %s /ENABLE`\n", h.name, err, h.name)
	}
}

func (s schtasksBackend) status(ctx context.Context, in *Installer, instance string) (Status, error) {
	name := TaskName(instance)
	st := Status{
		Mechanism:      "Task Scheduler task",
		Name:           name,
		DefinitionPath: name,
		ConfigPath:     in.ConfigPath(instance),
		LogPath:        in.LogPath(instance),
	}
	out, err := in.Runner.Run(ctx, "", "schtasks", "/Query", "/TN", name, "/FO", "CSV", "/NH")
	if err != nil {
		return st, nil //nolint:nilerr // schtasks /Query fails when there is no task
	}
	st.Installed = true
	if _, state := parseSchtasksQuery(out, name); state != "" {
		st.Detail = state
		st.Running = schtasksStateRunning(state)
	}
	if def, err := in.Runner.Run(ctx, "", "schtasks", "/Query", "/TN", name, "/XML"); err == nil {
		switch taskLogonType(def) {
		case TaskLogonS4U:
			st.Mechanism = "Task Scheduler task (S4U: runs whether or not you are signed in)"
		case TaskLogonInteractive:
			st.Mechanism = "Task Scheduler logon task (runs only while you are signed in)"
		}
	}
	return st, nil
}

// taskLogonType reads the principal's LogonType from a task definition (schtasks /Query
// /XML), "" when absent.
func taskLogonType(def string) TaskLogon {
	_, rest, ok := strings.Cut(def, "<LogonType>")
	if !ok {
		return ""
	}
	v, _, _ := strings.Cut(rest, "</LogonType>")
	return TaskLogon(strings.TrimSpace(v))
}
