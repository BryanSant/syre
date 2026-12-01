package openeditor

import (
	"errors"
	"os"
	"path"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

// fakeEnv is a machine with exactly the files in have.
func fakeEnv(goos string, have ...string) Env {
	set := map[string]bool{}
	for _, h := range have {
		set[h] = true
	}
	return Env{
		GOOS: goos,
		Home: "/home/u",
		Getenv: func(k string) string {
			return map[string]string{
				"LOCALAPPDATA":      `C:\Users\u\AppData\Local`,
				"ProgramFiles":      `C:\Program Files`,
				"ProgramFiles(x86)": `C:\Program Files (x86)`,
				"USERPROFILE":       `C:\Users\u`,
			}[k]
		},
		Exists: func(p string) bool { return set[p] },
		Glob: func(pat string) []string {
			var out []string
			for h := range set {
				if ok, _ := path.Match(strings.ReplaceAll(pat, `\`, "/"), strings.ReplaceAll(h, `\`, "/")); ok {
					out = append(out, h)
				}
			}
			return out
		},
		LookPath: func(name string) (string, error) {
			if p := "/usr/bin/" + name; set["PATH:"+p] {
				return p, nil
			}
			return "", errors.New("not found")
		},
	}
}

func ids(list []Installed) []string {
	var out []string
	for _, e := range list {
		out = append(out, e.ID+"="+e.Program)
	}
	return out
}

func TestDetectMacFindsBundlesInPreferenceOrder(t *testing.T) {
	env := fakeEnv("darwin",
		"/Applications/Zed.app/Contents/MacOS/cli",
		"/home/u/Applications/Cursor.app/Contents/Resources/app/bin/cursor",
		"/Applications/Visual Studio Code.app/Contents/Resources/app/bin/code",
		"/Applications/GoLand.app/Contents/MacOS/goland",
		"/usr/bin/code", // PATH is never needed on macOS
	)
	env.Spotlight = nil
	got := ids(Detect(env))
	want := []string{
		"vscode=/Applications/Visual Studio Code.app/Contents/Resources/app/bin/code",
		"cursor=/home/u/Applications/Cursor.app/Contents/Resources/app/bin/cursor",
		"zed=/Applications/Zed.app/Contents/MacOS/cli",
		"goland=/Applications/GoLand.app/Contents/MacOS/goland",
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got %q\nwant %q", got, want)
	}
}

func TestDetectMacAsksSpotlightOnceForMovedApps(t *testing.T) {
	env := fakeEnv("darwin", "/Volumes/Tools/My Code.app/Contents/Resources/app/bin/code")
	calls := 0
	env.Spotlight = func(bundleIDs []string) []string {
		calls++
		if len(bundleIDs) < 5 {
			t.Errorf("Spotlight asked for %q only", bundleIDs)
		}
		return []string{"/Volumes/Tools/My Code.app"}
	}
	got := ids(Detect(env))
	if calls != 1 || len(got) != 1 || got[0] != "vscode=/Volumes/Tools/My Code.app/Contents/Resources/app/bin/code" {
		t.Fatalf("calls %d, got %q", calls, got)
	}
}

func TestDetectWindowsUsesInstallFoldersNotCmdWrappers(t *testing.T) {
	env := fakeEnv("windows",
		`C:\Program Files\Notepad++\notepad++.exe`,
		`C:\Users\u\AppData\Local\Programs\Microsoft VS Code\Code.exe`,
		`C:\Users\u\AppData\Local\Programs\Microsoft VS Code\bin\code.cmd`,
		`C:\Program Files\JetBrains\GoLand 2025.1\bin\goland64.exe`,
		`C:\Program Files\JetBrains\GoLand 2025.3\bin\goland64.exe`,
	)
	got := ids(Detect(env))
	want := []string{
		`vscode=C:\Users\u\AppData\Local\Programs\Microsoft VS Code\Code.exe`,
		`notepadpp=C:\Program Files\Notepad++\notepad++.exe`,
		`goland=C:\Program Files\JetBrains\GoLand 2025.3\bin\goland64.exe`, // the newest
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got %q\nwant %q", got, want)
	}
	// An unset variable never turns into a relative path.
	env.Getenv = func(string) string { return "" }
	if got := Detect(env); len(got) != 0 {
		t.Fatalf("got %q with no environment", ids(got))
	}
}

func TestDetectLinuxLooksBeyondAMinimalPath(t *testing.T) {
	env := fakeEnv("linux",
		"PATH:/usr/bin/subl",
		"/snap/bin/code",                            // not on the service's PATH
		"/home/u/.local/bin/zed",                    // ~/.local/bin
		"/var/lib/flatpak/exports/bin/org.kde.kate", // flatpak export
		"/home/u/.local/share/JetBrains/Toolbox/scripts/idea",
	)
	got := ids(Detect(env))
	want := []string{
		"vscode=/snap/bin/code",
		"sublime=/usr/bin/subl",
		"zed=/home/u/.local/bin/zed",
		"idea=/home/u/.local/share/JetBrains/Toolbox/scripts/idea",
		"kate=/var/lib/flatpak/exports/bin/org.kde.kate",
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got %q\nwant %q", got, want)
	}
}

func TestNotepadPlusPlusIsWindowsOnly(t *testing.T) {
	if got := Detect(fakeEnv("linux", "/usr/bin/notepad++")); len(got) != 0 {
		t.Fatalf("got %q", ids(got))
	}
}

func TestEditorArgsOpenAtTheLine(t *testing.T) {
	p := "/repo/my dir/a.go"
	for id, want := range map[string][]string{
		"vscode":    {"BIN", "-g", p + ":12"},
		"cursor":    {"BIN", "-g", p + ":12"},
		"windsurf":  {"BIN", "-g", p + ":12"},
		"notepadpp": {"BIN", "-n12", p},
		"neovide":   {"BIN", "--", "+12", p},
		"nvim-qt":   {"BIN", "--", "+12", p},
		"sublime":   {"BIN", p + ":12"},
		"zed":       {"BIN", p + ":12"},
		"goland":    {"BIN", "--line", "12", p},
		"kate":      {"BIN", "-l", "12", p},
	} {
		e, ok := EditorByID(id)
		if !ok {
			t.Fatalf("no editor %s", id)
		}
		got, err := editorArgv("linux", Installed{Editor: e, Program: "BIN"}, p, 12)
		if err != nil || !reflect.DeepEqual(got, want) {
			t.Errorf("%s: %q %v; want %q", id, got, err, want)
		}
	}
}

func TestResolveChoices(t *testing.T) {
	vs, _ := EditorByID("vscode")
	zed, _ := EditorByID("zed")
	list := []Installed{{Editor: vs, Program: "/c"}, {Editor: zed, Program: "/z"}}
	detect := func() []Installed { return list }
	for _, c := range []struct {
		app, command string
		detect       func() []Installed
		kind, id     string
		err          bool
	}{
		{"", "", detect, "editor", "vscode", false},
		{"auto", "", detect, "editor", "vscode", false},
		{"zed", "", detect, "editor", "zed", false},
		{"sublime", "", detect, "editor", "vscode", false}, // not installed: Automatic
		{"system", "", detect, AppSystem, "", false},
		{"custom", "subl {path}", detect, AppCustom, "", false},
		{"custom", "", detect, "", "", true},
		{"", "subl {path}", detect, AppCustom, "", false}, // $SYRE_EDITOR_COMMAND alone
		{"", "", none, AppSystem, "", false},
	} {
		r, err := Launcher{App: c.app, Command: c.command, Detect: c.detect}.Resolve()
		if (err != nil) != c.err || r.Kind != c.kind || r.Editor.ID != c.id {
			t.Errorf("%q/%q: %+v %v", c.app, c.command, r, err)
		}
	}
}

func TestOpenStartsTheDetectedEditor(t *testing.T) {
	vs, _ := EditorByID("vscode")
	var got []string
	l := Launcher{GOOS: "windows", Detect: func() []Installed { return []Installed{{Editor: vs, Program: `C:\VS\Code.exe`}} },
		Start: func(argv []string) error { got = argv; return nil }}
	r, err := l.Open(`C:\repo\setup.exe`, 3) // an editor opens a program file, it never runs it
	if err != nil || r.Name() != "Visual Studio Code" || !reflect.DeepEqual(got, []string{`C:\VS\Code.exe`, "-g", `C:\repo\setup.exe:3`}) {
		t.Fatalf("%q %v", got, err)
	}
}

func TestOpenRemote(t *testing.T) {
	home := t.TempDir()
	vs, _ := EditorByID("vscode")
	cursor, _ := EditorByID("cursor")
	zed, _ := EditorByID("zed")
	subl, _ := EditorByID("sublime")
	kate, _ := EditorByID("kate")
	neo, _ := EditorByID("neovide")
	var got []string
	open := func(e Editor, host, goos, p string) error {
		got = nil
		l := Launcher{Home: home, Detect: func() []Installed { return []Installed{{Editor: e, Program: "BIN"}} },
			Start: func(argv []string) error { got = argv; return nil }}
		_, err := l.OpenRemote(host, goos, p, 7)
		return err
	}
	// VS Code needs the Remote-SSH extension.
	if err := open(vs, "box", "linux", "/r/a.go"); !errors.Is(err, ErrNoRemote) || got != nil {
		t.Fatalf("VS Code without Remote-SSH: %v %q", err, got)
	}
	if err := os.MkdirAll(filepath.Join(home, ".vscode", "extensions", "ms-vscode-remote.remote-ssh-0.120.0"), 0o755); err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		e          Editor
		host, goos string
		p          string
		want       []string
	}{
		{vs, "me@box", "linux", "/r/a b.go", []string{"BIN", "--remote", "ssh-remote+me@box", "-g", "/r/a b.go:7"}},
		{cursor, "box", "windows", `C:\r\a.go`, []string{"BIN", "--remote", "ssh-remote+box", "-g", "/C:/r/a.go:7"}},
		{zed, "box", "linux", "/r/a.go", []string{"BIN", "ssh://box/r/a.go"}},
		{kate, "box", "linux", "/r/a.go", []string{"BIN", "-l", "7", "sftp://box/r/a.go"}},
		{neo, "box", "darwin", "/r/a.go", []string{"BIN", "--", "+7", "scp://box//r/a.go"}},
	} {
		if err := open(c.e, c.host, c.goos, c.p); err != nil || !reflect.DeepEqual(got, c.want) {
			t.Errorf("%s: %q %v; want %q", c.e.ID, got, err, c.want)
		}
	}
	if err := open(subl, "box", "linux", "/r/a.go"); !errors.Is(err, ErrNoRemote) {
		t.Errorf("Sublime remote: %v", err)
	}
	for _, bad := range []string{"-oProxyCommand=x", "box/../x", "box name", "", "box?x"} {
		if err := open(zed, bad, "linux", "/r/a.go"); err == nil || got != nil {
			t.Errorf("host %q was accepted: %q", bad, got)
		}
	}
	if err := open(zed, "box", "linux", "r/a.go"); err == nil {
		t.Error("a relative remote path was accepted")
	}
}

func TestExpandWindows(t *testing.T) {
	env := fakeEnv("windows")
	if got := expandWindows(env, `%ProgramFiles(x86)%\N\n.exe`); got != `C:\Program Files (x86)\N\n.exe` {
		t.Fatal(got)
	}
	if got := expandWindows(env, `%NOPE%\x`); got != "" {
		t.Fatal(got)
	}
}
