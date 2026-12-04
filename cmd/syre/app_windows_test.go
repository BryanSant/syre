package main

import (
	"strings"
	"testing"
	"unsafe"

	"github.com/BryanSant/syre/internal/desktop"
	"github.com/BryanSant/syre/internal/syrehome"
)

// A click on a toast while the app is not running runs the activator's command with
// -Embedding appended: the app for the home that registered it, windowless.
func TestActivatorCommand(t *testing.T) {
	t.Setenv("SystemRoot", `C:\Windows`)
	def, err := syrehome.Default()
	if err != nil {
		t.Skip(err)
	}
	got := activatorCommand(`C:\Program Files\Syre\syre.exe`, def)
	if !strings.HasSuffix(got, `"C:\Program Files\Syre\syre.exe" app`) || strings.Contains(got, "--home") {
		t.Errorf("default home: %s", got)
	}
	if strings.Contains(got, "conhost.exe") && !strings.HasPrefix(got, `C:\Windows\System32\conhost.exe --headless `) {
		t.Errorf("conhost: %s", got)
	}
	got = activatorCommand(`C:\syre\syre.exe`, `D:\dev home`)
	if !strings.HasSuffix(got, `C:\syre\syre.exe --home "D:\dev home" app`) {
		t.Errorf("another home: %s", got)
	}
}

// The COM handler's vtable is IUnknown plus Invoke, and QueryInterface hands back the
// handler itself.
func TestComHandler(t *testing.T) {
	var gotA uintptr
	h := newHandler(func(a uintptr, _ unsafe.Pointer) uintptr { gotA = a; return 7 })
	var out unsafe.Pointer
	if r := comCall(unsafe.Pointer(h), slotQueryInterface, 0, uintptr(unsafe.Pointer(&out))); r != 0 || out != unsafe.Pointer(h) {
		t.Fatalf("QueryInterface = %#x, %p", r, out)
	}
	if r := comCall(unsafe.Pointer(h), 3, 42, 0); r != 7 || gotA != 42 {
		t.Fatalf("Invoke = %d, a = %d", r, gotA)
	}
}

func TestShouldAllowWebViewPermission(t *testing.T) {
	hub := "http://127.0.0.1:8420"
	if !shouldAllowWebViewPermission(hub, "http://127.0.0.1:8420/command/c-123", permKindMicrophone) {
		t.Error("expected microphone permission to be pre-allowed for hub origin")
	}
	if shouldAllowWebViewPermission(hub, "https://example.com/", permKindMicrophone) {
		t.Error("must not pre-allow microphone for external origin")
	}
	if shouldAllowWebViewPermission(hub, "http://127.0.0.1:8420/command/c-123", 2 /* camera */) {
		t.Error("must not pre-allow non-microphone permissions")
	}
	if shouldAllowWebViewPermission("", "http://127.0.0.1:8420/command/c-123", permKindMicrophone) {
		t.Error("must not pre-allow when hub origin is unset")
	}
}

func TestClassifyWebView2MenuItem(t *testing.T) {
	if got := classifyWebView2MenuItem("spellCheck", 0); got != desktop.MenuItemSpelling {
		t.Errorf("spellCheck command = %v, want MenuItemSpelling", got)
	}
	if got := classifyWebView2MenuItem("spellcheck", 0); got != desktop.MenuItemSpelling {
		t.Errorf("spellcheck lowercase = %v, want MenuItemSpelling", got)
	}
	if got := classifyWebView2MenuItem("", cmItemKindSeparator); got != desktop.MenuItemSeparator {
		t.Errorf("separator = %v, want MenuItemSeparator", got)
	}
	if got := classifyWebView2MenuItem("spellCheck", cmItemKindSeparator); got != desktop.MenuItemSeparator {
		t.Errorf("separator named spellCheck = %v, want MenuItemSeparator", got)
	}
	for _, other := range []string{"cut", "copy", "paste", "inspectElement", "saveAs", ""} {
		if got := classifyWebView2MenuItem(other, 0); got != desktop.MenuItemOther {
			t.Errorf("%q = %v, want MenuItemOther", other, got)
		}
	}
}

func TestInitialShowCmd(t *testing.T) {
	if got := initialShowCmd(true); got != swShowMaximized {
		t.Errorf("initialShowCmd(true) = %d, want swShowMaximized (%d)", got, swShowMaximized)
	}
	if got := initialShowCmd(false); got != swShowNormal {
		t.Errorf("initialShowCmd(false) = %d, want swShowNormal (%d)", got, swShowNormal)
	}
}
