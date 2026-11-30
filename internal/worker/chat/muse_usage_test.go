package chat

import (
	"context"
	"os"
	"path/filepath"
	"testing"
)

func TestParseMuseUsage(t *testing.T) {
	raw, err := os.ReadFile("testdata/muse/usage.json")
	if err != nil {
		t.Fatal(err)
	}
	u, err := parseMuseUsage(raw)
	if err != nil || u.Plan != "muse_pro" || len(u.Windows) != 2 {
		t.Fatalf("%+v %v", u, err)
	}
	w5, wk := u.Windows[0], u.Windows[1]
	if w5.Window != "five_hour" || w5.UsedPercent != 42 || w5.State != "ok" || w5.ResetsAt == nil || w5.ResetsAt.UnixMilli() != 1795010800000 {
		t.Errorf("window %+v", w5)
	}
	if wk.Window != "seven_day" || wk.UsedPercent != 100 || wk.State != "exhausted" {
		t.Errorf("weekly %+v", wk)
	}
	// The same object without the CLI's wrapper.
	bare := `{"observedAtMs":1,"tier":"t","window":{"usedPercent":85,"resetsAtMs":0,"windowDurationMins":300},"weekly":{"usedPercent":3,"resetsAtMs":5}}`
	u, err = parseMuseUsage([]byte(bare))
	if err != nil || len(u.Windows) != 2 || u.Windows[0].State != "warning" || u.Windows[0].ResetsAt != nil {
		t.Fatalf("%+v %v", u, err)
	}
}

// The recorded output of Muse Code 1.4.25 on a signed-in host with nothing observed yet.
func TestParseMuseUsageNothingObserved(t *testing.T) {
	raw, err := os.ReadFile("testdata/muse/usage_no_allowance.json")
	if err != nil {
		t.Fatal(err)
	}
	u, err := parseMuseUsage(raw)
	if err != nil || len(u.Windows) != 0 || u.Note == "" || u.Err != nil {
		t.Fatalf("%+v %v", u, err)
	}
	if _, err := parseMuseUsage([]byte("not logged in")); err == nil {
		t.Fatal("plain text accepted")
	}
}

func TestMuseUsageRunsCLI(t *testing.T) {
	dir := t.TempDir()
	bin := filepath.Join(dir, "muse")
	src, _ := filepath.Abs(filepath.Join("testdata", "muse", "usage.json"))
	script := "#!/bin/sh\n[ \"$1 $2\" = \"usage --json\" ] || exit 2\ncat " + src + "\n"
	if err := os.WriteFile(bin, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	u := museUsage(context.Background(), Account{Binary: bin})
	if u.Err != nil || len(u.Windows) != 2 {
		t.Fatalf("%+v", u)
	}
	out := "#!/bin/sh\necho 'not logged in'\nexit 1\n"
	if err := os.WriteFile(bin, []byte(out), 0o755); err != nil {
		t.Fatal(err)
	}
	if u := museUsage(context.Background(), Account{Binary: bin}); u.Note != "Not signed in to Muse" {
		t.Fatalf("%+v", u)
	}
}
