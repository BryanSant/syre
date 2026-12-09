package redact

import (
	"strings"
	"testing"
)

// A secret that contains another given secret is removed whole, whatever their order.
func TestSecretsLongestFirst(t *testing.T) {
	if out := Secrets("pw=hunter2-extra-long", "hunter2", "hunter2-extra-long"); strings.Contains(out, "extra") {
		t.Fatalf("leaked the longer secret's tail: %q", out)
	}
}

func TestSecrets(t *testing.T) {
	in := "Authorization: Bearer abcdefghijklmnop token=xyz12345 ghp_aaaaaaaaaaaaaaaaaaaaaaaa xai-abcdefghijklmnopqrst eyJhbGciOiJIUzI1.eyJzdWIiOiIxMjM0.c2lnbmF0dXJlMTIz mysecretvalue"
	out := Secrets(in, "mysecretvalue")
	for _, leak := range []string{"abcdefghijklmnop", "xyz12345", "ghp_aaaa", "xai-abcd", "eyJhbGci", "mysecretvalue"} {
		if strings.Contains(out, leak) {
			t.Errorf("leaked %q in %q", leak, out)
		}
	}
	if s := EnvSecrets(map[string]string{"GH_TOKEN": "t1", "HOME": "/h", "XAI_API_KEY": "k"}); len(s) != 2 {
		t.Errorf("EnvSecrets = %v", s)
	}
}

func TestValues(t *testing.T) {
	// Longest first: "secret-long" is not left as "[REDACTED]-long".
	got := Values("pw=secret-long other=abc then secret", []string{"secret", "secret-long", "abc"})
	if got != "pw="+Mark+" other=abc then "+Mark {
		t.Fatalf("got %q", got)
	}
}
