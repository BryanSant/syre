//go:build windows

package worker

import (
	"context"
	"fmt"
	"strings"
	"unsafe"

	"github.com/BryanSant/syre/internal/protocol"
	"golang.org/x/sys/windows"
	"golang.org/x/sys/windows/registry"
)

// collectPlatformFacts reads the cheap local facts: no external command.
func collectPlatformFacts(f *protocol.MachineFacts) {
	f.OSName = "Windows"
	f.OSVersion = windowsVersion()
	ms := memoryStatusEx{Length: uint32(unsafe.Sizeof(memoryStatusEx{}))}
	if r, _, _ := procGlobalMemoryStatusEx.Call(uintptr(unsafe.Pointer(&ms))); r != 0 {
		f.RAMTotalMB = ms.TotalPhys >> 20
	}
	f.IsVM = windowsIsVM(biosStrings())
}

// biosStrings reads the SMBIOS manufacturer and product the firmware reports.
func biosStrings() string {
	k, err := registry.OpenKey(registry.LOCAL_MACHINE, `HARDWARE\DESCRIPTION\System\BIOS`, registry.QUERY_VALUE)
	if err != nil {
		return ""
	}
	defer k.Close()
	var parts []string
	for _, name := range []string{"SystemManufacturer", "SystemProductName", "BIOSVendor"} {
		if v, _, err := k.GetStringValue(name); err == nil {
			parts = append(parts, v)
		}
	}
	return strings.Join(parts, " ")
}

// windowsIsVM matches the firmware strings of common hypervisors and clouds. The CPUID
// hypervisor bit is not used: it is also set on bare-metal hosts running Hyper-V/VBS.
func windowsIsVM(bios string) bool {
	low := strings.ToLower(bios)
	for _, sig := range []string{
		"virtual machine", "vmware", "virtualbox", "innotek", "qemu", "kvm", "xen",
		"amazon ec2", "google compute engine", "parallels", "bochs", "openstack", "vultr",
		"digitalocean", "hetzner", "bhyve",
	} {
		if strings.Contains(low, sig) {
			return true
		}
	}
	return false
}

// windowsVersion is what `ver` prints ("Microsoft Windows [Version 10.0.26200.9974]"),
// from RtlGetVersion and the update build revision in the registry.
func windowsVersion() string {
	v := windows.RtlGetVersion()
	if v == nil {
		return ""
	}
	ver := fmt.Sprintf("%d.%d.%d", v.MajorVersion, v.MinorVersion, v.BuildNumber)
	if k, err := registry.OpenKey(registry.LOCAL_MACHINE, `SOFTWARE\Microsoft\Windows NT\CurrentVersion`, registry.QUERY_VALUE); err == nil {
		if ubr, _, err := k.GetIntegerValue("UBR"); err == nil {
			ver += fmt.Sprintf(".%d", ubr)
		}
		k.Close()
	}
	return "Microsoft Windows [Version " + ver + "]"
}

// probePlatformFacts: Windows needs no external probe.
func probePlatformFacts(context.Context) func(*protocol.MachineFacts) { return nil }
