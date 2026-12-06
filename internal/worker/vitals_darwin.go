//go:build darwin

package worker

import (
	"encoding/binary"
	"runtime"
	"sync"
	"unsafe"

	"github.com/BryanSant/syre/internal/protocol"
	"github.com/ebitengine/purego"
	"golang.org/x/sys/unix"
)

// Mach host_statistics(HOST_CPU_LOAD_INFO) constants from <mach/host_info.h>.
const (
	hostCPULoadInfo      = 3
	hostCPULoadInfoCount = 4
	cpuStateUser         = 0
	cpuStateSystem       = 1
	cpuStateIdle         = 2
	cpuStateNice         = 3
)

var (
	machOnce           sync.Once
	machHostSelf       func() uint32
	machHostStatistics func(host uint32, flavor int32, info unsafe.Pointer, count *uint32) int32
	machOK             bool
)

func initMach() {
	machOnce.Do(func() {
		lib, err := purego.Dlopen("/usr/lib/libSystem.B.dylib", purego.RTLD_LAZY|purego.RTLD_LOCAL)
		if err != nil {
			return
		}
		selfSym, err1 := purego.Dlsym(lib, "mach_host_self")
		statSym, err2 := purego.Dlsym(lib, "host_statistics")
		if err1 != nil || err2 != nil {
			return
		}
		purego.RegisterFunc(&machHostSelf, selfSym)
		purego.RegisterFunc(&machHostStatistics, statSym)
		machOK = true
	})
}

func readHostCPUTicks() ([hostCPULoadInfoCount]uint32, bool) {
	initMach()
	var ticks [hostCPULoadInfoCount]uint32
	if !machOK {
		return ticks, false
	}
	count := uint32(hostCPULoadInfoCount)
	kr := machHostStatistics(machHostSelf(), hostCPULoadInfo, unsafe.Pointer(&ticks[0]), &count)
	return ticks, kr == 0 && count == hostCPULoadInfoCount
}

// vitalsSampler reads macOS vitals without spawning a subprocess or requiring cgo:
// host_statistics(HOST_CPU_LOAD_INFO) via purego for tick-based CPU % (matching
// Activity Monitor's 100% - Idle%), and sysctl(3) for load average, memory, and swap.
type vitalsSampler struct {
	cores      float64
	pageSize   uint64
	memTotal   uint64 // bytes
	prevTicks  [hostCPULoadInfoCount]uint32
	hasPrev    bool
	lastCPU    float64
	hasLastCPU bool
}

func newVitalsSampler() *vitalsSampler {
	s := &vitalsSampler{cores: float64(runtime.NumCPU()), pageSize: 16384}
	if ps, err := unix.SysctlUint32("vm.pagesize"); err == nil && ps > 0 {
		s.pageSize = uint64(ps)
	}
	s.memTotal, _ = unix.SysctlUint64("hw.memsize")
	return s
}

func (s *vitalsSampler) sample(m *protocol.WorkerMetrics) {
	// struct loadavg { fixpt_t ldavg[3]; long fscale; }: three uint32, padding, int64.
	if raw, err := unix.SysctlRaw("vm.loadavg"); err == nil && len(raw) >= 24 {
		ld := binary.NativeEndian.Uint32(raw[0:4])
		if fscale := binary.NativeEndian.Uint64(raw[16:24]); fscale > 0 {
			m.LoadAvg = float64(ld) / float64(fscale)
			m.CPUPercent = loadPercent(m.LoadAvg, s.cores)
		}
	}
	if cur, ok := readHostCPUTicks(); ok {
		if s.hasPrev {
			busy := uint64(cur[cpuStateUser]-s.prevTicks[cpuStateUser]) +
				uint64(cur[cpuStateSystem]-s.prevTicks[cpuStateSystem]) +
				uint64(cur[cpuStateNice]-s.prevTicks[cpuStateNice])
			idle := uint64(cur[cpuStateIdle] - s.prevTicks[cpuStateIdle])
			if total := busy + idle; total > 0 {
				s.lastCPU = min(100, float64(busy)/float64(total)*100)
				s.hasLastCPU = true
				m.CPUPercent = s.lastCPU
			} else if s.hasLastCPU {
				// XNU updates HOST_CPU_LOAD_INFO at ~1 Hz; keep the last tick reading
				// rather than falling back to LoadAvg if sampled twice inside a tick.
				m.CPUPercent = s.lastCPU
			}
		}
		s.prevTicks, s.hasPrev = cur, true
	}
	m.MemTotalMB = s.memTotal / (1 << 20)
	m.MemUsedMB = s.memUsed() / (1 << 20)
	// struct xsw_usage { u_int64_t xsu_total, xsu_avail, xsu_used; ... }.
	if raw, err := unix.SysctlRaw("vm.swapusage"); err == nil && len(raw) >= 24 {
		m.SwapTotalMB = binary.NativeEndian.Uint64(raw[0:8]) / (1 << 20)
		m.SwapUsedMB = binary.NativeEndian.Uint64(raw[16:24]) / (1 << 20)
	}
	var st unix.Statfs_t
	if err := unix.Statfs("/", &st); err == nil && st.Bsize > 0 {
		bsize := uint64(st.Bsize)
		m.DiskTotalGB = (st.Blocks * bsize) >> 30
		m.DiskFreeGB = (st.Bavail * bsize) >> 30
	}
}

// memUsed is Activity Monitor's "Memory Used": app memory (anonymous pages that are not
// purgeable) + wired + compressed. File-backed cache is left out: it is reclaimable, so
// counting it (as vm_stat's "active" does) would make a machine that just read a lot of
// files look loaded. Compressed is vm.compressor_bytes_used, the compressed payload; the
// RAM the compressor holds (vm_stat "Pages occupied by compressor") is ~10-15% more, but
// reading that needs host_statistics64 (cgo). TestVitalsDarwinMatchesVMStat checks this
// against the same formula computed from vm_stat.
func (s *vitalsSampler) memUsed() uint64 {
	internal, ok1 := sysctlCount("vm.page_pageable_internal_count")
	purgeable, ok2 := sysctlCount("vm.page_purgeable_count")
	wired, ok3 := sysctlCount("vm.page_wired_count")
	if !ok1 || !ok2 || !ok3 {
		return 0
	}
	compressed, _ := sysctlCount("vm.compressor_bytes_used")
	app := internal
	if purgeable < app {
		app -= purgeable
	}
	used := (app+wired)*s.pageSize + compressed
	if s.memTotal > 0 && used > s.memTotal {
		used = s.memTotal
	}
	return used
}

// sysctlCount reads an integer sysctl of either width (the VM counters mix int and
// uint64 across macOS versions).
func sysctlCount(name string) (uint64, bool) {
	raw, err := unix.SysctlRaw(name)
	if err != nil {
		return 0, false
	}
	switch len(raw) {
	case 4:
		return uint64(binary.NativeEndian.Uint32(raw)), true
	case 8:
		return binary.NativeEndian.Uint64(raw), true
	}
	return 0, false
}
