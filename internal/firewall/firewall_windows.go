//go:build windows

package firewall

import (
	"fmt"
	"strconv"
	"strings"

	"github.com/BryanSant/syre/internal/executil"
)

// Detect inspects Windows Defender Firewall without requiring Administrator privileges.
func Detect(exePath string, port int) Status {
	ruleOut, _ := executil.Command("netsh", "advfirewall", "firewall", "show", "rule", "name="+RuleName(port)).CombinedOutput()
	profOut, _ := executil.Command("netsh", "advfirewall", "show", "allprofiles", "state").CombinedOutput()
	return parseWindowsFirewallStatus(string(ruleOut), string(profOut), port, exePath)
}

// Open adds an inbound Windows Defender Firewall rule scoped to exePath and TCP port.
// By default it opens only the Private network profile; set opts.PublicProfile for Public too.
func Open(exePath string, port int, opts OpenOptions) error {
	profile := "private"
	if opts.PublicProfile {
		profile = "private,public"
	}
	ruleName := RuleName(port)
	addArgs := []string{
		"advfirewall", "firewall", "add", "rule",
		"name=" + ruleName,
		"dir=in",
		"action=allow",
		"protocol=TCP",
		"localport=" + strconv.Itoa(port),
		"profile=" + profile,
	}
	if strings.TrimSpace(exePath) != "" {
		addArgs = append(addArgs, "program="+exePath)
	}

	// First try directly (succeeds if already running elevated).
	_ = executil.Command("netsh", "advfirewall", "firewall", "delete", "rule", "name="+ruleName).Run()
	if out, err := executil.Command("netsh", addArgs...).CombinedOutput(); err == nil {
		return nil
	} else if !isElevationError(string(out)) {
		return fmt.Errorf("netsh failed: %v (%s)", err, strings.TrimSpace(string(out)))
	}

	// Not elevated: trigger a single UAC prompt via PowerShell Start-Process -Verb RunAs.
	psArgList := quotePSArgList(addArgs)
	script := fmt.Sprintf(
		`$p = Start-Process -FilePath 'netsh.exe' -ArgumentList %s -Verb RunAs -WindowStyle Hidden -Wait -PassThru; exit $p.ExitCode`,
		psArgList,
	)
	cmd := executil.Command("powershell.exe", "-NoProfile", "-NonInteractive", "-Command", script)
	if out, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("elevated firewall update failed (did you decline the UAC prompt?): %v %s", err, strings.TrimSpace(string(out)))
	}
	return nil
}

func isElevationError(out string) bool {
	low := strings.ToLower(out)
	return strings.Contains(low, "elevation") || strings.Contains(low, "administrator") || strings.Contains(low, "access is denied")
}

func quotePSArgList(args []string) string {
	quoted := make([]string, len(args))
	for i, a := range args {
		// Inside a PowerShell single-quoted string, single quotes are doubled.
		// Wrap values containing spaces in inner double quotes for netsh.
		v := a
		if strings.ContainsAny(v, " \t") {
			v = `"` + v + `"`
		}
		quoted[i] = "'" + strings.ReplaceAll(v, "'", "''") + "'"
	}
	return "@(" + strings.Join(quoted, ",") + ")"
}
