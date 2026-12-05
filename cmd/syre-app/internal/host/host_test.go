package host

import (
	"errors"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/BryanSant/syre/internal/desktop"
	"github.com/godbus/dbus/v5"
)

func env(m map[string]string) Env { return func(k string) string { return m[k] } }

// abs is p (slash-separated, rooted) under an absolute directory of this OS, so the
// XDG paths below are absolute on Windows too (where "/home/u" is not).
func abs(p string) string {
	return filepath.Join(filepath.VolumeName(os.TempDir())+string(filepath.Separator), filepath.FromSlash(p))
}

func TestUserDirs(t *testing.T) {
	home := abs("/home/u")
	d := UserDirs(env(nil), home)
	if d.State != abs("/home/u/.local/state/syre") || d.Data != abs("/home/u/.local/share/syre/webkit") || d.Cache != abs("/home/u/.cache/syre/webkit") {
		t.Errorf("defaults: %+v", d)
	}
	d = UserDirs(env(map[string]string{"XDG_STATE_HOME": abs("/s"), "XDG_DATA_HOME": abs("/d"), "XDG_CACHE_HOME": "relative"}), home)
	if d.State != abs("/s/syre") || d.Data != abs("/d/syre/webkit") || d.Cache != abs("/home/u/.cache/syre/webkit") {
		t.Errorf("XDG (a relative one is ignored): %+v", d)
	}
}

func TestSocketPath(t *testing.T) {
	runtimeDir := env(map[string]string{"XDG_RUNTIME_DIR": abs("/run/user/1000")})
	a := SocketPath(runtimeDir, abs("/home/u/.syre"), 1000)
	if !strings.HasPrefix(a, abs("/run/user/1000/syre-app-")) || !strings.HasSuffix(a, ".sock") || len(filepath.Base(a)) != len("syre-app-.sock")+12 {
		t.Errorf("socket %q", a)
	}
	if b := SocketPath(runtimeDir, abs("/home/u/.syre")+string(filepath.Separator), 1000); b != a {
		t.Errorf("a trailing slash names another socket: %q vs %q", b, a)
	}
	if b := SocketPath(runtimeDir, abs("/var/tmp/other"), 1000); b == a {
		t.Errorf("two homes share socket %q", a)
	}
	if c := SocketPath(env(nil), abs("/home/u/.syre"), 1000); filepath.Dir(c) != filepath.Clean(os.TempDir()) || !strings.Contains(c, "syre-app-1000-") {
		t.Errorf("without XDG_RUNTIME_DIR: %q", c)
	}
}

