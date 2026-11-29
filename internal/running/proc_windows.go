//go:build windows

package running

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
	"golang.org/x/sys/windows/svc"
)

// OSProcs is Procs for this machine.
type OSProcs struct{}

// Start implements Procs.
func (OSProcs) Start(pid int) (string, error) { return ProcessStart(pid) }

// Terminate implements Procs: Windows has no SIGTERM for a process without a console
// of ours, so it writes the stop request file that `syre serve` and `syred run` watch
// (StopRequested) and shut down on, the way they do on Ctrl+C.
func (OSProcs) Terminate(e Entry) error {
	return os.WriteFile(StopRequestPath(e), []byte(time.Now().UTC().Format(time.RFC3339)+"\n"), 0o600)
}

// Kill implements Procs.
func (OSProcs) Kill(pid int) error {
	h, err := windows.OpenProcess(windows.PROCESS_TERMINATE, false, uint32(pid))
	if err != nil {
		return err
	}
	defer windows.CloseHandle(h)
	return windows.TerminateProcess(h, 1)
}

func terminateVerb() string { return "stop request" }

// stillActive is GetExitCodeProcess's code for a running process.
const stillActive = 259

// ProcessStart is pid's creation time (GetProcessTimes, 100 ns since 1601), an error
// when there is no such process or it has exited.
func ProcessStart(pid int) (string, error) {
	if pid <= 0 {
		return "", errors.New("no pid")
	}
	h, err := windows.OpenProcess(windows.PROCESS_QUERY_LIMITED_INFORMATION, false, uint32(pid))
	if err != nil {
		return "", err
	}
	defer windows.CloseHandle(h)
	var code uint32
	if err := windows.GetExitCodeProcess(h, &code); err != nil {
		return "", err
	}
	if code != stillActive {
		return "", fmt.Errorf("process %d has exited", pid)
	}
	var created, exited, kernel, user windows.Filetime
	if err := windows.GetProcessTimes(h, &created, &exited, &kernel, &user); err != nil {
		return "", err
	}
	return fmt.Sprintf("%d", int64(created.HighDateTime)<<32|int64(created.LowDateTime)), nil
}

// DetectService reports the logon service that started this process: a Windows service
// (the service control manager), or a Scheduled Task, which runs Syre under
// `conhost.exe --headless`. Neither tells the process its name: name supplies it.
func DetectService(name func(mechanism string) string) *Service {
	if is, err := svc.IsWindowsService(); err == nil && is {
		return &Service{Mechanism: WinSvc, Name: name(WinSvc)}
	}
	if parentIsConhost() {
		return &Service{Mechanism: Schtasks, Name: name(Schtasks)}
	}
	return nil
}

func parentIsConhost() bool {
	ppid := os.Getppid()
	if ppid <= 0 {
		return false
	}
	h, err := windows.OpenProcess(windows.PROCESS_QUERY_LIMITED_INFORMATION, false, uint32(ppid))
	if err != nil {
		return false
	}
	defer windows.CloseHandle(h)
	buf := make([]uint16, windows.MAX_PATH)
	n := uint32(len(buf))
	if err := windows.QueryFullProcessImageName(h, 0, &buf[0], &n); err != nil {
		return false
	}
	return strings.EqualFold(filepath.Base(windows.UTF16ToString(buf[:n])), "conhost.exe")
}

// SuppressedByStop reports whether this process, which a Scheduled Task started,
// should exit at once: its service was stopped (the stop marker) during this logon
// session. A task's keep-alive trigger fires every minute, so without this `syre stop`
// would last a minute at most. A new logon (or, for a task in session 0, which runs
// whether or not the user is signed in, a reboot) starts it again, as does `syre open`,
// `syre serve` or `syred install`, which remove the marker.
func SuppressedByStop(home, kind string) (bool, string) {
	m, ok := ReadStopped(home, kind)
	if !ok {
		return false, ""
	}
	since, what := sessionStart()
	if since.IsZero() || m.At.After(since) {
		return true, fmt.Sprintf("stopped at %s by `syre stop` or `syred stop` (after %s at %s); `syre open` starts it again",
			m.At.Local().Format(time.RFC3339), what, since.Local().Format(time.RFC3339))
	}
	ClearStopped(home, kind)
	return false, ""
}

// sessionStart is when this process's logon session began: the boot for session 0
// (services and tasks that run whether or not the user is signed in, which start at
// boot), else the logon time of the process token's logon session.
func sessionStart() (time.Time, string) {
	var sid uint32
	if windows.ProcessIdToSessionId(windows.GetCurrentProcessId(), &sid) == nil && sid != 0 {
		if t, err := tokenLogonTime(); err == nil {
			return t, "the logon"
		}
	}
	return bootTime(), "the boot"
}

var (
	modkernel32                = windows.NewLazySystemDLL("kernel32.dll")
	procGetTickCount64         = modkernel32.NewProc("GetTickCount64")
	modsecur32                 = windows.NewLazySystemDLL("secur32.dll")
	procLsaGetLogonSessionData = modsecur32.NewProc("LsaGetLogonSessionData")
	procLsaFreeReturnBuffer    = modsecur32.NewProc("LsaFreeReturnBuffer")
)

func bootTime() time.Time {
	ms, _, _ := procGetTickCount64.Call()
	return time.Now().Add(-time.Duration(ms) * time.Millisecond)
}

// tokenStatistics is TOKEN_STATISTICS.
type tokenStatistics struct {
	TokenID            windows.LUID
	AuthenticationID   windows.LUID
	ExpirationTime     int64
	TokenType          uint32
	ImpersonationLevel uint32
	DynamicCharged     uint32
	DynamicAvailable   uint32
	GroupCount         uint32
	PrivilegeCount     uint32
	ModifiedID         windows.LUID
}

// logonSessionData is the start of SECURITY_LOGON_SESSION_DATA, up to LogonTime.
type logonSessionData struct {
	Size                  uint32
	LogonID               windows.LUID
	UserName              windows.NTUnicodeString
	LogonDomain           windows.NTUnicodeString
	AuthenticationPackage windows.NTUnicodeString
	LogonType             uint32
	Session               uint32
	Sid                   *windows.SID
	LogonTime             int64
}

// tokenStatisticsClass is TokenStatistics in TOKEN_INFORMATION_CLASS.
const tokenStatisticsClass = 10

func tokenLogonTime() (time.Time, error) {
	var st tokenStatistics
	var n uint32
	tok := windows.GetCurrentProcessToken()
	if err := windows.GetTokenInformation(tok, tokenStatisticsClass, (*byte)(unsafe.Pointer(&st)), uint32(unsafe.Sizeof(st)), &n); err != nil {
		return time.Time{}, err
	}
	var data *logonSessionData
	if r, _, _ := procLsaGetLogonSessionData.Call(uintptr(unsafe.Pointer(&st.AuthenticationID)), uintptr(unsafe.Pointer(&data))); r != 0 || data == nil {
		return time.Time{}, fmt.Errorf("LsaGetLogonSessionData: status 0x%x", r)
	}
	defer procLsaFreeReturnBuffer.Call(uintptr(unsafe.Pointer(data)))
	if data.LogonTime <= 0 {
		return time.Time{}, errors.New("no logon time")
	}
	ft := windows.Filetime{LowDateTime: uint32(data.LogonTime), HighDateTime: uint32(data.LogonTime >> 32)}
	return time.Unix(0, ft.Nanoseconds()), nil
}
