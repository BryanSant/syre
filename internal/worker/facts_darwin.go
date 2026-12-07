//go:build darwin

package worker

import (
	"context"
	"encoding/binary"
	"os"
	"strings"
	"time"

	"golang.org/x/sys/unix"

	"github.com/BryanSant/syre/internal/executil"
	"github.com/BryanSant/syre/internal/protocol"
)

// collectPlatformFacts reads the cheap local facts through sysctl(3) and statfs(2): no
// external command.
func collectPlatformFacts(f *protocol.MachineFacts) {
	f.OSName = "macOS"
	if v, err := unix.Sysctl("kern.osproductversion"); err == nil {
		f.OSVersion = strings.TrimSpace(v)
	}
	if v, err := unix.Sysctl("kern.osrelease"); err == nil {
		f.KernelVersion = "Darwin " + strings.TrimSpace(v)
	}
	if v, err := unix.Sysctl("machdep.cpu.brand_string"); err == nil {
		f.CPUModel = strings.TrimSpace(v)
	}
	if b, err := unix.SysctlUint64("hw.memsize"); err == nil {
		f.RAMTotalMB = b >> 20
	}
	// struct xsw_usage: xsu_total, xsu_avail, xsu_used (bytes), then page size and flags.
	if raw, err := unix.SysctlRaw("vm.swapusage"); err == nil && len(raw) >= 24 {
		f.SwapTotalMB = binary.LittleEndian.Uint64(raw[0:8]) >> 20
		f.SwapUsedMB = binary.LittleEndian.Uint64(raw[16:24]) >> 20
	}
	var st unix.Statfs_t
	if err := unix.Statfs("/", &st); err == nil {
		bsize := uint64(st.Bsize)
		f.DiskTotalGB = (st.Blocks * bsize) >> 30
		f.DiskFreeGB = (st.Bavail * bsize) >> 30
	}
	// macOS /tmp is a symlink to /private/tmp on APFS (tmpfs only with a custom ramdisk).
	var tmp unix.Statfs_t
	if err := unix.Statfs("/tmp", &tmp); err == nil && strings.Contains(unix.ByteSliceToString(tmp.Fstypename[:]), "tmpfs") {
		f.TmpIsTmpfs = true
	}
	// Apple Silicon and modern Macs use NVMe/SSD; probePlatformFacts refines it.
	f.StorageType = protocol.StorageSSD
	if v, err := unix.SysctlUint32("kern.hv_vmm_present"); err == nil && v == 1 {
		f.IsVM = true
	}
	if os.Getenv("APPLE_CONTAINER") != "" {
		f.IsMacContainer = true
		f.IsContainer = true
	}
	if v, err := unix.Sysctl("hw.model"); err == nil && strings.Contains(strings.ToLower(v), "virtualmac") {
		f.IsVM = true
	}
}

// probePlatformFacts asks diskutil (bounded) what the root volume's storage is.
func probePlatformFacts(ctx context.Context) func(*protocol.MachineFacts) {
	out, err := executil.Probe(ctx, 2*time.Second, "diskutil", "info", "/")
	if err != nil {
		return nil
	}
	low := strings.ToLower(string(out))
	var storage protocol.StorageType
	switch {
	case strings.Contains(low, "nvme") || strings.Contains(low, "apple fabric"):
		storage = protocol.StorageNVMe
	case strings.Contains(low, "solid state:               yes") || strings.Contains(low, "solid state: yes"):
		storage = protocol.StorageSSD
	case strings.Contains(low, "rotational"):
		storage = protocol.StorageHDD
	}
	if storage == "" {
		return nil
	}
	return func(f *protocol.MachineFacts) { f.StorageType = storage }
}
