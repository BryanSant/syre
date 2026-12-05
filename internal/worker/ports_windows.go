//go:build windows

package worker

import (
	"context"
	"encoding/binary"
	"net"
	"path/filepath"
	"strings"
	"unsafe"

	"golang.org/x/sys/windows"

	"github.com/BryanSant/syre/internal/protocol"
)

var (
	modiphlpapi             = windows.NewLazySystemDLL("iphlpapi.dll")
	procGetExtendedTcpTable = modiphlpapi.NewProc("GetExtendedTcpTable")
)

const (
	tcpTableOwnerPIDListener = 3 // TCP_TABLE_OWNER_PID_LISTENER
	tcpRow4Size              = 24
	tcpRow6Size              = 56
)

// collectPlatformPorts lists listening TCP ports from the system's TCP tables
// (GetExtendedTcpTable, IPv4 and IPv6), with the owning process's image name. No
// subprocess; still run only on demand and every few minutes, like the other platforms.
func collectPlatformPorts(context.Context) []protocol.ListeningPort {
	names := map[uint32]string{}
	name := func(pid uint32) string {
		if n, ok := names[pid]; ok {
			return n
		}
		n := processImageName(pid)
		names[pid] = n
		return n
	}
	var ports []protocol.ListeningPort
	if buf := tcpListenerTable(windows.AF_INET); buf != nil {
		ports = append(ports, parseTCPListenerTable(buf, false, name)...)
	}
	if buf := tcpListenerTable(windows.AF_INET6); buf != nil {
		ports = append(ports, parseTCPListenerTable(buf, true, name)...)
	}
	return ports
}

// tcpListenerTable returns the raw MIB_TCPTABLE_OWNER_PID (or MIB_TCP6TABLE_OWNER_PID)
// of listening sockets for one address family, or nil.
func tcpListenerTable(family uint32) []byte {
	size := uint32(16 * 1024)
	for range 4 {
		buf := make([]byte, size)
		r, _, _ := procGetExtendedTcpTable.Call(
			uintptr(unsafe.Pointer(&buf[0])), uintptr(unsafe.Pointer(&size)), 0,
			uintptr(family), tcpTableOwnerPIDListener, 0)
		switch windows.Errno(r) {
		case 0:
			return buf[:size]
		case windows.ERROR_INSUFFICIENT_BUFFER:
			continue // size now holds what the table needs
		default:
			return nil
		}
	}
	return nil
}

// parseTCPListenerTable reads a MIB_TCPTABLE_OWNER_PID (v6 false) or
// MIB_TCP6TABLE_OWNER_PID (v6 true): a row count, then fixed-size rows whose local port
// is in network byte order. Ports below 1024 are left out, as on the other platforms.
func parseTCPListenerTable(buf []byte, v6 bool, name func(pid uint32) string) []protocol.ListeningPort {
	if len(buf) < 4 {
		return nil
	}
	n := int(binary.LittleEndian.Uint32(buf))
	rowSize := tcpRow4Size
	if v6 {
		rowSize = tcpRow6Size
	}
	var ports []protocol.ListeningPort
	for i := 0; i < n; i++ {
		off := 4 + i*rowSize
		if off+rowSize > len(buf) {
			break
		}
		row := buf[off : off+rowSize]
		var addr net.IP
		var portField, pid uint32
		if v6 {
			// ucLocalAddr[16], dwLocalScopeId, dwLocalPort, ucRemoteAddr[16],
			// dwRemoteScopeId, dwRemotePort, dwState, dwOwningPid
			addr = net.IP(append([]byte(nil), row[0:16]...))
			portField = binary.LittleEndian.Uint32(row[20:24])
			pid = binary.LittleEndian.Uint32(row[52:56])
		} else {
			// dwState, dwLocalAddr, dwLocalPort, dwRemoteAddr, dwRemotePort, dwOwningPid
			addr = net.IPv4(row[4], row[5], row[6], row[7])
			portField = binary.LittleEndian.Uint32(row[8:12])
			pid = binary.LittleEndian.Uint32(row[20:24])
		}
		port := int(uint16(portField)>>8 | uint16(portField)<<8)
		if port < 1024 {
			continue
		}
		ports = append(ports, protocol.ListeningPort{Port: port, Process: name(pid), Address: addr.String()})
	}
	return ports
}

// processImageName is a process's executable name without ".exe" ("" when it cannot
// be read, e.g. a system process).
func processImageName(pid uint32) string {
	if pid == 0 {
		return ""
	}
	h, err := windows.OpenProcess(windows.PROCESS_QUERY_LIMITED_INFORMATION, false, pid)
	if err != nil {
		return ""
	}
	defer windows.CloseHandle(h)
	buf := make([]uint16, windows.MAX_LONG_PATH)
	n := uint32(len(buf))
	if err := windows.QueryFullProcessImageName(h, 0, &buf[0], &n); err != nil {
		return ""
	}
	base := filepath.Base(windows.UTF16ToString(buf[:n]))
	if strings.EqualFold(filepath.Ext(base), ".exe") {
		base = base[:len(base)-4]
	}
	return base
}
