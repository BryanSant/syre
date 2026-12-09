package ids

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"testing"

	"github.com/google/uuid"
)

func TestUUIDIsV7AndOrdered(t *testing.T) {
	a, b := UUID(), UUID()
	u, err := uuid.Parse(a)
	if err != nil || u.Version() != 7 {
		t.Fatalf("UUID() = %q (version %v, err %v), want v7", a, u.Version(), err)
	}
	if !(a < b) {
		t.Fatalf("UUIDv7s not increasing: %s then %s", a, b)
	}
}

func TestNewFormatAndParse(t *testing.T) {
	for _, k := range Kinds {
		for range 20 {
			id, err := New(k, nil)
			if err != nil {
				t.Fatal(err)
			}
			got, sfx, ok := Parse(id)
			if !ok || got != k || len(sfx) != SuffixLength {
				t.Fatalf("New(%s) = %q; Parse = %v %q %v", k, id, got, sfx, ok)
			}
			if !Valid(k, id) || Valid(Chat, "t7qk3m") {
				t.Fatalf("Valid mismatch for %q", id)
			}
		}
	}
	for _, bad := range []string{
		"", "T7QK3M", "t-7qk3m", "tk-7qk3m", "i-7qk3m", "task-7qk3m", "t7qk3", "t7qk3i",
		"x7qk3m", "abc7qk3m", "mc7qkm", "75cca373-29b6-4692-840b-bd942267949f",
	} {
		if _, _, ok := Parse(bad); ok {
			t.Errorf("Parse(%q) accepted", bad)
		}
	}
	if got, sfx, ok := Parse("i7qk3m"); !ok || got != Issue || sfx != "7qk3m" {
		t.Fatalf("Parse(i7qk3m) = %v %q %v, want Issue 7qk3m true", got, sfx, ok)
	}
	if !Valid(Project, DefaultProjectSID) || DefaultProjectSID != "p00000" {
		t.Fatalf("default project sid invalid: %s", DefaultProjectSID)
	}
	if !IsUUIDv7(DefaultProjectID) {
		t.Fatalf("default project id is not a UUIDv7: %s", DefaultProjectID)
	}
}

func TestNewRetriesAndGrows(t *testing.T) {
	calls := 0
	id, err := New(Task, func(string) (bool, error) { calls++; return calls <= maxTriesPerLength, nil })
	if err != nil {
		t.Fatal(err)
	}
	if _, sfx, _ := Parse(id); len(sfx) != SuffixLength+1 {
		t.Fatalf("after %d collisions got %q, want a %d-char suffix", maxTriesPerLength, id, SuffixLength+1)
	}
	boom := errors.New("db down")
	if _, err := New(Task, func(string) (bool, error) { return false, boom }); !errors.Is(err, boom) {
		t.Fatalf("err = %v, want %v", err, boom)
	}
}

func TestLowEntropy(t *testing.T) {
	for s, want := range map[string]bool{"00000": true, "aaaab": true, "01234": true, "zyxwv": true, "7qk3m": false, "w47xk": false} {
		if got := lowEntropy(s); got != want {
			t.Errorf("lowEntropy(%q) = %v, want %v", s, got, want)
		}
	}
}

// Output shows IDs uppercase; a pasted one names the same record (SYR-B98N4).
func TestNormalize(t *testing.T) {
	for in, want := range map[string]string{
		"T81WCJ":                               "t81wcj",
		"t81wcj":                               "t81wcj",
		"I7QK3M":                               "i7qk3m",
		"CYvP2F":                               "cyvp2f",
		"SYR-3N286":                            "SYR-3N286", // an external ref, not ours
		"0193b6a2-7c1e-7a3b-9c2d-1e2f3a4b5c6d": "0193b6a2-7c1e-7a3b-9c2d-1e2f3a4b5c6d",
		"":                                     "",
	} {
		if got := Normalize(in); got != want {
			t.Errorf("Normalize(%q) = %q, want %q", in, got, want)
		}
	}
}

// testdata/parse_cases.json is shared with the web app's parseSid
// (web/src/core/routing/sid-links.spec.ts), so the two parsers cannot drift: a ref in
// any case parses as Parse(Normalize(ref)) does here.
func TestParseSharedCases(t *testing.T) {
	raw, err := os.ReadFile("testdata/parse_cases.json")
	if err != nil {
		t.Fatal(err)
	}
	var cases []struct{ Ref, Kind, Suffix string }
	if err := json.Unmarshal(raw, &cases); err != nil {
		t.Fatal(err)
	}
	for _, c := range cases {
		k, sfx, ok := Parse(Normalize(c.Ref))
		if string(k) != c.Kind || sfx != c.Suffix || ok != (c.Kind != "") {
			t.Errorf("Parse(Normalize(%q)) = %q %q %v, want %q %q", c.Ref, k, sfx, ok, c.Kind, c.Suffix)
		}
	}
}

// New never mints an ID that Parse reads as another kind: a one-letter kind is never
// followed by a character that would make a two-letter kind (m + c = mc).
func TestNewAvoidsTwoLetterPrefixes(t *testing.T) {
	for _, k := range Kinds {
		if len(k) != 1 {
			continue
		}
		for range 300 {
			id, err := New(k, nil)
			if err != nil {
				t.Fatal(err)
			}
			if got, _, ok := Parse(id); !ok || got != k {
				t.Fatalf("New(%s) = %q parses as %q %v", k, id, got, ok)
			}
		}
	}
}

type fakeResolver map[string]string

func (f fakeResolver) ResolveID(_ context.Context, _ Kind, ref string) (string, error) {
	if id, ok := f[ref]; ok {
		return id, nil
	}
	return "", errors.New("not found")
}

func TestResolve(t *testing.T) {
	r := fakeResolver{"t-abc": "0190-uuid"}
	ctx := context.Background()
	for ref, want := range map[string]string{" t-abc ": "0190-uuid", "t-zzz": "t-zzz", "": ""} {
		if got := Resolve(ctx, r, Task, ref); got != want {
			t.Errorf("Resolve(%q) = %q, want %q", ref, got, want)
		}
	}
	if got := Resolve(ctx, nil, Task, "t-abc"); got != "t-abc" {
		t.Errorf("Resolve with no resolver = %q", got)
	}
	a, b := "t-abc", "t-zzz"
	ResolveAll(ctx, r, map[Kind][]*string{Task: {&a, &b, nil}})
	if a != "0190-uuid" || b != "t-zzz" {
		t.Errorf("ResolveAll = %q, %q", a, b)
	}
}
