package install

import (
	"os"
	"path/filepath"
	"runtime"
	"testing"
)

// CheckPrivate accepts what WriteSecretFile, RestrictFile and RestrictDir make, and
// refuses a file others can read (0644 on Unix).
func TestCheckPrivate(t *testing.T) {
	dir := t.TempDir()
	secret := filepath.Join(dir, "secret")
	if err := WriteSecretFile(secret, []byte("x")); err != nil {
		t.Fatal(err)
	}
	if err := CheckPrivate(secret); err != nil {
		t.Errorf("WriteSecretFile: %v", err)
	}

	open := filepath.Join(dir, "open")
	if err := os.WriteFile(open, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(open, 0o644); err != nil { // past the umask
		t.Fatal(err)
	}
	// On Windows the file takes the temp directory's ACL, which may be private already.
	if CheckPrivate(open) == nil && runtime.GOOS != "windows" {
		t.Error("a 0644 file passed as private")
	}
	if err := RestrictFile(open); err != nil {
		t.Fatal(err)
	}
	if err := CheckPrivate(open); err != nil {
		t.Errorf("RestrictFile: %v", err)
	}

	sub := filepath.Join(dir, "sub")
	if err := os.Mkdir(sub, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(sub, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := RestrictDir(sub); err != nil {
		t.Fatal(err)
	}
	if err := CheckPrivate(sub); err != nil {
		t.Errorf("RestrictDir: %v", err)
	}
	// A file created in a restricted directory inherits its privacy (on Windows; Unix
	// still needs the file's own mode).
	inner := filepath.Join(sub, "db")
	if err := os.WriteFile(inner, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := CheckPrivate(inner); err != nil {
		t.Errorf("file in a restricted directory: %v", err)
	}
}
