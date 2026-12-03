package desktop

import (
	"strings"
	"testing"
)

func TestDecideKeepsTheWindowOnTheHub(t *testing.T) {
	const origin = "http://127.0.0.1:8420"
	for _, c := range []struct {
		url  string
		want Action
	}{
		{"http://127.0.0.1:8420/command/t-1", Stay},
		{"http://127.0.0.1:8420", Stay},
		{"HTTP://127.0.0.1:8420/pair/ABCD#launch", Stay},
		{"about:blank", Stay},
		{"about:srcdoc", Stay},
		{"http://127.0.0.1:8421/", External},  // another port is another origin
		{"https://127.0.0.1:8420/", External}, // and another scheme
		{"http://localhost:8420/", External},  // and another host name
		{"https://github.com/BryanSant/syre/pull/1", External},
		{"mailto:someone@example.com", External},
		{"syre://open", Launcher},
		{"SYRE://open/anything?x=1", Launcher},
		{"javascript:alert(1)", Ignore},
		{"file:///etc/passwd", Ignore},
		{"data:text/html,hi", Ignore},
		{"blob:http://127.0.0.1:8420/uuid", Ignore},
		{"about:config", Ignore},
		{"https:///nohost", Ignore},
		{"%zz", Ignore},
	} {
		if got := Decide(origin, c.url); got != c.want {
			t.Errorf("Decide(%q) = %v, want %v", c.url, got, c.want)
		}
	}
	if got := Decide("https://hub.example.ts.net", "https://hub.example.ts.net:443/x"); got != Stay {
		t.Errorf("a written default port: %v", got)
	}
	if got := Decide("", "http://127.0.0.1:8420/"); got != External {
		t.Errorf("no origin yet: %v", got)
	}
}

func TestParseLink(t *testing.T) {
	out := []byte("some log line\n{\"url\":\"http://127.0.0.1:8420/pair/AB12CD34#launch\",\"origin\":\"http://127.0.0.1:8420\"}\n")
	l, err := ParseLink(out)
	if err != nil || l.URL != "http://127.0.0.1:8420/pair/AB12CD34#launch" || l.Origin != "http://127.0.0.1:8420" {
		t.Fatalf("ParseLink = %+v, %v", l, err)
	}
	if _, err := ParseLink([]byte(`{"url":"http://evil.example/x","origin":"http://127.0.0.1:8420"}`)); err == nil {
		t.Fatal("a link off its origin was accepted")
	}
	if l, err := ParseLink([]byte(`{"url":"http://127.0.0.1:9000/pair/X"}`)); err != nil || l.Origin != "http://127.0.0.1:9000" {
		t.Fatalf("origin from the URL: %+v %v", l, err)
	}
	if _, err := ParseLink([]byte("starting the hub\n")); err == nil {
		t.Fatal("no link: no error")
	}
}

func TestFileDropEvent(t *testing.T) {
	if got := FileDropEvent(nil); got != "" {
		t.Fatalf("empty FileDropEvent = %q, want empty", got)
	}
	if got := FileDropEvent([]string{"", "bad\npath", "bad\x00path"}); got != "" {
		t.Fatalf("invalid FileDropEvent = %q, want empty", got)
	}
	got := FileDropEvent([]string{`C:\Users\bryan\big.iso`, "/tmp/folder"})
	if !strings.Contains(got, `"type":"fileDrop"`) || !strings.Contains(got, `big.iso`) || !strings.Contains(got, `/tmp/folder`) {
		t.Fatalf("unexpected FileDropEvent: %s", got)
	}
}

func TestParseMessage(t *testing.T) {
	m, err := ParseMessage(`{"type":"notify","title":"claude needs your input","body":"mac · repo","tag":"session:t-1","url":"/command/t-1"}`)
	if err != nil || m.Title != "claude needs your input" || m.URL != "/command/t-1" {
		t.Fatalf("notify: %+v %v", m, err)
	}
	for _, bad := range []string{
		`{"type":"notify","title":"x","url":"https://evil.example/"}`,
		`{"type":"notify","title":"x","url":"//evil.example/"}`,
		`{"type":"notify","title":"x","url":"/\\evil"}`,
		`{"type":"notify"}`,
		`{"type":"openExternal","url":"javascript:alert(1)"}`,
		`{"type":"openExternal","url":"file:///etc/passwd"}`,
		`{"type":"openExternal","url":"syre://open"}`,
		`{"type":"run","url":"/"}`,
		`not json`,
	} {
		if _, err := ParseMessage(bad); err == nil {
			t.Errorf("accepted %s", bad)
		}
	}
	if m, err := ParseMessage(`{"type":"openExternal","url":"https://github.com/"}`); err != nil || m.URL != "https://github.com/" {
		t.Fatalf("openExternal: %+v %v", m, err)
	}
	for _, bad := range []string{`{"type":"titleBarHeight"}`, `{"type":"titleBarHeight","height":500}`} {
		if _, err := ParseMessage(bad); err == nil {
			t.Errorf("ParseMessage(%s) accepted", bad)
		}
	}
	for _, ok := range []string{`{"type":"windowDrag"}`, `{"type":"windowDoubleClick"}`, `{"type":"titleBarHeight","height":39}`, `{"type":"paste"}`} {
		if _, err := ParseMessage(ok); err != nil {
			t.Errorf("ParseMessage(%s): %v", ok, err)
		}
	}
	if m, err := ParseMessage(`{"type":"requestPermission","id":7}`); err != nil || m.ID != 7 {
		t.Fatalf("requestPermission: %+v %v", m, err)
	}
	long, _ := ParseMessage(`{"type":"notify","title":"` + strings.Repeat("é", 300) + `"}`)
	if len(long.Title) > maxTitle+len("…") || !strings.HasSuffix(long.Title, "…") {
		t.Fatalf("title not clipped: %d bytes", len(long.Title))
	}
}

