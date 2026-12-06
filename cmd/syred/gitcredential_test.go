package main

import (
	"bytes"
	"strings"
	"testing"

	"github.com/BryanSant/syre/internal/syrehome"
	"github.com/BryanSant/syre/internal/worker"
)

// syred git-credential hands git this identity's saved machine credential (nothing when
// there is none), and its helper line quotes paths for git's shell.
func TestGitCredentialHelper(t *testing.T) {
	state := t.TempDir()
	t.Setenv(syrehome.StateDirEnv, state)
	const id = "0196a1b2-c3d4-7e5f-8a9b-0c1d2e3f4a01"
	var out bytes.Buffer
	if err := runGitCredential(strings.NewReader("protocol=http\nhost=hub:8420\n\n"), &out, "get", id); err != nil || out.Len() != 0 {
		t.Fatalf("no credential: %v %q", err, out.String())
	}
	if err := worker.SaveCredential("", id, "smc_cred.secret"); err != nil {
		t.Fatal(err)
	}
	if err := runGitCredential(strings.NewReader("protocol=http\nhost=hub:8420\n\n"), &out, "get", id); err != nil ||
		out.String() != "username=syre-machine\npassword=smc_cred.secret\n" {
		t.Fatalf("get: %v %q", err, out.String())
	}
	out.Reset()
	if err := runGitCredential(strings.NewReader("\n"), &out, "erase", id); err != nil || out.Len() != 0 {
		t.Fatalf("erase: %v %q", err, out.String())
	}
	if h := gitCredentialHelper("/opt/Syre Bin/syred", "/home/it's/.syre", id); h !=
		`!'/opt/Syre Bin/syred' --home '/home/it'\''s/.syre' git-credential --id '`+id+`'` {
		t.Fatalf("helper %s", h)
	}
	if gitCredentialHelper("", "", id) != "" {
		t.Fatal("a helper without an executable")
	}
}
