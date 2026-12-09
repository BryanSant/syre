//go:build windows

package firewall

import (
	"encoding/base64"
	"encoding/binary"
	"fmt"
	"strconv"
	"strings"
	"unicode/utf16"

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
		return fmt.Errorf("netsh failed: %w (%s)", err, strings.TrimSpace(string(out)))
	}

	// Not elevated, so the delete above failed too: one UAC prompt runs both, so a
	// repeated open replaces the rule instead of adding another.
	cmd := executil.Command("powershell.exe", "-NoProfile", "-NonInteractive", "-Command", elevatedReplaceScript(ruleName, addArgs))
	if out, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("elevated firewall update failed (did you decline the UAC prompt?): %w %s", err, strings.TrimSpace(string(out)))
	}
	return nil
}

// elevatedReplaceScript is the PowerShell that starts an elevated PowerShell (one UAC
// prompt) which deletes the rule named ruleName and runs `netsh <addArgs>`. The inner
// script travels as -EncodedCommand, so no quoting stands between it and netsh.
func elevatedReplaceScript(ruleName string, addArgs []string) string {
	inner := "netsh advfirewall firewall delete rule " + psQuote("name="+ruleName) + " | Out-Null\n" +
		"netsh " + psQuoteAll(addArgs) + "\nexit $LASTEXITCODE"
	return "$p = Start-Process -FilePath 'powershell.exe' -ArgumentList '-NoProfile','-NonInteractive','-EncodedCommand','" +
		encodePS(inner) + "' -Verb RunAs -WindowStyle Hidden -Wait -PassThru; exit $p.ExitCode"
}

// encodePS is script as -EncodedCommand takes it: base64 of its UTF-16LE.
func encodePS(script string) string {
	u := utf16.Encode([]rune(script))
	b := make([]byte, 2*len(u))
	for i, c := range u {
		binary.LittleEndian.PutUint16(b[2*i:], c)
	}
	return base64.StdEncoding.EncodeToString(b)
}

// psQuote quotes s as a PowerShell single-quoted (verbatim) string; PowerShell passes
// an argument with spaces (program=C:\Program Files\...) to netsh in double quotes.
func psQuote(s string) string { return "'" + strings.ReplaceAll(s, "'", "''") + "'" }

func psQuoteAll(args []string) string {
	q := make([]string, len(args))
	for i, a := range args {
		q[i] = psQuote(a)
	}
	return strings.Join(q, " ")
}

func isElevationError(out string) bool {
	low := strings.ToLower(out)
	return strings.Contains(low, "elevation") || strings.Contains(low, "administrator") || strings.Contains(low, "access is denied")
}
