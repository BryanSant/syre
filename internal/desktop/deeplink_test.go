package desktop

import (
	"strings"
	"testing"
)

func TestDeepLink(t *testing.T) {
	for p, want := range map[string]string{
		"/updates": "/updates", "/settings": "/settings", "/fleet/m-7QK3M": "/fleet/m-7QK3M",
		"/work": "", "//x": "", "/fleet/../x": "", "": "",
	} {
		if got := DeepLink(p); got != want {
			t.Errorf("DeepLink(%q) = %q, want %q", p, got, want)
		}
	}
	got := WithNext("http://127.0.0.1:8420/pair/AB-CD#launcher", "/updates")
	if !strings.Contains(got, "?next=%2Fupdates#launcher") {
		t.Errorf("WithNext = %q", got)
	}
	if got := WithNext("http://h/pair/x", "/evil"); got != "http://h/pair/x" {
		t.Errorf("WithNext kept a disallowed path: %q", got)
	}
}

func TestOpenPathFile(t *testing.T) {
	home := t.TempDir()
	if err := WriteOpenPath(home, "/settings"); err != nil {
		t.Fatal(err)
	}
	if got := TakeOpenPath(home); got != "/settings" {
		t.Fatalf("took %q", got)
	}
	if got := TakeOpenPath(home); got != "" {
		t.Fatalf("taken twice: %q", got)
	}
	_ = WriteOpenPath(home, "/nope")
	if got := TakeOpenPath(home); got != "" {
		t.Fatalf("took a disallowed path: %q", got)
	}
}
