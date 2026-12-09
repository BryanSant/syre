//go:build linux

package worker

import (
	"bufio"
	"bytes"
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/BryanSant/syre/internal/executil"
	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/worker/guard"
)

// collectPlatformFacts reads the cheap local facts (/proc, /sys, /etc): no external command.
func collectPlatformFacts(f *protocol.MachineFacts) {
	f.OSName = "Linux"
	readOSRelease(f)
	readKernelFacts(f)
	readCPUModel(f)
	readMemoryFacts(f)
	readDiskFacts(f)
	readStorageType(f)
	readVirtualizationFacts(f)
}

// readOSRelease reads the distribution's name, version, id and likes from /etc/os-release.
func readOSRelease(f *protocol.MachineFacts) {
	raw, err := os.ReadFile("/etc/os-release")
	if err != nil {
		return
	}
	sc := bufio.NewScanner(bytes.NewReader(raw))
	for sc.Scan() {
		k, v, ok := strings.Cut(sc.Text(), "=")
		if !ok {
			continue
		}
		v = strings.Trim(v, `"`)
		switch k {
		case "NAME":
			f.OSName = v
		case "VERSION_ID":
			f.OSVersion = v
		case "ID":
			f.OSID = v
		case "ID_LIKE":
			f.OSLike = strings.Fields(v)
		}
	}
}

// readKernelFacts reads the kernel version from /proc/version and detects WSL from it
// and the environment.
func readKernelFacts(f *protocol.MachineFacts) {
	if raw, err := os.ReadFile("/proc/version"); err == nil {
		s := strings.TrimSpace(string(raw))
		fields := strings.Fields(s)
		if len(fields) >= 3 {
			f.KernelVersion = fields[2]
		}
		low := strings.ToLower(s)
		if strings.Contains(low, "microsoft") || strings.Contains(low, "wsl") {
			f.IsWSL = true
		}
	}
	if os.Getenv("WSL_DISTRO_NAME") != "" || os.Getenv("WSL_INTEROP") != "" {
		f.IsWSL = true
	}
}

// readCPUModel reads the CPU model from /proc/cpuinfo.
func readCPUModel(f *protocol.MachineFacts) {
	raw, err := os.ReadFile("/proc/cpuinfo")
	if err != nil {
		return
	}
	sc := bufio.NewScanner(bytes.NewReader(raw))
	for sc.Scan() {
		k, v, ok := strings.Cut(sc.Text(), ":")
		if !ok {
			continue
		}
		key := strings.ToLower(strings.TrimSpace(k))
		if key == "model name" || key == "hardware" {
			f.CPUModel = strings.TrimSpace(v)
			return
		}
	}
}

// readMemoryFacts reads total RAM (capped by a container's memory limit) and swap from
// /proc/meminfo.
func readMemoryFacts(f *protocol.MachineFacts) {
	raw, err := os.ReadFile("/proc/meminfo")
	if err != nil {
		return
	}
	var memTotalKB, swapTotalKB, swapFreeKB uint64
	sc := bufio.NewScanner(bytes.NewReader(raw))
	for sc.Scan() {
		fields := strings.Fields(sc.Text())
		if len(fields) < 2 {
			continue
		}
		v, _ := strconv.ParseUint(fields[1], 10, 64)
		switch fields[0] {
		case "MemTotal:":
			memTotalKB = v
		case "SwapTotal:":
			swapTotalKB = v
		case "SwapFree:":
			swapFreeKB = v
		}
	}
	f.RAMTotalMB = memTotalKB / 1024
	// Inside a container the workers get its memory limit, not the host's RAM.
	if l := guard.CgroupMemoryLimit() >> 20; l > 0 && l < f.RAMTotalMB {
		f.RAMTotalMB = l
	}
	f.SwapTotalMB = swapTotalKB / 1024
	if swapTotalKB >= swapFreeKB {
		f.SwapUsedMB = (swapTotalKB - swapFreeKB) / 1024
	}
}

