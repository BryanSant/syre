//go:build windows

package setup

import (
	"os"
	"unsafe"

	"github.com/BryanSant/syre/internal/syrehome"
	"golang.org/x/sys/windows"
)

// FileHolders names the processes that hold path, or something under it, as far as a
// standard user can find out on Windows without elevation:
//
//   - files open in any process: the Restart Manager (RmGetList) reports them, but not
//     directories;
//   - a directory that is a process's current directory (the usual holder of an empty
//     directory: Windows cannot delete it then): each of this user's processes is read,
//     its PEB's RTL_USER_PROCESS_PARAMETERS.CurrentDirectory (also a 32-bit process's,
//     through its WOW64 PEB). A process of another user, an elevated one (its mandatory
//     label forbids reading it up from medium integrity) and a protected one cannot be
//     read, and is not reported.
//
// Not found: a directory open as a plain handle (FindFirstChangeNotification, a backup
// or indexing tool, a shell window's own handles). Naming those needs every handle of
// every process (NtQuerySystemInformation's handle table, duplicating each handle and
// querying its name, which can hang on pipes); FileHolders does not do that, and the
// caller says "another program" when it finds nobody.
func FileHolders(path string) []Holder {
	var out []Holder
	seen := map[int]bool{}
	for _, u := range filesUsers(path) {
		seen[int(u.pid)] = true
		out = append(out, Holder{PID: int(u.pid), Name: u.name})
	}
	for _, h := range cwdHolders(path) {
		if !seen[h.PID] {
			out = append(out, h)
		}
	}
	return out
}

// cwdHolders are the processes of this user whose current directory is path or inside
// it (those it can read: see FileHolders).
func cwdHolders(path string) []Holder {
	snap, err := windows.CreateToolhelp32Snapshot(windows.TH32CS_SNAPPROCESS, 0)
	if err != nil {
		return nil
	}
	defer windows.CloseHandle(snap)
	var e windows.ProcessEntry32
	e.Size = uint32(unsafe.Sizeof(e))
	var out []Holder
	self := uint32(os.Getpid())
	for err = windows.Process32First(snap, &e); err == nil; err = windows.Process32Next(snap, &e) {
		if e.ProcessID == 0 || e.ProcessID == 4 || e.ProcessID == self {
			continue
		}
		cwd, ok := processCwd(e.ProcessID)
		if ok && syrehome.Within(cwd, path) {
			out = append(out, Holder{PID: int(e.ProcessID), Name: windows.UTF16ToString(e.ExeFile[:]), Cwd: true})
		}
	}
	return out
}

// processCwd reads pid's current directory from its process parameters (false when it
// cannot be opened for reading).
func processCwd(pid uint32) (string, bool) {
	h, err := windows.OpenProcess(windows.PROCESS_QUERY_LIMITED_INFORMATION|windows.PROCESS_VM_READ, false, pid)
	if err != nil {
		return "", false
	}
	defer windows.CloseHandle(h)
	read := func(addr uintptr, buf unsafe.Pointer, size uintptr) bool {
		var n uintptr
		return addr != 0 && windows.ReadProcessMemory(h, addr, (*byte)(buf), size, &n) == nil && n == size
	}
	readString := func(addr uintptr, length uint16) (string, bool) {
		if length == 0 || length%2 != 0 {
			return "", false
		}
		u := make([]uint16, length/2)
		if !read(addr, unsafe.Pointer(&u[0]), uintptr(length)) {
			return "", false
		}
		return windows.UTF16ToString(u), true
	}
	// A 32-bit process under WOW64 keeps its current directory in its 32-bit PEB.
	var peb32 uintptr
	if windows.NtQueryInformationProcess(h, windows.ProcessWow64Information, unsafe.Pointer(&peb32), uint32(unsafe.Sizeof(peb32)), nil) == nil && peb32 != 0 {
		var params32 uint32
		if !read(peb32+0x10, unsafe.Pointer(&params32), 4) { // PEB32.ProcessParameters
			return "", false
		}
		var dos struct { // RTL_USER_PROCESS_PARAMETERS32.CurrentDirectory.DosPath
			Length, MaximumLength uint16
			Buffer                uint32
		}
		if !read(uintptr(params32)+0x24, unsafe.Pointer(&dos), unsafe.Sizeof(dos)) {
			return "", false
		}
		return readString(uintptr(dos.Buffer), dos.Length)
	}
	var pbi windows.PROCESS_BASIC_INFORMATION
	if windows.NtQueryInformationProcess(h, windows.ProcessBasicInformation, unsafe.Pointer(&pbi), uint32(unsafe.Sizeof(pbi)), nil) != nil {
		return "", false
	}
	var params uintptr
	if !read(uintptr(unsafe.Pointer(pbi.PebBaseAddress))+unsafe.Offsetof(windows.PEB{}.ProcessParameters), unsafe.Pointer(&params), unsafe.Sizeof(params)) {
		return "", false
	}
	var dos windows.NTUnicodeString
	if !read(params+unsafe.Offsetof(windows.RTL_USER_PROCESS_PARAMETERS{}.CurrentDirectory), unsafe.Pointer(&dos), unsafe.Sizeof(dos)) {
		return "", false
	}
	return readString(uintptr(unsafe.Pointer(dos.Buffer)), dos.Length)
}
