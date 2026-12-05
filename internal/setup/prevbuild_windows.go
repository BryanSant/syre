//go:build windows

package setup

import (
	"fmt"
	"path/filepath"
	"strings"
	"unsafe"

	"github.com/BryanSant/syre/internal/atomicfile"
	"golang.org/x/sys/windows"
)

// PreviousBuildProcesses lists the processes that still run a replaced build of exes.
// On Windows a running binary is moved aside when it is replaced (atomicfile), so
// every such process runs an aside file, which cannot be removed while it does: the
// aside files a sweep leaves are exactly the ones in use. The Restart Manager names
// the processes that hold them.
func PreviousBuildProcesses(exes []string) []string {
	var out []string
	for _, exe := range exes {
		atomicfile.SweepAside(exe)
		for _, f := range atomicfile.AsideFiles(exe) {
			procs := filesUsers(f)
			if len(procs) == 0 {
				out = append(out, fmt.Sprintf("a process runs %s (a previous %s)", f, filepath.Base(exe)))
				continue
			}
			for _, p := range procs {
				who := fmt.Sprintf("pid %d", p.pid)
				if p.name != "" && !strings.EqualFold(p.name, filepath.Base(f)) {
					who = fmt.Sprintf("%s (pid %d)", p.name, p.pid)
				}
				out = append(out, fmt.Sprintf("%s runs %s, a previous %s", who, f, filepath.Base(exe)))
			}
		}
	}
	return out
}

type fileUser struct {
	pid  uint32
	name string
}

var (
	modrstrtmgr             = windows.NewLazySystemDLL("rstrtmgr.dll")
	procRmStartSession      = modrstrtmgr.NewProc("RmStartSession")
	procRmRegisterResources = modrstrtmgr.NewProc("RmRegisterResources")
	procRmGetList           = modrstrtmgr.NewProc("RmGetList")
	procRmEndSession        = modrstrtmgr.NewProc("RmEndSession")
)

// rmProcessInfo is RM_PROCESS_INFO.
type rmProcessInfo struct {
	PID              uint32
	StartTime        windows.Filetime
	AppName          [256]uint16
	ServiceShortName [64]uint16
	AppType          uint32
	AppStatus        uint32
	TSSessionID      uint32
	Restartable      int32
}

// filesUsers are the processes that have path open or mapped (nil when the Restart
// Manager cannot tell).
func filesUsers(path string) []fileUser {
	var session uint32
	key := make([]uint16, 33)
	if r, _, _ := procRmStartSession.Call(uintptr(unsafe.Pointer(&session)), 0, uintptr(unsafe.Pointer(&key[0]))); r != 0 {
		return nil
	}
	defer procRmEndSession.Call(uintptr(session))
	p, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return nil
	}
	if r, _, _ := procRmRegisterResources.Call(uintptr(session), 1, uintptr(unsafe.Pointer(&p)), 0, 0, 0, 0); r != 0 {
		return nil
	}
	infos := make([]rmProcessInfo, 16)
	var needed, count, reasons uint32
	for {
		count = uint32(len(infos))
		r, _, _ := procRmGetList.Call(uintptr(session), uintptr(unsafe.Pointer(&needed)), uintptr(unsafe.Pointer(&count)),
			uintptr(unsafe.Pointer(&infos[0])), uintptr(unsafe.Pointer(&reasons)))
		if r == uintptr(windows.ERROR_MORE_DATA) && needed > uint32(len(infos)) {
			infos = make([]rmProcessInfo, needed)
			continue
		}
		if r != 0 {
			return nil
		}
		break
	}
	var out []fileUser
	for _, in := range infos[:count] {
		name := strings.TrimSpace(windows.UTF16ToString(in.AppName[:]))
		out = append(out, fileUser{pid: in.PID, name: name})
	}
	return out
}
