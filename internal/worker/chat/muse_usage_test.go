package chat

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"testing"
)

func init() {
	switch os.Getenv("SYRE_FAKE_MUSE_USAGE") {
	case "ok":
		if !slices.Equal(os.Args[1:], []string{"usage", "--json"}) {
			os.Exit(2)
		}
		b, err := os.ReadFile(os.Getenv("FAKE_MUSE_USAGE_FILE"))
		if err != nil {
			os.Exit(3)
		}
		_, _ = os.Stdout.Write(b)
		os.Exit(0)
	case "logged_out":
		fmt.Println("not logged in")
		os.Exit(1)
	case "logged_out_stderr":
		fmt.Fprintln(os.Stderr, "muse usage: not logged in: run `muse login` first")
		os.Exit(1)
	}
}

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
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	src, err := filepath.Abs(filepath.Join("testdata", "muse", "usage.json"))
	if err != nil {
		t.Fatal(err)
	}
	u := museUsage(context.Background(), Account{
		Binary: exe,
		Env:    map[string]string{"SYRE_FAKE_MUSE_USAGE": "ok", "FAKE_MUSE_USAGE_FILE": src},
	})
	if u.Err != nil || len(u.Windows) != 2 {
		t.Fatalf("%+v", u)
	}
	u = museUsage(context.Background(), Account{
		Binary: exe,
		Env:    map[string]string{"SYRE_FAKE_MUSE_USAGE": "logged_out"},
	})
	if u.Note != "Not signed in to Muse" {
		t.Fatalf("%+v", u)
	}
	// Real Muse 1.4.25 writes the logged-out message to stderr with empty stdout.
	u = museUsage(context.Background(), Account{
		Binary: exe,
		Env:    map[string]string{"SYRE_FAKE_MUSE_USAGE": "logged_out_stderr"},
	})
	if u.Err != nil || u.Note != "Not signed in to Muse" {
		t.Fatalf("stderr logged out: %+v", u)
	}
}
