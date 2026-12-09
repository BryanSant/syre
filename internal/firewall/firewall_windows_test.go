//go:build windows

package firewall

import (
	"encoding/base64"
	"encoding/binary"
	"regexp"
	"strings"
	"testing"
	"unicode/utf16"

	"github.com/BryanSant/syre/internal/executil"
)

// The elevated open deletes the rule before it adds it, so opening twice without
// elevation leaves one rule, not two.
func TestElevatedReplaceScriptDeletesFirst(t *testing.T) {
	name := RuleName(8443)
	script := elevatedReplaceScript(name, []string{"advfirewall", "firewall", "add", "rule", "name=" + name, "program=C:\\Program Files\\it's\\syre.exe"})
	m := regexp.MustCompile(`'-EncodedCommand','([A-Za-z0-9+/=]+)'`).FindStringSubmatch(script)
	if m == nil {
		t.Fatalf("no encoded command in %s", script)
	}
	raw, err := base64.StdEncoding.DecodeString(m[1])
	if err != nil {
		t.Fatal(err)
	}
	u := make([]uint16, len(raw)/2)
	for i := range u {
		u[i] = binary.LittleEndian.Uint16(raw[2*i:])
	}
	inner := string(utf16.Decode(u))
	del := strings.Index(inner, "netsh advfirewall firewall delete rule 'name="+name+"'")
	add := strings.Index(inner, "netsh 'advfirewall' 'firewall' 'add' 'rule'")
	if del < 0 || add < 0 || del > add {
		t.Fatalf("inner script does not delete, then add:\n%s", inner)
	}
	// The inner script parses as PowerShell (quotes in the program path included).
	check := "$e = $null; [void][System.Management.Automation.Language.Parser]::ParseInput(" +
		"[Text.Encoding]::Unicode.GetString([Convert]::FromBase64String('" + m[1] + "')), [ref]$null, [ref]$e); $e.Count"
	out, err := executil.Command("powershell.exe", "-NoProfile", "-NonInteractive", "-Command", check).Output()
	if err != nil {
		t.Skipf("powershell unavailable: %v", err)
	}
	if strings.TrimSpace(string(out)) != "0" {
		t.Fatalf("inner script has %s parse errors:\n%s", strings.TrimSpace(string(out)), inner)
	}
}
