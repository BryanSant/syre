package winapp

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/BryanSant/syre/internal/desktop"
)

type regKey struct {
	hive      Hive
	key, name string
}

func fakeReg(values map[regKey]string) RegString {
	return func(h Hive, key, name string) (string, bool) {
		v, ok := values[regKey{h, key, name}]
		return v, ok
	}
}

const clientKey = `Microsoft\EdgeUpdate\Clients\{F3017226-FE2A-4295-8BDF-00C3A9A7E4C5}`

func TestRuntimeVersion(t *testing.T) {
	for _, tc := range []struct {
		name   string
		values map[regKey]string
		want   string
	}{
		{"none", nil, ""},
		{"machine 32-bit view", map[regKey]string{{LocalMachine, `SOFTWARE\WOW6432Node\` + clientKey, "pv"}: "131.0.2903.70"}, "131.0.2903.70"},
		{"machine 64-bit view", map[regKey]string{{LocalMachine, `SOFTWARE\` + clientKey, "pv"}: "131.0.2903.70"}, "131.0.2903.70"},
		{"per user", map[regKey]string{{CurrentUser, `Software\` + clientKey, "pv"}: "130.0.1"}, "130.0.1"},
		// An uninstalled runtime leaves pv 0.0.0.0 or empty behind.
		{"uninstalled", map[regKey]string{
			{LocalMachine, `SOFTWARE\WOW6432Node\` + clientKey, "pv"}: "0.0.0.0",
			{CurrentUser, `Software\` + clientKey, "pv"}:              " ",
		}, ""},
		{"uninstalled per machine, installed per user", map[regKey]string{
			{LocalMachine, `SOFTWARE\WOW6432Node\` + clientKey, "pv"}: "0.0.0.0",
			{CurrentUser, `Software\` + clientKey, "pv"}:              "129.0.0.1",
		}, "129.0.0.1"},
		// Another EdgeUpdate client (Edge itself) is not the runtime.
		{"edge browser only", map[regKey]string{{LocalMachine, `SOFTWARE\WOW6432Node\Microsoft\EdgeUpdate\Clients\{56EB18F8-B008-4CBD-B6D2-8C97FE7E9062}`, "pv"}: "131.0"}, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := RuntimeVersion(fakeReg(tc.values)); got != tc.want {
				t.Errorf("RuntimeVersion = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestInstanceFor(t *testing.T) {
	a := InstanceFor(`C:\Users\Ann\.syre`)
	if !strings.HasPrefix(a.Mutex, `Local\Syre.App.`) || !strings.HasPrefix(a.Class, "Syre.App.") {
		t.Fatalf("names %+v", a)
	}
	if strings.TrimPrefix(a.Mutex, `Local\`) != a.Class {
		t.Errorf("mutex and class differ in their id: %+v", a)
	}
	// One home, however it is spelled.
	for _, same := range []string{`c:\users\ann\.syre`, `C:\Users\Ann\.syre\`, `C:/Users/Ann/.syre`, `C:\Users\Ann\x\..\.syre`} {
		if got := InstanceFor(same); got != a {
			t.Errorf("InstanceFor(%q) = %+v, want %+v", same, got, a)
		}
	}
	// Another home is another app.
	if b := InstanceFor(`C:\Users\Ann\dev-syre`); b == a {
		t.Errorf("two homes share %+v", a)
	}
	// Window class names are at most 256 characters; ours are short.
	if len(a.Class) > 64 {
		t.Errorf("class %q is long", a.Class)
	}
}

func TestWindowState(t *testing.T) {
	path := filepath.Join(t.TempDir(), "Syre", "window.json")
	if _, ok := LoadWindowState(path); ok {
		t.Fatal("state without a file")
	}
	want := WindowState{X: -1200, Y: 40, Width: 1100, Height: 700, Maximized: true}
	if err := SaveWindowState(path, want); err != nil {
		t.Fatal(err)
	}
	got, ok := LoadWindowState(path)
	if !ok || got != want {
		t.Fatalf("LoadWindowState = %+v, %v; want %+v", got, ok, want)
	}
	if _, err := os.Stat(path + ".tmp"); err == nil {
		t.Error("left the temp file")
	}

	// A minimized window's bounds, or a corrupt file, are not restored.
	if err := SaveWindowState(path, WindowState{X: -32000, Y: -32000, Width: 160, Height: 28}); err == nil {
		t.Error("saved a minimized window's bounds")
	}
	for _, bad := range []string{"", "{", `{"x":0,"y":0,"width":10,"height":10}`, `{"x":99999,"y":0,"width":800,"height":600}`} {
		_ = os.WriteFile(path, []byte(bad), 0o600)
		if s, ok := LoadWindowState(path); ok {
			t.Errorf("LoadWindowState(%q) = %+v", bad, s)
		}
	}
	if !DefaultWindow.Valid() {
		t.Error("the default window is not valid")
	}
	if !DefaultWindow.Maximized {
		t.Error("the default window should start maximized")
	}
}

type fakeHost struct {
	notified []desktop.Message
	evals    []string
	opened   []string
}

func (h *fakeHost) Notify(m desktop.Message) error { h.notified = append(h.notified, m); return nil }
func (h *fakeHost) Eval(s string)                  { h.evals = append(h.evals, s) }
func (h *fakeHost) OpenExternal(u string) error    { h.opened = append(h.opened, u); return nil }
func (h *fakeHost) none() bool                     { return len(h.notified)+len(h.evals)+len(h.opened) == 0 }
func (h *fakeHost) reset()                         { *h = fakeHost{} }
func (h *fakeHost) evalled(sub string) bool {
	return slices.ContainsFunc(h.evals, func(s string) bool { return strings.Contains(s, sub) })
}
func (h *fakeHost) String() string                 { return strings.Join(append(h.evals, h.opened...), "; ") }
func handle(h *fakeHost, source, raw string) error { return HandleMessage(hub, source, raw, h) }

const hub = "http://127.0.0.1:8420"

func TestHandleMessage(t *testing.T) {
	h := &fakeHost{}

	if err := handle(h, hub+"/work", `{"type":"notify","title":"Done","body":"SYR-1 finished","url":"/work/t1"}`); err != nil {
		t.Fatal(err)
	}
	if len(h.notified) != 1 || h.notified[0].Title != "Done" || h.notified[0].URL != "/work/t1" {
		t.Fatalf("notify: %+v", h.notified)
	}

	for _, typ := range []string{"permission", "requestPermission"} {
		h.reset()
		if err := handle(h, hub+"/settings", `{"type":"`+typ+`","id":7}`); err != nil {
			t.Fatal(err)
		}
		if len(h.evals) != 1 || !h.evalled(`"id":7`) || !h.evalled(`"state":"granted"`) || !h.evalled(`"type":"permission"`) || !h.evalled("syrehost") {
			t.Errorf("%s answered %v", typ, h.evals)
		}
	}

	h.reset()
	if err := handle(h, hub+"/", `{"type":"openExternal","url":"https://github.com/BryanSant/syre/pull/1"}`); err != nil {
		t.Fatal(err)
	}
	if len(h.opened) != 1 || h.opened[0] != "https://github.com/BryanSant/syre/pull/1" {
		t.Errorf("openExternal: %v", h.opened)
	}

	// Refused: another origin (a subframe, or a page the window should never show),
	// a bad message, and anything before sign-in.
	for _, tc := range []struct{ origin, source, raw string }{
		{hub, "https://evil.example/", `{"type":"notify","title":"x"}`},
		{hub, "http://127.0.0.1:8421/", `{"type":"notify","title":"x"}`},
		{hub, "about:blank", `{"type":"notify","title":"x"}`},
		{hub, "file:///C:/x.html", `{"type":"permission","id":1}`},
		{"", hub + "/", `{"type":"permission","id":1}`},
		{hub, hub + "/", `{"type":"notify","title":"x","url":"https://evil.example/"}`},
		{hub, hub + "/", `{"type":"openExternal","url":"javascript:alert(1)"}`},
		{hub, hub + "/", `{"type":"openExternal","url":"file:///C:/Windows/System32/calc.exe"}`},
		{hub, hub + "/", `{"type":"exec","cmd":"calc"}`},
		{hub, hub + "/", `not json`},
	} {
		h.reset()
		err := HandleMessage(tc.origin, tc.source, tc.raw, h)
		if err == nil || !h.none() {
			t.Errorf("HandleMessage(%q, %q, %q) = %v, did %v", tc.origin, tc.source, tc.raw, err, h)
		}
		if tc.source != hub+"/" && !errors.Is(err, ErrNotHub) {
			t.Errorf("from %q: %v, want ErrNotHub", tc.source, err)
		}
	}
	// The hub's origin with the default port written out is the same origin.
	h.reset()
	if err := HandleMessage("http://hub.lan", "http://hub.lan:80/x", `{"type":"permission","id":2}`, h); err != nil || len(h.evals) != 1 {
		t.Errorf("default port: %v %v", err, h.evals)
	}
}

func TestOpenEvent(t *testing.T) {
	s, ok := OpenEvent("/work/t1")
	if !ok || !strings.Contains(s, `"type":"open"`) || !strings.Contains(s, `"url":"/work/t1"`) || !strings.Contains(s, "syrehost") {
		t.Errorf("OpenEvent = %q, %v", s, ok)
	}
	for _, bad := range []string{"", "https://evil.example/", "//evil.example/x", `/x\y`, "/x\r\nalert(1)", "javascript:alert(1)"} {
		if s, ok := OpenEvent(bad); ok {
			t.Errorf("OpenEvent(%q) = %q", bad, s)
		}
	}
}

func TestToastFor(t *testing.T) {
	got := ToastFor(desktop.Message{Title: "a]]>b", Body: "<b>&", URL: `/x?a=1&b="2"`})
	if got.Title != "a]]]]><![CDATA[>b" {
		t.Errorf("title %q", got.Title)
	}
	if got.Body != "<b>&" {
		t.Errorf("body %q (CDATA needs no escaping)", got.Body)
	}
	if got.Launch != "/x?a=1&amp;b=&quot;2&quot;" {
		t.Errorf("launch %q", got.Launch)
	}
}

func TestEmbeddingArgs(t *testing.T) {
	for _, tc := range []struct {
		in, want []string
		ok       bool
	}{
		{[]string{"-Embedding"}, []string{"app"}, true},
		{[]string{"--home", `C:\h`, "app", "-Embedding"}, []string{"--home", `C:\h`, "app"}, true},
		{[]string{"app", "-embedding"}, []string{"app"}, true},
		{[]string{"app"}, []string{"app"}, false},
		{nil, nil, false},
		{[]string{"open"}, []string{"open"}, false},
	} {
		got, ok := EmbeddingArgs(tc.in)
		if ok != tc.ok || !slices.Equal(got, tc.want) {
			t.Errorf("EmbeddingArgs(%q) = %q, %v; want %q, %v", tc.in, got, ok, tc.want, tc.ok)
		}
	}
}

// The app of a home is found through its WebView2 browser, window or not; another
// home's app, another program's WebView2 and the browser's own child processes are not.
func TestWebViewHostsFindsTheHomesApp(t *testing.T) {
	t.Parallel()
	home := `C:\Users\me\.syre`
	browser := func(pid, parent int, dir string) Proc {
		return Proc{PID: pid, Parent: parent, Name: "msedgewebview2.exe", Argv: []string{
			`C:\EdgeWebView\msedgewebview2.exe`, "--embedded-browser-webview=1", "--webview-exe-name=syre.exe",
			"--user-data-dir=" + dir, "--noerrdialogs"}}
	}
	procs := []Proc{
		{PID: 10, Parent: 1, Name: "syre.exe", Argv: []string{`C:\Programs\Syre\syre.exe`, "app"}},
		browser(11, 10, `c:\users\ME\.syre\app\WebView2\EBWebView`), // this home, other case
		{PID: 12, Parent: 11, Name: "msedgewebview2.exe", Argv: []string{"x", "--type=renderer", `--user-data-dir=C:\Users\me\.syre\app\WebView2\EBWebView`}},
		{PID: 20, Parent: 1, Name: "syre.exe", Argv: []string{"syre.exe", "app"}},
		browser(21, 20, `C:\Users\me\.syre-other\app\WebView2\EBWebView`), // another home
		{PID: 30, Parent: 1, Name: "olk.exe"},
		browser(31, 30, `C:\Users\me\.syre\app\WebView2\EBWebView`), // not syre.exe's
		browser(41, 99, `C:\Users\me\.syre\app\WebView2\EBWebView`), // its parent is gone
	}
	if got := WebViewHosts(procs, home); len(got) != 1 || got[0] != 10 {
		t.Fatalf("hosts = %v, want [10]", got)
	}
	if got := WebViewHosts(procs, `C:\Users\me\.syre-other`); len(got) != 1 || got[0] != 20 {
		t.Fatalf("other home's hosts = %v, want [20]", got)
	}
}
