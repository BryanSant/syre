package sqlite

import (
	"context"
	"path/filepath"
	"testing"
)

func TestBackupTo(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	st, err := Open(ctx, filepath.Join(dir, "syre.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	if err := st.SetSettings(ctx, map[string]string{"k": "v"}); err != nil {
		t.Fatal(err)
	}
	backup := filepath.Join(dir, "backup.db")
	if err := st.BackupTo(ctx, backup); err != nil {
		t.Fatal(err)
	}
	if err := st.BackupTo(ctx, backup); err != nil { // replaces an earlier copy
		t.Fatal(err)
	}
	cp, err := Open(ctx, backup)
	if err != nil {
		t.Fatal(err)
	}
	defer cp.Close()
	got, err := cp.GetAllSettings(ctx)
	if err != nil || got["k"] != "v" {
		t.Fatalf("backup settings %v %v", got, err)
	}
}
