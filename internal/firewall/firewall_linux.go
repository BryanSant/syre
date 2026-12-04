//go:build linux

package firewall

import (
	"fmt"
	"os/exec"
	"strconv"
	"strings"
)

// Detect checks ufw or firewalld status on Linux.
func Detect(_ string, port int) Status {
	if _, err := exec.LookPath("ufw"); err == nil {
		out, _ := exec.Command("ufw", "status").CombinedOutput()
		return parseUFWStatus(string(out), port)
	}
	if _, err := exec.LookPath("firewall-cmd"); err == nil {
		stateOut, _ := exec.Command("firewall-cmd", "--state").CombinedOutput()
		portsOut, _ := exec.Command("firewall-cmd", "--list-ports").CombinedOutput()
		return parseFirewalldStatus(string(stateOut), string(portsOut), port)
	}
	return Status{
		OS:       "linux",
		Firewall: "none",
		State:    StateInactive,
		Port:     port,
		Summary:  "No local ufw/firewalld detected (if on a cloud VM, check your security group)",
	}
}

// Open allows TCP port through ufw or firewalld via sudo.
func Open(_ string, port int, _ OpenOptions) error {
	pSpec := strconv.Itoa(port) + "/tcp"
	if _, err := exec.LookPath("ufw"); err == nil {
		out, err := exec.Command("sudo", "ufw", "allow", pSpec).CombinedOutput()
		if err != nil {
			return fmt.Errorf("ufw allow %s failed: %v (%s)", pSpec, err, strings.TrimSpace(string(out)))
		}
		return nil
	}
	if _, err := exec.LookPath("firewall-cmd"); err == nil {
		if out, err := exec.Command("sudo", "firewall-cmd", "--add-port="+pSpec, "--permanent").CombinedOutput(); err != nil {
			return fmt.Errorf("firewall-cmd failed: %v (%s)", err, strings.TrimSpace(string(out)))
		}
		if out, err := exec.Command("sudo", "firewall-cmd", "--reload").CombinedOutput(); err != nil {
			return fmt.Errorf("firewall-cmd --reload failed: %v (%s)", err, strings.TrimSpace(string(out)))
		}
		return nil
	}
	return fmt.Errorf("no supported firewall (ufw or firewalld) found; open TCP port %d manually (and check cloud security groups)", port)
}
