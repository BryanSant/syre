package worker

import (
	"bytes"
	"context"
	"strings"
	"testing"

	"github.com/BryanSant/syre/internal/guest"
)

func TestAttachOrGuestMissingReturnsDaemonDownMarker(t *testing.T) {
	dir := t.TempDir()
	var out, errOut bytes.Buffer
	err := AttachOrGuest(context.Background(), dir, "0195c8a2-0000-7000-8000-000000000099", strings.NewReader(""), &out, &errOut)
	if err == nil {
		t.Fatal("expected error for missing socket and missing guest")
	}
	if !strings.Contains(err.Error(), "syred is not running here") {
		t.Fatalf("expected DaemonDownMarker in error, got: %v", err)
	}
}

func TestAttachOrGuestUnknownDriverError(t *testing.T) {
	dir := t.TempDir()
	reg := guest.NewRegistry()
	reg.Put(guest.Entry{
		WorkerID: "0195c8a2-0000-7000-8000-000000000098",
		Kind:     guest.Kind("nonexistent-runtime"),
		Target:   "foo",
		Exe:      "/usr/local/bin/syred",
	})
	if err := reg.Save(dir); err != nil {
		t.Fatalf("Save: %v", err)
	}
	var out, errOut bytes.Buffer
	err := AttachOrGuest(context.Background(), dir, "0195c8a2-0000-7000-8000-000000000098", strings.NewReader(""), &out, &errOut)
	if err == nil || !strings.Contains(err.Error(), "unsupported driver") {
		t.Fatalf("expected unsupported driver error, got: %v", err)
	}
}
