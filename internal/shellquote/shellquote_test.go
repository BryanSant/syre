package shellquote

import "testing"

func TestPOSIX(t *testing.T) {
	if got := POSIX("it's"); got != `'it'\''s'` {
		t.Errorf("POSIX = %s", got)
	}
	for in, want := range map[string]string{
		"/usr/bin/syred":   "/usr/bin/syred",
		"a=b,c:d@e%f+g":    "a=b,c:d@e%f+g",
		"":                 "''",
		"/opt/my app/bin":  "'/opt/my app/bin'",
		"$HOME":            "'$HOME'",
		`C:\syre\syre.exe`: `'C:\syre\syre.exe'`,
	} {
		if got := POSIXWord(in); got != want {
			t.Errorf("POSIXWord(%q) = %s, want %s", in, got, want)
		}
	}
}

func TestPowerShell(t *testing.T) {
	if got := PowerShell(`C:\it's`); got != `'C:\it''s'` {
		t.Errorf("PowerShell = %s", got)
	}
}

func TestWindowsArg(t *testing.T) {
	for in, want := range map[string]string{
		`C:\syre\syre.exe`:      `C:\syre\syre.exe`,
		"":                      `""`,
		`C:\Program Files\syre`: `"C:\Program Files\syre"`,
		`C:\Program Files\dir\`: `"C:\Program Files\dir\\"`,
		`say "hi"`:              `"say \"hi\""`,
		`a\"b c`:                `"a\\\"b c"`,
	} {
		if got := WindowsArg(in); got != want {
			t.Errorf("WindowsArg(%q) = %s, want %s", in, got, want)
		}
	}
}