func TestScripts(t *testing.T) {
	s := InjectScript("linux", "webkit", "1.2.3")
	if !strings.Contains(s, `"platform":"linux"`) || !strings.Contains(s, `"bridge":"webkit"`) || !strings.Contains(s, "__syreHost") {
		t.Fatalf("inject: %s", s)
	}
	if strings.Contains(s, `"titleBar"`) {
		t.Fatalf("inject without titleBar should omit titleBar: %s", s)
	}
	tb := InjectScriptWithTitleBar("linux", "webkit", "1.2.3", map[string]any{"style": "overlay", "insetLeft": 0, "insetRight": 44})
	if !strings.Contains(tb, `"style":"overlay"`) || !strings.Contains(tb, `"insetRight":44`) {
		t.Fatalf("inject with titleBar: %s", tb)
	}
	sc := InjectScriptWithOptions("windows", "webview2", "1.2.3", HostOptions{SpellCheckMenu: true})
	if !strings.Contains(sc, `"spellCheckMenu":true`) {
		t.Fatalf("inject with spellCheckMenu: %s", sc)
	}
	if fb := ContextMenuFallbackEvent(); !strings.Contains(fb, `"type":"contextMenuFallback"`) {
		t.Fatalf("fallback event: %s", fb)
	}
	e := EventScript(map[string]any{"type": EvOpen, "url": "/command/t-1'); alert(1); ('"})
	if !strings.Contains(e, `"url":"/command/t-1'); alert(1); ('"`) || !strings.HasPrefix(e, "window.dispatchEvent(new CustomEvent('syrehost', { detail: {") {
		t.Fatalf("event: %s", e)
	}
}

func TestFilterSpellingMenuItems(t *testing.T) {
	cases := []struct {
		name     string
		kinds    []MenuItemKind
		wantRem  []int
		wantKept int
	}{
		{
			name:     "empty",
			kinds:    nil,
			wantRem:  nil,
			wantKept: 0,
		},
		{
			name:     "no spelling items removes everything",
			kinds:    []MenuItemKind{MenuItemOther, MenuItemSeparator, MenuItemOther},
			wantRem:  []int{2, 1, 0},
			wantKept: 0,
		},
		{
			name:     "spelling suggestions followed by edit items strips edit items and trailing separator",
			kinds:    []MenuItemKind{MenuItemSpelling, MenuItemSpelling, MenuItemSeparator, MenuItemOther, MenuItemOther},
			wantRem:  []int{4, 3, 2},
			wantKept: 2,
		},
		{
			name:     "keeps single separator between spelling groups and strips leading/trailing/duplicate separators",
			kinds:    []MenuItemKind{MenuItemSeparator, MenuItemSpelling, MenuItemSeparator, MenuItemSeparator, MenuItemSpelling, MenuItemSeparator, MenuItemOther},
			wantRem:  []int{6, 5, 3, 0},
			wantKept: 2,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rem, kept := FilterSpellingMenuItems(tc.kinds)
			if kept != tc.wantKept {
				t.Fatalf("kept = %d, want %d", kept, tc.wantKept)
			}
			if len(rem) != len(tc.wantRem) {
				t.Fatalf("remove = %v, want %v", rem, tc.wantRem)
			}
			for i := range rem {
				if rem[i] != tc.wantRem[i] {
					t.Fatalf("remove[%d] = %d, want %d (all=%v)", i, rem[i], tc.wantRem[i], rem)
				}
			}
		})
	}
}

func TestAppBrowserArgs(t *testing.T) {
	if got := strings.Join(AppBrowserArgs("linux", "http://127.0.0.1:8420/pair/X"), " "); got != "--app=http://127.0.0.1:8420/pair/X --class=syre" {
		t.Fatal(got)
	}
	if got := strings.Join(AppBrowserArgs("darwin", "http://h/"), " "); got != "--app=http://h/" {
		t.Fatal(got)
	}
}
