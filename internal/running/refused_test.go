package running

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

// A refusal stands while the same build would refuse the same, unchanged file, and no
// longer once another build runs or the file is removed, replaced or changed.
func TestRefusalStands(t *testing.T) {
	home := t.TempDir()
	db := filepath.Join(home, "syre.db")
	if err := os.WriteFile(db, []byte("made by another build"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, ok := RefusalStands(home, KindHub, "schema-a"); ok {
		t.Fatal("a refusal stands without a marker")
	}
	if err := MarkRefused(home, KindHub, "db: different build", "schema-a", db); err != nil {
		t.Fatal(err)
	}
	r, ok := RefusalStands(home, KindHub, "schema-a")
	if !ok || r.Reason != "db: different build" || r.Build != "schema-a" || r.Data != db || r.DataStamp != FileStamp(db) || r.At.IsZero() {
		t.Fatalf("refusal %+v, stands %v", r, ok)
	}
	if _, ok := RefusalStands(home, KindHub, "schema-b"); ok {
		t.Fatal("a refusal stands for another build")
	}

	// Same size, another modification time: another file.
	later := time.Now().Add(time.Hour)
	if err := os.Chtimes(db, later, later); err != nil {
		t.Fatal(err)
	}
	if _, ok := RefusalStands(home, KindHub, "schema-a"); ok {
		t.Fatal("a refusal stands for a changed file")
	}
	if err := MarkRefused(home, KindHub, "again", "schema-a", db); err != nil {
		t.Fatal(err)
	}
	if _, ok := RefusalStands(home, KindHub, "schema-a"); !ok {
		t.Fatal("a fresh refusal does not stand")
	}
	if err := os.Remove(db); err != nil {
		t.Fatal(err)
	}
	if _, ok := RefusalStands(home, KindHub, "schema-a"); ok {
		t.Fatal("a refusal stands for a removed file")
	}
	// The removed file comes back as a new one (a new database): another stamp.
	if err := os.WriteFile(db, []byte("a new database"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, ok := RefusalStands(home, KindHub, "schema-a"); ok {
		t.Fatal("a refusal stands for a new file at the same path")
	}

	// A refusal without a build or a file never stands; the marker still says why.
	if err := MarkRefused(home, KindHub, "why", "", ""); err != nil {
		t.Fatal(err)
	}
	if r, ok := ReadRefused(home, KindHub); !ok || r.Reason != "why" || r.Stands("") {
		t.Fatalf("refusal %+v, read %v", r, ok)
	}
	ClearRefused(home, KindHub)
	if _, ok := ReadRefused(home, KindHub); ok {
		t.Fatal("refusal not cleared")
	}
}

func TestFileStamp(t *testing.T) {
	dir := t.TempDir()
	if FileStamp(filepath.Join(dir, "missing")) != "" || FileStamp(dir) != "" {
		t.Fatal("a missing file or a directory has a stamp")
	}
	p := filepath.Join(dir, "f")
	if err := os.WriteFile(p, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	a := FileStamp(p)
	if a == "" || FileStamp(p) != a {
		t.Fatalf("stamp %q is not stable", a)
	}
	if err := os.WriteFile(p, []byte("xy"), 0o600); err != nil {
		t.Fatal(err)
	}
	if FileStamp(p) == a {
		t.Fatal("a rewritten file kept its stamp")
	}
}
