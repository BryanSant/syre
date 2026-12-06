package pipeline

import (
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/BryanSant/syre/internal/store"
)

func TestUnmetRequires(t *testing.T) {
	m := Machine{ID: "m-uuid", Name: "builder", HostGroup: "ci", OS: "linux", Arch: "amd64", RAMMB: 32 * 1024, Tools: map[string]string{"Go": "1.27", "make": ""}}
	for _, ok := range []store.IssueHints{
		{},
		{OS: "Linux", Arch: "amd64", MinRAMGB: 32, Tools: []string{"go", "make"}},
		{Machine: "builder"}, {Machine: "m-uuid"}, {Machine: "ci"},
	} {
		if why := Unmet(ok, m); why != "" {
			t.Errorf("Unmet(%+v) = %q", ok, why)
		}
	}
	why := Unmet(store.IssueHints{OS: "darwin", Arch: "arm64", GPU: true, MinRAMGB: 64, Tools: []string{"nvcc", "go"}, Machine: "big"}, m)
	for _, want := range []string{"machine big", "os darwin", "arch arm64", "a GPU", "64 GB of RAM", "tool nvcc"} {
		if !strings.Contains(why, want) {
			t.Errorf("Unmet lacks %q: %s", want, why)
		}
	}
	if strings.Contains(why, "tool go") {
		t.Errorf("a tool the machine has is named: %s", why)
	}
	if Unmet(store.IssueHints{OS: "macos"}, Machine{OS: "darwin"}) != "" {
		t.Error("macos is darwin")
	}
}

func TestTailKeepsTheEndOnALine(t *testing.T) {
	if got := Tail([]byte("short\n"), 100); got != "short\n" {
		t.Fatalf("short output: %q", got)
	}
	out := strings.Repeat("ünïcode line\n", 600)
	got := Tail([]byte(out), 4096)
	if len(got) > 4096 || !strings.HasPrefix(got, "ünïcode line\n") || !strings.HasSuffix(got, "ünïcode line\n") || !utf8.ValidString(got) {
		t.Fatalf("tail of %d bytes starts %q", len(got), got[:20])
	}
}