// readDiskFacts reads the space on / and whether /tmp is a tmpfs (/proc/mounts).
func readDiskFacts(f *protocol.MachineFacts) {
	var st syscall.Statfs_t
	if err := syscall.Statfs("/", &st); err == nil {
		bsize := uint64(st.Bsize)
		f.DiskTotalGB = (st.Blocks * bsize) / (1024 * 1024 * 1024)
		f.DiskFreeGB = (st.Bavail * bsize) / (1024 * 1024 * 1024)
	}

	if raw, err := os.ReadFile("/proc/mounts"); err == nil {
		sc := bufio.NewScanner(bytes.NewReader(raw))
		for sc.Scan() {
			fields := strings.Fields(sc.Text())
			if len(fields) >= 3 && fields[1] == "/tmp" && fields[2] == "tmpfs" {
				f.TmpIsTmpfs = true
				break
			}
		}
	}
}

// readStorageType works out the storage type (NVMe, SSD or HDD) from /sys/block.
func readStorageType(f *protocol.MachineFacts) {
	entries, err := os.ReadDir("/sys/block")
	if err != nil {
		return
	}
	for _, e := range entries {
		name := e.Name()
		if strings.HasPrefix(name, "loop") || strings.HasPrefix(name, "ram") || strings.HasPrefix(name, "zram") {
			continue
		}
		if strings.HasPrefix(name, "nvme") {
			f.StorageType = protocol.StorageNVMe
			return
		}
		if raw, err := os.ReadFile(filepath.Join("/sys/block", name, "queue", "rotational")); err == nil {
			if strings.TrimSpace(string(raw)) == "0" {
				f.StorageType = protocol.StorageSSD
			} else if f.StorageType == protocol.StorageUnknown {
				f.StorageType = protocol.StorageHDD
			}
		}
	}
}

// readVirtualizationFacts detects a container, a Mac container or a VM from marker
// files, the environment, PID 1's cgroup and the DMI product name.
func readVirtualizationFacts(f *protocol.MachineFacts) {
	if _, err := os.Stat("/.dockerenv"); err == nil {
		f.IsContainer = true
	}
	if _, err := os.Stat("/run/.containerenv"); err == nil {
		f.IsContainer = true
	}
	if os.Getenv("container") != "" {
		f.IsContainer = true
	}
	if raw, err := os.ReadFile("/proc/1/cgroup"); err == nil {
		low := strings.ToLower(string(raw))
		if strings.Contains(low, "docker") || strings.Contains(low, "podman") || strings.Contains(low, "kubepods") || strings.Contains(low, "lxc") {
			f.IsContainer = true
		}
	}
	if dmi, err := os.ReadFile("/sys/class/dmi/id/product_name"); err == nil {
		low := strings.ToLower(string(dmi))
		if strings.Contains(low, "apple virtualization") {
			f.IsMacContainer = true
			f.IsVM = true
		} else if strings.Contains(low, "kvm") || strings.Contains(low, "qemu") || strings.Contains(low, "vmware") || strings.Contains(low, "virtualbox") || strings.Contains(low, "hyper-v") {
			f.IsVM = true
		}
	}
}

// probePlatformFacts asks systemd-detect-virt (bounded) for the virtualization the local
// files did not reveal.
func probePlatformFacts(ctx context.Context) func(*protocol.MachineFacts) {
	bin, err := exec.LookPath("systemd-detect-virt")
	if err != nil {
		return nil
	}
	out, err := executil.Probe(ctx, 2*time.Second, bin)
	if err != nil {
		return nil
	}
	v := strings.TrimSpace(strings.ToLower(string(out)))
	return func(f *protocol.MachineFacts) {
		switch v {
		case "", "none":
		case "docker", "podman", "lxc", "container-other":
			f.IsContainer = true
		case "wsl":
			f.IsWSL = true
		case "apple":
			f.IsMacContainer = true
			f.IsVM = true
		default:
			f.IsVM = true
		}
	}
}
