//go:build darwin

package shells

import (
	"bytes"
	"encoding/binary"
	"runtime"
	"time"
	"unsafe"

	"github.com/ebitengine/purego"
	"golang.org/x/sys/unix"
)

// sysctlSource reads the process table with sysctl kern.proc.all (no process spawned
// per tick) and command lines with kern.procargs2. CPU and I/O come from
// proc_pid_rusage (Details), for processes of a session's tree only.
type sysctlSource struct{}

// proc_pid_rusage(pid, RUSAGE_INFO_V4) through the proc_info syscall (syred builds
// without cgo). rusage_info_v4 is ri_uuid[16] then uint64s: ri_user_time (0),
// ri_system_time (1), … ri_diskio_bytesread (16), ri_diskio_byteswritten (17).
const (
	procInfoCallPIDRusage = 9
	rusageInfoV4          = 4
	userTimeOffset        = 16
	systemTimeOffset      = 16 + 8
	diskReadOffset        = 16 + 16*8
	diskWrittenOffset     = 16 + 17*8
)

// machTick converts rusage times (mach absolute time units) to nanoseconds.
var machTick = func() float64 {
	if lib, err := purego.Dlopen("/usr/lib/libSystem.B.dylib", purego.RTLD_LAZY|purego.RTLD_LOCAL); err == nil {
		if sym, err := purego.Dlsym(lib, "mach_timebase_info"); err == nil {
			var fn func(info unsafe.Pointer) int32
			purego.RegisterFunc(&fn, sym)
			var tb struct{ numer, denom uint32 }
			if fn(unsafe.Pointer(&tb)) == 0 && tb.denom > 0 {
				return float64(tb.numer) / float64(tb.denom)
			}
		}
	}
	if runtime.GOARCH == "arm64" {
		return 125.0 / 3.0
	}
	return 1
}()

// OSSource returns the process table of this machine.
func OSSource() Source { return sysctlSource{} }

// szomb is the zombie p_stat.
const szomb = 5

func (sysctlSource) Snapshot() ([]Proc, error) {
	kps, err := unix.SysctlKinfoProcSlice("kern.proc.all")
	if err != nil {
		return nil, err
	}
	out := make([]Proc, 0, len(kps))
	for i := range kps {
		kp := &kps[i]
		pid := int(kp.Proc.P_pid)
		if pid <= 0 {
			continue
		}
		name := kp.Proc.P_comm[:]
		if n := bytes.IndexByte(name, 0); n >= 0 {
			name = name[:n]
		}
		out = append(out, Proc{
			PID:    pid,
			PPID:   int(kp.Eproc.Ppid),
			PGID:   int(kp.Eproc.Pgid),
			TPGID:  max(0, int(kp.Eproc.Tpgid)),
			Name:   string(name),
			Start:  time.Unix(kp.Proc.P_starttime.Sec, int64(kp.Proc.P_starttime.Usec)*1000),
			Zombie: kp.Proc.P_stat == szomb,
		})
	}
	return out, nil
}

// Details reads the CPU time and I/O of p with proc_pid_rusage. macOS counts only disk
// I/O there (ri_diskio_*): pipe and network traffic is not visible, so a command
// polling a remote service shows no I/O on macOS. Another user's process is refused
// unless syred runs as root (CPU and I/O stay unknown).
func (sysctlSource) Details(p *Proc) {
	var buf [512]byte // rusage_info_v4 is 296 bytes
	//nolint:staticcheck // SA1019: x/sys has no proc_pid_rusage wrapper, and syred builds without cgo.
	_, _, errno := unix.Syscall6(unix.SYS_PROC_INFO, procInfoCallPIDRusage, uintptr(p.PID), rusageInfoV4, 0,
		uintptr(unsafe.Pointer(&buf[0])), uintptr(len(buf)))
	if errno != 0 {
		return
	}
	ticks := binary.NativeEndian.Uint64(buf[userTimeOffset:]) + binary.NativeEndian.Uint64(buf[systemTimeOffset:])
	p.CPU, p.CPUKnown = time.Duration(float64(ticks)*machTick), true
	p.IO = binary.NativeEndian.Uint64(buf[diskReadOffset:]) + binary.NativeEndian.Uint64(buf[diskWrittenOffset:])
	p.IOKnown = true
}

// Argv reads kern.procargs2: argc (int32), the executable path, NUL padding, then argc
// NUL-terminated arguments (then the environment, ignored).
func (sysctlSource) Argv(pid int) []string {
	raw, err := unix.SysctlRaw("kern.procargs2", pid)
	if err != nil || len(raw) < 4 {
		return nil
	}
	argc := int(binary.LittleEndian.Uint32(raw[:4]))
	rest := raw[4:]
	n := bytes.IndexByte(rest, 0)
	if n < 0 {
		return nil
	}
	rest = rest[n:]
	for len(rest) > 0 && rest[0] == 0 {
		rest = rest[1:]
	}
	var argv []string
	for len(argv) < argc && len(rest) > 0 {
		n := bytes.IndexByte(rest, 0)
		if n < 0 {
			argv = append(argv, string(rest))
			break
		}
		argv = append(argv, string(rest[:n]))
		rest = rest[n+1:]
	}
	return argv
}
