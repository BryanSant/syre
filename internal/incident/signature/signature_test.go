package signature

import (
	"strings"
	"testing"
)

func TestNormalize(t *testing.T) {
	for _, c := range []struct{ in, want string }{
		{"panic: runtime error: index out of range [5] with length 3", "panic: runtime error: index out of range [<n>] with length <n>"},
		{"2026-12-06T14:02:03.123Z ERROR db timeout after 30.5s", "<ts> ERROR db timeout after <n>s"},
		{"2026-12-06 14:02:03,5+01:00 ERROR db timeout", "<ts> ERROR db timeout"},
		{"2026/12/06 14:02:03.123456 FATAL listen tcp 127.0.0.1:8080: bind: address already in use", "<ts> FATAL listen tcp <ip>: bind: address already in use"},
		{"Dec  6 14:02:03 api[4211]: segfault", "<ts> api[<n>]: segfault"},
		{"14:02:03.120 request 0193f0aa-0000-7000-8000-00000000beef failed", "<ts> request <uuid> failed"},
		{"goroutine 17 [running]: main.handler(0xc000123450, 0x1f)", "goroutine <n> [running]: main.handler(<hex>, <hex>)"},
		{"commit 1a2b3c4d5e6f7a8b9c0d not found", "commit <hex> not found"},
		{"request req_8fJ2kQ9z by worker-7f3a2 failed", "request <id> by <id> failed"},
		{"open /home/u/.syre/deploys/shop/staging/releases/rl8x9k2/api/config.toml: no such file", "open /home/u/.syre/deploys/shop/staging/releases/*/api/config.toml: no such file"},
		{"panic at /tmp/go-build123456/b001/main.go:42", "panic at /tmp/*/*/main.go:<n>"},
		{"\x1b[31mERROR\x1b[0m   disk\tfull  ", "ERROR disk full"},
		{"accepted deadbeef connection", "accepted deadbeef connection"},
		{"GET http://127.0.0.1:8080/healthz answered 500", "GET http://<ip>/healthz answered <n>"},
	} {
		if got := Normalize(c.in); got != c.want {
			t.Errorf("Normalize(%q)\n got %q\nwant %q", c.in, got, c.want)
		}
	}
}

// The same failure printed at other times, for other requests, at other places, is one
// signature; a different failure is another.
func TestNormalizeGroupsOneFailure(t *testing.T) {
	a := Normalize("2026-12-06T14:02:03Z panic: dial tcp 10.0.0.5:5432: connect: connection refused (attempt 3, req 0193f0aa-0000-7000-8000-00000000beef)")
	b := Normalize("2026-12-07T09:11:59.5Z panic: dial tcp 10.0.0.9:5433: connect: connection refused (attempt 17, req 0193f0ab-1111-7000-8000-0000000000aa)")
	if a != b {
		t.Fatalf("one failure, two signatures:\n%s\n%s", a, b)
	}
	if c := Normalize("2026-12-06T14:02:03Z panic: dial tcp 10.0.0.5:5432: i/o timeout"); c == a {
		t.Fatalf("two failures, one signature: %s", c)
	}
}

func TestNormalizeIsIdempotent(t *testing.T) {
	for _, in := range []string{
		"panic: runtime error: index out of range [5] with length 3",
		"2026/12/06 14:02:03 open /srv/r/rl8x9k2/x.go:42 0xdeadbeef1 req_8fJ2kQ9z 10.0.0.1:80",
		strings.Repeat("é panic 12 ", 40),
	} {
		once := Normalize(in)
		if twice := Normalize(once); twice != once {
			t.Errorf("not idempotent:\n%q\n%q", once, twice)
		}
	}
}

func TestNormalizeCutsAtACharacter(t *testing.T) {
	got := Normalize(strings.Repeat("é", 300))
	if len(got) > MaxLen || !strings.HasPrefix(got, "é") || strings.ContainsRune(got, '�') {
		t.Fatalf("cut %d bytes: %q", len(got), got)
	}
}
