package running

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// A refusal stands while the same key would refuse the same, unchanged file, and no
// longer once the key changes or the file is removed, replaced or changed.
func TestRefusalStands(t *testing.T) {
	home := t.TempDir()
	db := filepath.Join(home, "syre.db")
	if err := os.WriteFile(db, []byte("made by another build"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, ok := RefusalStands(home, KindHub, "", "schema-a", db); ok {
		t.Fatal("a refusal stands without a marker")
	}
	mark := func(reason, key, data string) {
		t.Helper()
		if err := MarkRefused(home, KindHub, "", Refused{Cause: RefusedSchema, Reason: reason, Key: key, Data: data}); err != nil {
			t.Fatal(err)
		}
	}
	mark("db: different build", "schema-a", db)
	r, ok := RefusalStands(home, KindHub, "", "schema-a", db)
	if !ok || r.Reason != "db: different build" || r.Key != "schema-a" || r.Data != db || r.DataStamp != FileStamp(db) || r.At.IsZero() || r.Kind != KindHub {
		t.Fatalf("refusal %+v, stands %v", r, ok)
	}
	if _, ok := RefusalStands(home, KindHub, "", "schema-b", db); ok {
		t.Fatal("a refusal stands for another key")
	}
	if _, ok := RefusalStands(home, KindHub, "", "schema-a", filepath.Join(home, "other.db")); ok {
		t.Fatal("a refusal stands for another file")
	}

	// Same size, another modification time: another file.
	later := time.Now().Add(time.Hour)
	if err := os.Chtimes(db, later, later); err != nil {
		t.Fatal(err)
	}
	if _, ok := RefusalStands(home, KindHub, "", "schema-a", db); ok {
		t.Fatal("a refusal stands for a changed file")
	}
	mark("again", "schema-a", db)
	if _, ok := RefusalStands(home, KindHub, "", "schema-a", db); !ok {
		t.Fatal("a fresh refusal does not stand")
	}
	if err := os.Remove(db); err != nil {
		t.Fatal(err)
	}
	if _, ok := RefusalStands(home, KindHub, "", "schema-a", db); ok {
		t.Fatal("a refusal stands for a removed file")
	}
	// The removed file comes back as a new one (a new database): another stamp.
	if err := os.WriteFile(db, []byte("a new database"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, ok := RefusalStands(home, KindHub, "", "schema-a", db); ok {
		t.Fatal("a refusal stands for a new file at the same path")
	}

	// A refusal without a key or a file never stands; the marker still says why.
	mark("why", "", "")
	if r, ok := ReadRefused(home, KindHub, ""); !ok || r.Reason != "why" || r.Stands("", "") {
		t.Fatalf("refusal %+v, read %v", r, ok)
	}
	ClearRefused(home, KindHub, "")
	if _, ok := ReadRefused(home, KindHub, ""); ok {
		t.Fatal("refusal not cleared")
	}
}

// A refusal on an absent file (syred without a credential) stands while the file stays
// absent, and no longer once it is written (`syred join` saved a credential).
func TestRefusalOfAnAbsentFile(t *testing.T) {
	home := t.TempDir()
	cred := filepath.Join(home, "credentials", "w1")
	const hub = "wss://hub.example/ws/worker"
	if err := MarkRefused(home, KindSyred, "box", Refused{Cause: RefusedNoCredential, Reason: "no machine credential", Key: hub, Data: cred}); err != nil {
		t.Fatal(err)
	}
	r, ok := RefusalStands(home, KindSyred, "box", hub, cred)
	if !ok || r.DataStamp != StampAbsent || r.Instance != "box" || r.Kind != KindSyred {
		t.Fatalf("refusal %+v, stands %v", r, ok)
	}
	if _, ok := RefusalStands(home, KindSyred, "", hub, cred); ok {
		t.Fatal("another instance's refusal stands")
	}
	if _, ok := RefusalStands(home, KindSyred, "box", "wss://other/ws/worker", cred); ok {
		t.Fatal("a refusal stands for another hub")
	}
	if err := os.MkdirAll(filepath.Dir(cred), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(cred, []byte("secret\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, ok := RefusalStands(home, KindSyred, "box", hub, cred); ok {
		t.Fatal("a refusal stands after the credential was saved")
	}
}

func TestListRefused(t *testing.T) {
	home := t.TempDir()
	for _, inst := range []string{"", "box"} {
		if err := MarkRefused(home, KindSyred, inst, Refused{Cause: RefusedConfig, Reason: "bad " + inst, Key: "v", Data: filepath.Join(home, "x.toml")}); err != nil {
			t.Fatal(err)
		}
	}
	if err := MarkRefused(home, KindHub, "", Refused{Cause: RefusedSchema, Reason: "hub", Key: "s", Data: filepath.Join(home, "syre.db")}); err != nil {
		t.Fatal(err)
	}
	got := ListRefused(home, KindSyred)
	if len(got) != 2 {
		t.Fatalf("refusals %+v", got)
	}
	for _, r := range got {
		if r.Kind != KindSyred || r.Reason != "bad "+r.Instance {
			t.Errorf("refusal %+v", r)
		}
	}
	if got := ListRefused(home, KindHub); len(got) != 1 || got[0].Reason != "hub" {
		t.Fatalf("hub refusals %+v", got)
	}
}

func TestFileStamp(t *testing.T) {
	dir := t.TempDir()
	if FileStamp(filepath.Join(dir, "missing")) != StampAbsent || FileStamp(dir) != "" {
		t.Fatal("a missing file is not absent, or a directory has a stamp")
	}
	p := filepath.Join(dir, "f")
	if err := os.WriteFile(p, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	a := FileStamp(p)
	if a == "" || a == StampAbsent || FileStamp(p) != a {
		t.Fatalf("stamp %q is not stable", a)
	}
	if err := os.WriteFile(p, []byte("xy"), 0o600); err != nil {
		t.Fatal(err)
	}
	if FileStamp(p) == a {
		t.Fatal("a rewritten file kept its stamp")
	}
}

func TestRefusalError(t *testing.T) {
	why := errors.New("no machine credential")
	err := fmt.Errorf("syred: %w", Refusal{Err: why})
	if !IsRefusal(err) || !errors.Is(err, why) {
		t.Fatalf("%v is not a refusal wrapping its cause", err)
	}
	if IsRefusal(why) || IsRefusal(nil) {
		t.Fatal("a plain error is a refusal")
	}
	if (Refusal{}).Error() == "" {
		t.Fatal("a quiet refusal has no text")
	}
}
