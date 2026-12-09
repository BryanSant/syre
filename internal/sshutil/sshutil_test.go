package sshutil

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"
)

func TestParseSSHConfig(t *testing.T) {
	sample := `
# Personal homelab hosts
Host *
    ServerAliveInterval 60

Host bocabox
    HostName bocabox.local
    User bsant

Host daybreak-wsl
    HostName daybreak
    User bsant
    Port 2222

Host starscream
    HostName starscream.gyggly.com
`
	hosts := ParseSSHConfig(bytes.NewReader([]byte(sample)))
	if len(hosts) != 3 {
		t.Fatalf("expected 3 non-wildcard hosts, got %d: %+v", len(hosts), hosts)
	}
	if hosts[0].Alias != "bocabox" || hosts[0].Display != "bsant@bocabox.local" {
		t.Fatalf("unexpected first host: %+v", hosts[0])
	}
	if hosts[1].Alias != "daybreak-wsl" || hosts[1].Port != "2222" {
		t.Fatalf("unexpected second host: %+v", hosts[1])
	}
	if hosts[2].Alias != "starscream" || hosts[2].Display != "starscream.gyggly.com" {
		t.Fatalf("unexpected third host: %+v", hosts[2])
	}
}

// A Match block's settings belong to no Host before it, and every alias of a
// multi-pattern Host line gets its settings.
func TestParseSSHConfigMatchAndAliases(t *testing.T) {
	sample := `
Host one two three
    HostName shared.example
    User me

Match host shared.example exec "true"
    User someone-else
    Port 2200
`
	hosts := ParseSSHConfig(bytes.NewReader([]byte(sample)))
	if len(hosts) != 3 {
		t.Fatalf("hosts = %+v", hosts)
	}
	for _, h := range hosts {
		if h.HostName != "shared.example" || h.User != "me" || h.Port != "" {
			t.Fatalf("host %+v, want shared.example as me, no port", h)
		}
	}
}

// A confirmed host key lands on a line of its own, also after a known_hosts whose last
// line has no newline.
func TestAppendKnownHostOwnLine(t *testing.T) {
	kh := filepath.Join(t.TempDir(), "known_hosts")
	if err := os.WriteFile(kh, []byte("old.example ssh-ed25519 AAAA"), 0o600); err != nil {
		t.Fatal(err)
	}
	prev := userKnownHostsPath
	userKnownHostsPath = func() (string, error) { return kh, nil }
	t.Cleanup(func() { userKnownHostsPath = prev })
	if err := appendKnownHost("new.example ssh-ed25519 BBBB"); err != nil {
		t.Fatal(err)
	}
	got, _ := os.ReadFile(kh)
	if want := "old.example ssh-ed25519 AAAA\nnew.example ssh-ed25519 BBBB\n"; string(got) != want {
		t.Fatalf("known_hosts = %q, want %q", got, want)
	}
}
