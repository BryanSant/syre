package redact

import (
	"strings"
	"testing"
	"unicode/utf8"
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

func TestTail(t *testing.T) {
	if got := Tail("short\n", 100); got != "short\n" {
		t.Fatalf("short output: %q", got)
	}
	out := strings.Repeat("ünïcode line\n", 600)
	got := Tail(out, 4096)
	if len(got) > 4096 || !strings.HasPrefix(got, "ünïcode line\n") || !strings.HasSuffix(got, "ünïcode line\n") || !utf8.ValidString(got) {
		t.Fatalf("tail of %d bytes starts %q", len(got), got[:20])
	}
	// No line starts in the tail: it still starts on a whole rune.
	if got := Tail(strings.Repeat("ü", 100), 51); !utf8.ValidString(got) || len(got) != 50 {
		t.Fatalf("tail without a line = %q", got)
	}
}
