package tray

import "testing"

func TestDotBitmapAndMenuItem(t *testing.T) {
	menu, _, _ := procCreatePopupMenu.Call()
	if menu == 0 {
		t.Fatal("CreatePopupMenu failed")
	}
	defer procDestroyMenu.Call(menu)

	for i, kind := range []string{"light", "medium", "heavy", "offline"} {
		bmp := dotBitmap(16, HeatDotColor(kind))
		if bmp == 0 {
			t.Fatalf("dotBitmap(%q) returned 0", kind)
		}
		defer procDeleteObject.Call(uintptr(bmp))
		if !insertBitmapMenuItem(menu, uint32(i), uint32(100+i), "host-"+kind, kind == "offline", false, bmp) {
			t.Fatalf("insertBitmapMenuItem(%q) failed", kind)
		}
	}
}
