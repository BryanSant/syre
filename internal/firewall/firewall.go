package firewall

import (
	"fmt"
	"strconv"
	"strings"
)

const (
	StateAllowed  = "allowed"
	StateBlocked  = "blocked"
	StateInactive = "inactive"
	StateUnknown  = "unknown"
)

// Status describes the host OS firewall state for the hub's TCP port.
type Status struct {
	OS          string `json:"os"`
	Firewall    string `json:"firewall"`
	State       string `json:"state"`
	Port        int    `json:"port"`
	Summary     string `json:"summary"`
	OpenCommand string `json:"open_command,omitempty"`
}

// OpenOptions configures Open.
type OpenOptions struct {
	// PublicProfile (Windows only) also allows inbound connections on Public networks
	// in addition to Private networks.
	PublicProfile bool
}

// RuleName returns the deterministic firewall rule name for a hub port.
func RuleName(port int) string {
	return fmt.Sprintf("Syre Hub (TCP %d)", port)
}

func parseWindowsFirewallStatus(ruleOut, profileOut string, port int, exePath string) Status {
	st := Status{
		OS:          "windows",
		Firewall:    "Windows Defender Firewall",
		Port:        port,
		OpenCommand: "syre firewall open",
	}

	// Check if firewall profiles are all OFF.
	lowProf := strings.ToLower(profileOut)
	hasOn := strings.Contains(lowProf, "state") && strings.Contains(lowProf, "on")
	if strings.TrimSpace(profileOut) != "" && !hasOn && strings.Contains(lowProf, "off") {
		st.State = StateInactive
		st.Summary = "Windows Defender Firewall is off"
		st.OpenCommand = ""
		return st
	}

	// Check if our rule exists and is enabled + allow.
	lowRule := strings.ToLower(ruleOut)
	if strings.Contains(lowRule, strings.ToLower(RuleName(port))) &&
		strings.Contains(lowRule, "enabled:") &&
		strings.Contains(lowRule, "allow") {
		if !strings.Contains(lowRule, "enabled:                              no") &&
			!strings.Contains(lowRule, "enabled:\tno") &&
			!hasDisabledField(lowRule) {
			st.State = StateAllowed
			st.Summary = fmt.Sprintf("Windows Defender Firewall allows TCP %d", port)
			st.OpenCommand = ""
			return st
		}
	}

	st.State = StateBlocked
	st.Summary = fmt.Sprintf("Windows Defender Firewall may block inbound TCP %d (run `syre firewall open`)", port)
	return st
}

func hasDisabledField(low string) bool {
	for _, line := range strings.Split(low, "\n") {
		trimmed := strings.TrimSpace(line)
		if strings.HasPrefix(trimmed, "enabled:") {
			val := strings.TrimSpace(strings.TrimPrefix(trimmed, "enabled:"))
			if val == "no" {
				return true
			}
		}
	}
	return false
}

func parseDarwinFirewallStatus(globalOut, listOut string, port int, exePath string) Status {
	st := Status{
		OS:       "darwin",
		Firewall: "macOS Application Firewall",
		Port:     port,
	}
	lowGlobal := strings.ToLower(globalOut)
	if strings.Contains(lowGlobal, "disabled") || strings.Contains(lowGlobal, "state = 0") {
		st.State = StateInactive
		st.Summary = "macOS Application Firewall is off"
		return st
	}
	if strings.Contains(lowGlobal, "enabled") || strings.Contains(lowGlobal, "state = 1") || strings.Contains(lowGlobal, "state = 2") {
		if exePath != "" {
			lines := strings.Split(listOut, "\n")
			for i, line := range lines {
				if !strings.Contains(line, exePath) {
					continue
				}
				combined := strings.ToLower(line)
				if i+1 < len(lines) {
					combined += " " + strings.ToLower(lines[i+1])
				}
				if strings.Contains(combined, "allow incoming") {
					st.State = StateAllowed
					st.Summary = "macOS Application Firewall allows syre"
					return st
				}
			}
		}
		st.State = StateBlocked
		st.Summary = "macOS Application Firewall is enabled and may block syre"
		st.OpenCommand = "syre firewall open"
		return st
	}
	st.State = StateUnknown
	st.Summary = "Could not determine macOS firewall state"
	return st
}

func parseUFWStatus(out string, port int) Status {
	st := Status{
		OS:       "linux",
		Firewall: "ufw",
		Port:     port,
	}
	low := strings.ToLower(out)
	if strings.Contains(low, "status: inactive") {
		st.State = StateInactive
		st.Summary = "ufw firewall is inactive"
		return st
	}
	if strings.Contains(low, "status: active") {
		pStr := strconv.Itoa(port)
		for _, line := range strings.Split(low, "\n") {
			// "To  Action  From": the rule's port is the whole first column (443 or
			// 443/tcp, never 8443/tcp, and "(v6)" after it for IPv6), its action the next.
			f := strings.Fields(line)
			if len(f) >= 3 && f[1] == "(v6)" {
				f = append(f[:1], f[2:]...)
			}
			if len(f) >= 2 && (f[0] == pStr || f[0] == pStr+"/tcp") && f[1] == "allow" {
				st.State = StateAllowed
				st.Summary = fmt.Sprintf("ufw allows TCP %d", port)
				return st
			}
		}
		st.State = StateBlocked
		st.Summary = fmt.Sprintf("ufw is active and may block TCP %d", port)
		st.OpenCommand = fmt.Sprintf("sudo ufw allow %d/tcp", port)
		return st
	}
	st.State = StateUnknown
	st.Summary = "Could not determine ufw state (requires sudo)"
	st.OpenCommand = fmt.Sprintf("sudo ufw allow %d/tcp", port)
	return st
}

func parseFirewalldStatus(stateOut, portsOut string, port int) Status {
	st := Status{
		OS:       "linux",
		Firewall: "firewalld",
		Port:     port,
	}
	if strings.TrimSpace(strings.ToLower(stateOut)) != "running" {
		st.State = StateInactive
		st.Summary = "firewalld is not running"
		return st
	}
	needle := fmt.Sprintf("%d/tcp", port)
	for _, tok := range strings.Fields(portsOut) {
		if tok == needle {
			st.State = StateAllowed
			st.Summary = fmt.Sprintf("firewalld allows TCP %d", port)
			return st
		}
	}
	st.State = StateBlocked
	st.Summary = fmt.Sprintf("firewalld is running and may block TCP %d", port)
	st.OpenCommand = fmt.Sprintf("sudo firewall-cmd --add-port=%d/tcp --permanent && sudo firewall-cmd --reload", port)
	return st
}
