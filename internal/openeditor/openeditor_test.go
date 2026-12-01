package openeditor

import (
	"errors"
	"os"
	"reflect"
	"strings"
	"testing"
)

func TestCommandDefaultsPerOS(t *testing.T) {
	for _, c := range []struct {
		goos, path string
		want       []string
	}{
		{"darwin", "/Users/u/a b.go", []string{"open", "-t", "/Users/u/a b.go"}},
		{"linux", "/home/u/a.go", []string{"xdg-open", "/home/u/a.go"}},
		{"windows", `C:\Users\u\a b.go`, []string{"rundll32", "url.dll,FileProtocolHandler", `C:\Users\u\a b.go`}},
		{"windows", `\\host\share\a.go`, []string{"rundll32", "url.dll,FileProtocolHandler", `\\host\share\a.go`}},
	} {
		got, err := Command(c.goos, "", c.path, 0)
		if err != nil || !reflect.DeepEqual(got, c.want) {
			t.Errorf("%s: %q, %v; want %q", c.goos, got, err, c.want)
		}
	}
	if _, err := Command("plan9", "", "/x", 1); err == nil {
		t.Error("unsupported OS opened a file")
	}
}

func TestCommandRefusesRelativeAndOptionLikePaths(t *testing.T) {
	for _, c := range []struct{ goos, path string }{
		{"linux", "-n"}, {"linux", "a.go"}, {"darwin", "../a"}, {"linux", ""},
		{"windows", `\x`}, {"windows", `a.go`}, {"windows", `\\.\pipe\x`}, {"windows", `\\?\C:\x`}, {"windows", "/x"},
	} {
		if _, err := Command(c.goos, "", c.path, 1); err == nil {
			t.Errorf("%s %q was accepted", c.goos, c.path)
		}
		if _, err := Command(c.goos, "code {path}", c.path, 1); err == nil {
			t.Errorf("%s %q was accepted with a command", c.goos, c.path)
		}
	}
}

func TestCommandOverrideSubstitutesWithoutAShell(t *testing.T) {
	path := "/home/u/my dir/$(touch x); `id`.go"
	for _, c := range []struct {
		command string
		line    int
		want    []string
	}{
		{"code -g {path}:{line}", 12, []string{"code", "-g", path + ":12"}},
		{"code -g {path}:{line}", 0, []string{"code", "-g", path + ":1"}},
		{"zed {path}", 3, []string{"zed", path}},
		{"subl", 3, []string{"subl", path}},
		{`"/Applications/My Editor/bin/ed" --new-window`, 3, []string{"/Applications/My Editor/bin/ed", "--new-window", path}},
		{"nvim-qt -- +{line} {path}", 7, []string{"nvim-qt", "--", "+7", path}},
		{"ed '' x", 1, []string{"ed", "", "x", path}},
	} {
		got, err := Command("linux", c.command, path, c.line)
		if err != nil || !reflect.DeepEqual(got, c.want) {
			t.Errorf("%q: %q, %v; want %q", c.command, got, err, c.want)
		}
	}
	for _, bad := range []string{"{path}", `code "unterminated`, "{line} x"} {
		if _, err := Command("linux", bad, path, 1); err == nil {
			t.Errorf("%q was accepted", bad)
		}
	}
}

func TestSplitKeepsBackslashes(t *testing.T) {
	got, err := Split(`C:\Program Files\x.exe`)
	if err != nil || len(got) != 2 || got[0] != `C:\Program` {
		t.Fatalf("%q %v", got, err)
	}
	got, _ = Split(`"C:\Program Files\x.exe" -g {path}`)
	if len(got) != 3 || got[0] != `C:\Program Files\x.exe` {
		t.Fatalf("%q", got)
	}
}

func TestLauncherStartsTheArgvDirectly(t *testing.T) {
	var got []string
	l := Launcher{GOOS: "darwin", Detect: none, Start: func(argv []string) error { got = argv; return nil }}
	if _, err := l.Open("/a/b.go", 4); err != nil || !reflect.DeepEqual(got, []string{"open", "-t", "/a/b.go"}) {
		t.Fatalf("%q %v", got, err)
	}
	l.Command = "zed {path}:{line}"
	if _, err := l.Open("/a/b.go", 4); err != nil || !reflect.DeepEqual(got, []string{"zed", "/a/b.go:4"}) {
		t.Fatalf("%q %v", got, err)
	}
	boom := errors.New("boom")
	l.Start = func([]string) error { return boom }
	if _, err := l.Open("/a/b.go", 1); !errors.Is(err, boom) {
		t.Fatalf("%v", err)
	}
	called := false
	l.Start = func([]string) error { called = true; return nil }
	if _, err := l.Open("rel.go", 1); err == nil || called {
		t.Fatal("a relative path was started")
	}
}

func TestStartProcessReportsAMissingProgram(t *testing.T) {
	err := startProcess([]string{"/nonexistent/syre-editor"})
	if err == nil || !strings.Contains(err.Error(), "syre-editor") {
		t.Fatalf("%v", err)
	}
}

func TestRunnableFilesAreRefusedByTheOSOpener(t *testing.T) {
	for _, c := range []struct {
		goos, path string
		mode       os.FileMode
		want       bool
	}{
		{"windows", `C:\repo\setup.EXE`, 0, true},
		{"windows", `C:\repo\run.bat`, 0, true},
		{"windows", `C:\repo\link.lnk`, 0, true},
		{"windows", `C:\repo\main.go`, 0, false},
		{"windows", `C:\repo.d\README`, 0, false},
		{"linux", "/repo/app.desktop", 0o644, true},
		{"linux", "/repo/tool.AppImage", 0o755, true},
		{"linux", "/repo/build.sh", 0o755, true}, // executable bit
		{"linux", "/repo/build.sh", 0o644, false},
		{"linux", "/repo/main.go", 0o644, false},
	} {
		if got := Runnable(c.goos, c.path, c.mode); got != c.want {
			t.Errorf("Runnable(%s, %q, %v) = %v, want %v", c.goos, c.path, c.mode, got, c.want)
		}
	}
	started := false
	l := Launcher{GOOS: "windows", Detect: none, Start: func([]string) error { started = true; return nil }}
	if _, err := l.Open(`C:\repo\setup.exe`, 1); err == nil || started {
		t.Fatalf("Open(setup.exe) = %v, started %v; want refused", err, started)
	}
	l.Command = "notepad {path}" // an editor.command opens anything: it is the user's own editor
	if _, err := l.Open(`C:\repo\setup.exe`, 1); err != nil || !started {
		t.Fatalf("Open with editor.command = %v, started %v", err, started)
	}
}

func none() []Installed { return nil }
