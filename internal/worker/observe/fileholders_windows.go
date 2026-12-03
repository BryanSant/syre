//go:build windows

package observe

import (
	"os"
	"unsafe"

	"golang.org/x/sys/windows"
)

var (
	modNtdll                   = windows.NewLazySystemDLL("ntdll.dll")
	procNtQueryInformationFile = modNtdll.NewProc("NtQueryInformationFile")
)

const (
	fileProcessIdsUsingFileInformation = 47
	statusInfoLengthMismatch           = 0xC0000004
	statusBufferOverflow               = 0x80000005
)

type ioStatusBlock struct {
	status      uintptr
	information uintptr
}

// fileHolderPIDs returns the PIDs of other processes currently holding an open handle
// to path, using ntdll!NtQueryInformationFile(FileProcessIdsUsingFileInformation).
// Returns nil if the file cannot be opened or the query fails.
func fileHolderPIDs(path string) []int {
	p, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return nil
	}
	h, err := windows.CreateFile(
		p,
		windows.FILE_READ_ATTRIBUTES,
		windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE|windows.FILE_SHARE_DELETE,
		nil,
		windows.OPEN_EXISTING,
		windows.FILE_ATTRIBUTE_NORMAL,
		0,
	)
	if err != nil {
		return nil
	}
	defer windows.CloseHandle(h)

	if err := procNtQueryInformationFile.Find(); err != nil {
		return nil
	}

	// FILE_PROCESS_IDS_USING_FILE_INFORMATION:
	//   ULONG     NumberOfProcessIdsInList;
	//   ULONG_PTR ProcessIdList[1];
	// Using []uintptr guarantees ULONG_PTR alignment; the header (ULONG + padding on
	// 64-bit) occupies exactly one uintptr slot on both 32-bit and 64-bit Windows.
	const maxWords = 8192
	buf := make([]uintptr, 32)
	var iosb ioStatusBlock
	for {
		byteLen := uintptr(len(buf)) * unsafe.Sizeof(uintptr(0))
		r1, _, _ := procNtQueryInformationFile.Call(
			uintptr(h),
			uintptr(unsafe.Pointer(&iosb)),
			uintptr(unsafe.Pointer(&buf[0])),
			byteLen,
			fileProcessIdsUsingFileInformation,
		)
		status := uint32(r1)
		if status == statusInfoLengthMismatch || status == statusBufferOverflow {
			if len(buf) >= maxWords {
				return nil
			}
			buf = make([]uintptr, min(len(buf)*2, maxWords))
			continue
		}
		if status != 0 {
			return nil
		}
		count := int(*(*uint32)(unsafe.Pointer(&buf[0])))
		if count <= 0 || count > len(buf)-1 {
			return nil
		}
		self := os.Getpid()
		var pids []int
		for i := 0; i < count; i++ {
			pid := int(buf[1+i])
			if pid > 0 && pid != self {
				pids = append(pids, pid)
			}
		}
		return pids
	}
}