// shortDir is a directory short enough for a unix socket path (macOS's t.TempDir is
// long). Windows has no /var/tmp: its temp directory is short.
func shortDir(t *testing.T) string {
	parent := "/var/tmp"
	if runtime.GOOS == "windows" {
		parent = ""
	}
	dir, err := os.MkdirTemp(parent, "sa")
	if err != nil {
		t.Skip(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	return dir
}

func TestSingleInstance(t *testing.T) {
	path := filepath.Join(shortDir(t), "s.sock")
	ln, running, err := Claim(path)
	if err != nil || running || ln == nil {
		t.Fatalf("first Claim: %v %v %v", ln, running, err)
	}
	defer ln.Close()
	var shows atomic.Int32
	go Serve(ln, func() { shows.Add(1) })

	_, running, err = Claim(path)
	if err != nil || !running {
		t.Fatalf("second Claim: running=%v err=%v", running, err)
	}
	if shows.Load() != 1 {
		t.Errorf("shows = %d, want 1", shows.Load())
	}
	// Windows has no file mode to restrict a unix socket with (and runs the desktop app
	// from cmd/syre, not this Linux host).
	if st, _ := os.Stat(path); st == nil || (runtime.GOOS != "windows" && st.Mode().Perm() != 0o600) {
		t.Errorf("socket mode: %v", st)
	}

	// Anything but "show" is ignored.
	c, err := net.Dial("unix", path)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = c.Write([]byte("quit\n"))
	_ = c.Close()
	time.Sleep(50 * time.Millisecond)
	if shows.Load() != 1 {
		t.Errorf("shows = %d after a bad command", shows.Load())
	}
}

func TestClaimReplacesStaleSocket(t *testing.T) {
	if runtime.GOOS == "windows" {
		// Binding over a leftover socket file fails with WSAEADDRINUSE, not EADDRINUSE,
		// and this host is the Linux desktop app's: on Windows the app is cmd/syre's.
		t.Skip("the Linux desktop host's stale-socket recovery does not run on Windows")
	}
	path := filepath.Join(shortDir(t), "s.sock")
	// A crashed app leaves its socket file behind: nothing listens on it.
	ln, err := net.Listen("unix", path)
	if err != nil {
		t.Fatal(err)
	}
	ln.(*net.UnixListener).SetUnlinkOnClose(false)
	_ = ln.Close()
	if _, err := os.Stat(path); err != nil {
		t.Fatalf("stale socket: %v", err)
	}
	ln2, running, err := Claim(path)
	if err != nil || running {
		t.Fatalf("Claim over a stale socket: running=%v err=%v", running, err)
	}
	_ = ln2.Close()
}

func TestWindowState(t *testing.T) {
	path := StateFile(filepath.Join(t.TempDir(), "state", "syre"))
	if s := LoadState(path); s.Width != DefaultWidth || s.Height != DefaultHeight || s.Placed || !s.Maximized {
		t.Errorf("no file: %+v", s)
	}
	want := WindowState{Width: 900, Height: 700, X: 40, Y: 50, Placed: true, Maximized: true}
	if err := SaveState(path, want); err != nil {
		t.Fatal(err)
	}
	if s := LoadState(path); s != want {
		t.Errorf("round trip: %+v, want %+v", s, want)
	}
	for _, bad := range []string{`{"width":10,"height":700}`, `{"width":900,"height":99999}`, `not json`} {
		_ = os.WriteFile(path, []byte(bad), 0o600)
		if s := LoadState(path); s.Width != DefaultWidth {
			t.Errorf("%s: %+v", bad, s)
		}
	}
	_ = os.WriteFile(path, []byte(`{"width":900,"height":700,"x":99999999,"y":5,"placed":true}`), 0o600)
	if s := LoadState(path); s.Placed || s.Width != 900 {
		t.Errorf("off-screen position kept: %+v", s)
	}
}

type fakePage struct {
	uri       string
	evals     []string
	presented int
}

func (p *fakePage) MainURI() string    { return p.uri }
func (p *fakePage) Eval(script string) { p.evals = append(p.evals, script) }
func (p *fakePage) Present()           { p.presented++ }

type fakeNotifier struct{ got []desktop.Message }

func (n *fakeNotifier) Notify(m desktop.Message) error { n.got = append(n.got, m); return nil }

func TestBridge(t *testing.T) {
	const origin = "http://127.0.0.1:8420"
	page := &fakePage{uri: origin + "/work"}
	notes := &fakeNotifier{}
	var opened []string
	b := &Bridge{Origin: origin, Page: page, Notifier: notes, OpenExternal: func(u string) error { opened = append(opened, u); return nil }}

	b.Receive(`{"type":"notify","title":"Done","body":"t-1 finished","tag":"t-1","url":"/work/t-1"}`)
	if len(notes.got) != 1 || notes.got[0].Tag != "t-1" || notes.got[0].URL != "/work/t-1" {
		t.Errorf("notify: %+v", notes.got)
	}
	b.Receive(`{"type":"requestPermission","id":7}`)
	b.Receive(`{"type":"permission","id":8}`)
	if len(page.evals) != 2 || !strings.Contains(page.evals[0], `"id":7`) || !strings.Contains(page.evals[0], `"state":"granted"`) ||
		!strings.Contains(page.evals[1], `"id":8`) || !strings.Contains(page.evals[0], "syrehost") {
		t.Errorf("permission answers: %q", page.evals)
	}
	b.Receive(`{"type":"openExternal","url":"https://example.com/x"}`)
	if len(opened) != 1 || opened[0] != "https://example.com/x" {
		t.Errorf("openExternal: %q", opened)
	}

	// Rejected by ParseMessage.
	for _, bad := range []string{
		`{"type":"notify","title":"x","url":"https://evil.example/"}`,
		`{"type":"openExternal","url":"file:///etc/passwd"}`,
		`{"type":"nope"}`,
		`{`,
	} {
		b.Receive(bad)
	}
	if len(notes.got) != 1 || len(opened) != 1 || len(page.evals) != 2 {
		t.Errorf("a bad message got through: %+v %q %q", notes.got, opened, page.evals)
	}

	// Pages not on the hub's origin may not send anything.
	for _, uri := range []string{"about:blank", "http://127.0.0.1:8421/", "https://example.com/"} {
		page.uri = uri
		b.Receive(`{"type":"openExternal","url":"https://example.com/y"}`)
	}
	if len(opened) != 1 {
		t.Errorf("a message from another origin got through: %q", opened)
	}
	page.uri = origin + "/"
	b.Origin = ""
	b.Receive(`{"type":"openExternal","url":"https://example.com/y"}`)
	if len(opened) != 1 {
		t.Errorf("a message before sign-in got through: %q", opened)
	}
}

func TestNotificationClicked(t *testing.T) {
	page := &fakePage{uri: "http://127.0.0.1:8420/"}
	b := &Bridge{Origin: "http://127.0.0.1:8420", Page: page}
	b.NotificationClicked("/work/t-1")
	if page.presented != 1 || len(page.evals) != 1 || !strings.Contains(page.evals[0], `"type":"open"`) || !strings.Contains(page.evals[0], `"url":"/work/t-1"`) {
		t.Errorf("click: presented=%d %q", page.presented, page.evals)
	}
	b.NotificationClicked("//evil.example/")
	b.NotificationClicked("")
	if page.presented != 3 || len(page.evals) != 1 {
		t.Errorf("a click without a path in the app: presented=%d %q", page.presented, page.evals)
	}
}

func TestNavigate(t *testing.T) {
	const o = "http://127.0.0.1:8420"
	for _, c := range []struct {
		req  Request
		uri  string
		want Step
	}{
		{Navigation, o + "/work", Step{Use: true}},
		{Navigation, "about:blank", Step{Use: true}},
		{NewWindow, o + "/work/t-1", Step{Load: o + "/work/t-1"}},
		{Navigation, "https://github.com/x", Step{External: "https://github.com/x"}},
		{NewWindow, "https://github.com/x", Step{External: "https://github.com/x"}},
		{Navigation, "mailto:a@b.c", Step{External: "mailto:a@b.c"}},
		{Navigation, "syre://open", Step{SignIn: true}},
		{NewWindow, "syre://open", Step{SignIn: true}},
		{Navigation, "file:///etc/passwd", Step{}},
		{Navigation, "javascript:alert(1)", Step{}},
		{NewWindow, "data:text/html,x", Step{}},
	} {
		if got := Navigate(o, c.req, c.uri); got != c.want {
			t.Errorf("Navigate(%d, %q) = %+v, want %+v", c.req, c.uri, got, c.want)
		}
	}
}

func TestNavigateAction(t *testing.T) {
	const o = "http://127.0.0.1:8420"
	const linkClicked = 0
	for _, c := range []struct {
		req     Request
		uri     string
		navType int
		gesture bool
		want    Step
	}{
		// Link clicks are policed in any frame.
		{Navigation, "https://github.com/x", linkClicked, true, Step{External: "https://github.com/x"}},
		{Navigation, o + "/work", linkClicked, true, Step{Use: true}},
		// "Other" with a gesture: a click handler's location change.
		{Navigation, "https://github.com/x", NavOther, true, Step{External: "https://github.com/x"}},
		// "Other" without a gesture may be an iframe: it goes ahead (the main frame's
		// response is checked), except syre://.
		{Navigation, "https://youtube.com/embed/x", NavOther, false, Step{Use: true}},
		{Navigation, "data:text/html,x", NavOther, false, Step{Use: true}},
		{Navigation, "syre://open", NavOther, false, Step{SignIn: true}},
		// New windows are always policed.
		{NewWindow, "https://github.com/x", NavOther, false, Step{External: "https://github.com/x"}},
		{NewWindow, o + "/x", NavOther, false, Step{Load: o + "/x"}},
	} {
		if got := NavigateAction(o, c.req, c.uri, c.navType, c.gesture, true); got != c.want {
			t.Errorf("NavigateAction(%d, %q, %d, %v) = %+v, want %+v", c.req, c.uri, c.navType, c.gesture, got, c.want)
		}
	}
	// Without response checks (WebKitGTK before 2.40), every navigation is policed.
	if got := NavigateAction(o, Navigation, "https://github.com/x", NavOther, false, false); got != (Step{External: "https://github.com/x"}) {
		t.Errorf("NavigateAction without response checks: %+v", got)
	}
	if got := MainFrameResponse(o, "https://github.com/x"); got != (Step{External: "https://github.com/x"}) {
		t.Errorf("MainFrameResponse external: %+v", got)
	}
	if got := MainFrameResponse(o, o+"/pair/abc"); got != (Step{Use: true}) {
		t.Errorf("MainFrameResponse hub: %+v", got)
	}
	if got := MainFrameResponse("", ""); got != (Step{Use: true}) {
		t.Errorf("MainFrameResponse without a URI: %+v", got)
	}
	if got := MainFrameResponse("", "about:blank"); got != (Step{Use: true}) {
		t.Errorf("MainFrameResponse before sign-in: %+v", got)
	}
}

type fakeBus struct {
	calls []NotifyCall
	next  uint32
}

func (b *fakeBus) Notify(c NotifyCall) (uint32, error) {
	b.calls = append(b.calls, c)
	if c.ReplacesID != 0 {
		return c.ReplacesID, nil
	}
	b.next++
	return b.next, nil
}

func TestNotifications(t *testing.T) {
	bus := &fakeBus{}
	type click struct{ url, token string }
	var clicks []click
	n := &Notifications{
		OnClick: func(url, token string) { clicks = append(clicks, click{url, token}) },
		Connect: func(*Notifications) (Bus, error) { return bus, nil },
	}
	_ = n.Notify(desktop.Message{Type: "notify", Title: "A", Body: "a", Tag: "t-1", URL: "/work/t-1"})
	_ = n.Notify(desktop.Message{Type: "notify", Title: "B", Tag: "t-2", URL: "/work/t-2"})
	_ = n.Notify(desktop.Message{Type: "notify", Title: "A again", Tag: "t-1", URL: "/work/t-1?again"})
	_ = n.Notify(desktop.Message{Type: "notify", Title: "untagged"})
	if len(bus.calls) != 4 || bus.calls[0].ReplacesID != 0 || bus.calls[1].ReplacesID != 0 ||
		bus.calls[2].ReplacesID != 1 || bus.calls[3].ReplacesID != 0 || bus.calls[2].Summary != "A again" {
		t.Fatalf("calls: %+v", bus.calls)
	}

	dispatchSignal(n, &dbus.Signal{Name: notifyIface + ".ActivationToken", Body: []any{uint32(1), "tok"}})
	dispatchSignal(n, &dbus.Signal{Name: notifyIface + ".ActionInvoked", Body: []any{uint32(1), "default"}})
	dispatchSignal(n, &dbus.Signal{Name: notifyIface + ".ActionInvoked", Body: []any{uint32(2), "other"}})
	dispatchSignal(n, &dbus.Signal{Name: notifyIface + ".ActionInvoked", Body: []any{uint32(99), "default"}})
	if len(clicks) != 1 || clicks[0] != (click{"/work/t-1?again", "tok"}) {
		t.Errorf("clicks: %+v", clicks)
	}

	// Closed: the tag starts a new notification.
	dispatchSignal(n, &dbus.Signal{Name: notifyIface + ".NotificationClosed", Body: []any{uint32(2), uint32(2)}})
	_ = n.Notify(desktop.Message{Type: "notify", Title: "B again", Tag: "t-2"})
	if last := bus.calls[len(bus.calls)-1]; last.ReplacesID != 0 {
		t.Errorf("a closed notification was replaced: %+v", last)
	}
	dispatchSignal(n, &dbus.Signal{Name: notifyIface + ".ActionInvoked", Body: []any{uint32(2), "default"}})
	if len(clicks) != 1 {
		t.Errorf("a closed notification's click: %+v", clicks)
	}
}

func TestNotificationsWithoutBus(t *testing.T) {
	n := &Notifications{Connect: func(*Notifications) (Bus, error) { return nil, errors.New("no bus") }}
	if err := n.Notify(desktop.Message{Type: "notify", Title: "x"}); err == nil {
		t.Error("no error without a bus")
	}
}

func TestSupportsGTK4TitleBar(t *testing.T) {
	env := func(m map[string]string) func(string) string {
		return func(k string) string { return m[k] }
	}
	for _, tc := range []struct {
		name string
		vars map[string]string
		want bool
	}{
		{"gnome", map[string]string{"XDG_CURRENT_DESKTOP": "GNOME"}, true},
		{"ubuntu gnome", map[string]string{"XDG_CURRENT_DESKTOP": "ubuntu:GNOME"}, true},
		{"pop gnome", map[string]string{"XDG_CURRENT_DESKTOP": "pop:GNOME"}, true},
		{"budgie gnome", map[string]string{"XDG_CURRENT_DESKTOP": "Budgie:GNOME"}, true},
		{"budgie solo", map[string]string{"XDG_CURRENT_DESKTOP": "Budgie"}, true},
		{"pantheon", map[string]string{"XDG_CURRENT_DESKTOP": "Pantheon"}, true},
		{"gnome flashback excluded", map[string]string{"XDG_CURRENT_DESKTOP": "GNOME-Flashback:GNOME"}, false},
		{"kde", map[string]string{"XDG_CURRENT_DESKTOP": "KDE"}, false},
		{"xfce", map[string]string{"XDG_CURRENT_DESKTOP": "XFCE"}, false},
		{"sway", map[string]string{"XDG_CURRENT_DESKTOP": "sway"}, false},
		{"hyprland", map[string]string{"XDG_CURRENT_DESKTOP": "Hyprland"}, false},
		{"cosmic", map[string]string{"XDG_CURRENT_DESKTOP": "COSMIC"}, false},
		{"gtk csd disabled", map[string]string{"XDG_CURRENT_DESKTOP": "GNOME", "GTK_CSD": "0"}, false},
		{"syre csd disabled", map[string]string{"XDG_CURRENT_DESKTOP": "GNOME", "SYRE_APP_CSD": "0"}, false},
		{"syre csd forced", map[string]string{"XDG_CURRENT_DESKTOP": "KDE", "SYRE_APP_CSD": "1"}, true},
		{"session fallback gnome", map[string]string{"XDG_SESSION_DESKTOP": "gnome-wayland"}, true},
		{"session fallback ubuntu", map[string]string{"XDG_SESSION_DESKTOP": "ubuntu"}, true},
		{"session fallback budgie", map[string]string{"XDG_SESSION_DESKTOP": "budgie-desktop"}, true},
		{"session fallback pantheon", map[string]string{"XDG_SESSION_DESKTOP": "pantheon"}, true},
		{"session fallback plasma", map[string]string{"XDG_SESSION_DESKTOP": "plasma"}, false},
		{"empty env", map[string]string{}, false},
	} {
		if got := SupportsGTK4TitleBar(env(tc.vars)); got != tc.want {
			t.Errorf("%s: SupportsGTK4TitleBar(%v) = %v, want %v", tc.name, tc.vars, got, tc.want)
		}
	}
}

func TestParseDoubleClickAction(t *testing.T) {
	for _, tc := range []struct {
		in   string
		want DoubleClickAction
	}{
		{"", DoubleClickToggleMaximize},
		{"toggle-maximize", DoubleClickToggleMaximize},
		{"toggle-maximize-horizontally", DoubleClickToggleMaximize},
		{"toggle-maximize-vertically", DoubleClickToggleMaximize},
		{"minimize", DoubleClickMinimize},
		{"none", DoubleClickNone},
		{"menu", DoubleClickNone},
	} {
		if got := ParseDoubleClickAction(tc.in); got != tc.want {
			t.Errorf("ParseDoubleClickAction(%q) = %v, want %v", tc.in, got, tc.want)
		}
	}
}

func TestBridgeTitleBarMessages(t *testing.T) {
	var drags, dblClicks int
	var heights []float64
	p := &fakePage{uri: "about:blank"}
	b := &Bridge{
		Page:              p,
		WindowDrag:        func() { drags++ },
		WindowDoubleClick: func() { dblClicks++ },
		TitleBarHeight:    func(h float64) { heights = append(heights, h) },
	}
	// Drag and double-click work on the status page (no origin yet).
	b.Receive(`{"type":"windowDrag"}`)
	b.Receive(`{"type":"windowDoubleClick"}`)
	// titleBarHeight requires the hub's origin.
	b.Receive(`{"type":"titleBarHeight","height":48}`)
	if drags != 1 || dblClicks != 1 || len(heights) != 0 {
		t.Fatalf("before sign-in: drags=%d dbl=%d heights=%v", drags, dblClicks, heights)
	}

	b.Origin = "http://127.0.0.1:8420"
	p.uri = "http://127.0.0.1:8420/work"
	b.Receive(`{"type":"titleBarHeight","height":48}`)
	if len(heights) != 1 || heights[0] != 48 {
		t.Fatalf("heights = %v, want [48]", heights)
	}
}

func TestClassifyWebKitContextMenuAction(t *testing.T) {
	for _, act := range []int32{
		WebKitActionSpellingGuess,
		WebKitActionNoGuessesFound,
		WebKitActionIgnoreSpelling,
		WebKitActionLearnSpelling,
	} {
		if got := ClassifyWebKitContextMenuAction(act, false); got != desktop.MenuItemSpelling {
			t.Errorf("action %d = %v, want MenuItemSpelling", act, got)
		}
	}
	if got := ClassifyWebKitContextMenuAction(0, true); got != desktop.MenuItemSeparator {
		t.Errorf("separator = %v, want MenuItemSeparator", got)
	}
	if got := ClassifyWebKitContextMenuAction(10, false); got != desktop.MenuItemOther {
		t.Errorf("other action = %v, want MenuItemOther", got)
	}
}

func TestSpellCheckLanguages(t *testing.T) {
	for _, tc := range []struct {
		name string
		vars map[string]string
		want string
	}{
		{"empty defaults to en_US", nil, "en_US"},
		{"C locale defaults to en_US", map[string]string{"LANG": "C.UTF-8"}, "en_US"},
		{"LANG strips encoding and modifier", map[string]string{"LANG": "de_DE.UTF-8@euro"}, "de_DE"},
		{"LC_ALL takes precedence", map[string]string{"LC_ALL": "fr-FR.UTF-8", "LANG": "en_US.UTF-8"}, "fr_FR"},
		{"LANGUAGE colon list", map[string]string{"LANGUAGE": "en_GB:en_US:C"}, "en_GB,en_US"},
	} {
		got := strings.Join(SpellCheckLanguages(env(tc.vars)), ",")
		if got != tc.want {
			t.Errorf("%s: got %q, want %q", tc.name, got, tc.want)
		}
	}
}
