package worker

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

func TestResolveScratchDirByOS(t *testing.T) {
	if got := ResolveScratchDir("darwin"); !strings.HasPrefix(got, "/private/var/") {
		t.Fatalf("expected macOS /private/var/ scratch path, got %q", got)
	}
	if got := ResolveScratchDir("linux"); !strings.HasPrefix(got, "/var/tmp/") {
		t.Fatalf("expected Linux /var/tmp/ scratch path, got %q", got)
	}
	if got := ResolveScratchDir("windows"); !strings.HasSuffix(got, "syre-attachments") {
		t.Fatalf("expected Windows temp scratch path, got %q", got)
	}
}

func TestSanitizeAttachmentFilename(t *testing.T) {
	cases := map[string]string{
		"../../etc/passwd":    "passwd",
		"C:\\temp\\notes.txt": "notes.txt",
		"my file (1).png":     "my_file__1_.png",
		"":                    "attachment.bin",
		"...":                 "attachment.bin",
	}
	for in, want := range cases {
		if got := SanitizeAttachmentFilename(in); got != want {
			t.Fatalf("SanitizeAttachmentFilename(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestSaveAndPruneScratchAttachment(t *testing.T) {
	dir := t.TempDir()

	// Seed an expired file
	stale := filepath.Join(dir, "old-file.txt")
	if err := os.WriteFile(stale, []byte("old"), 0o600); err != nil {
		t.Fatal(err)
	}
	oldTime := time.Now().Add(-48 * time.Hour)
	_ = os.Chtimes(stale, oldTime, oldTime)

	savedPath, err := SaveScratchAttachment(dir, "sess-abc", "../screenshot.png", []byte("png-bytes"))
	if err != nil {
		t.Fatalf("SaveScratchAttachment failed: %v", err)
	}
	if !strings.HasSuffix(savedPath, "screenshot.png") {
		t.Fatalf("unexpected saved path: %q", savedPath)
	}
	info, err := os.Stat(savedPath)
	if err != nil {
		t.Fatalf("stat saved attachment failed: %v", err)
	}
	if runtime.GOOS != "windows" && info.Mode().Perm()&0o077 != 0 {
		t.Fatalf("expected restrictive 0600 permissions, got %o", info.Mode().Perm())
	}
	if _, err := os.Stat(stale); !os.IsNotExist(err) {
		t.Fatalf("expected stale attachment to be pruned, stat err=%v", err)
	}
}

func TestScratchDirIsPerUserAndPrivate(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Windows uses the per-user TEMP directory")
	}
	if got := ResolveScratchDir("linux"); !strings.HasSuffix(got, scratchDirName()) || scratchDirName() == "syre-attachments" {
		t.Fatalf("scratch dir is not per-user: %q", got)
	}
	base := t.TempDir()

	// A pre-existing dir with broad permissions is tightened to 0700.
	loose := filepath.Join(base, "loose")
	if err := os.Mkdir(loose, 0o777); err != nil {
		t.Fatal(err)
	}
	_ = os.Chmod(loose, 0o777)
	if _, err := SaveScratchAttachment(loose, "s", "a.txt", []byte("x")); err != nil {
		t.Fatal(err)
	}
	if info, _ := os.Stat(loose); info.Mode().Perm() != 0o700 {
		t.Fatalf("scratch dir perms = %o, want 700", info.Mode().Perm())
	}

	// A symlinked scratch dir (e.g. planted by another user) is refused, and never pruned.
	target := filepath.Join(base, "target")
	if err := os.Mkdir(target, 0o700); err != nil {
		t.Fatal(err)
	}
	victim := filepath.Join(target, "victim.txt")
	if err := os.WriteFile(victim, []byte("keep"), 0o600); err != nil {
		t.Fatal(err)
	}
	longAgo := time.Now().Add(-72 * time.Hour)
	_ = os.Chtimes(victim, longAgo, longAgo)
	link := filepath.Join(base, "link")
	if err := os.Symlink(target, link); err != nil {
		t.Skip("symlinks unsupported")
	}
	if err := checkPrivateDir(link); err == nil {
		t.Fatal("symlinked scratch dir must be refused")
	}
	PruneScratchAttachments(link, AttachmentTTL)
	if _, err := os.Stat(victim); err != nil {
		t.Fatal("prune followed a symlinked scratch dir and deleted a file")
	}
}
