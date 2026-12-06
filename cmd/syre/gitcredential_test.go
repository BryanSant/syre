package main

import (
	"bytes"
	"strings"
	"testing"
	"time"
)

// syre git-credential answers "get" with the device credential `syre login` saved for
// the hub the request names, and nothing for any other host; store and erase do nothing.
func TestGitCredentialHelper(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("SYRE_CONFIG_DIR", dir)
	t.Setenv("SYRE_TOKENS_FILE", "")
	_, path, err := loadCredentials()
	if err != nil {
		t.Fatal(err)
	}
	if err := saveCredentials(credentialsFile{Hubs: map[string]savedCredential{
		"http://hub.example:8420": {Token: "sdv_person", SavedAt: time.Now()},
	}}, path); err != nil {
		t.Fatal(err)
	}
	get := func(req string) string {
		t.Helper()
		var out bytes.Buffer
		if err := runGitCredential(strings.NewReader(req), &out, "get"); err != nil {
			t.Fatal(err)
		}
		return out.String()
	}
	if got := get("protocol=http\nhost=hub.example:8420\npath=git/Factory/api.git\n\n"); got != "username=syre\npassword=sdv_person\n" {
		t.Fatalf("get: %q", got)
	}
	for _, req := range []string{"protocol=https\nhost=github.com\n\n", "protocol=ssh\nhost=hub.example:8420\n\n", "\n"} {
		if got := get(req); got != "" {
			t.Fatalf("get %q: %q", req, got)
		}
	}
	for _, action := range []string{"store", "erase"} {
		var out bytes.Buffer
		if err := runGitCredential(strings.NewReader("protocol=http\nhost=hub.example:8420\npassword=x\n\n"), &out, action); err != nil || out.Len() != 0 {
			t.Fatalf("%s: %v %q", action, err, out.String())
		}
	}
	if err := runGitCredential(strings.NewReader("\n"), &bytes.Buffer{}, "approve"); err == nil {
		t.Fatal("an unknown action")
	}
}
