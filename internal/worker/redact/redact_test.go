package redact

import (
	"strings"
	"testing"
)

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
