package secrets

import (
	"crypto/rand"
	"encoding/base64"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

const plain = "sk-ant-very-secret-plaintext"

func testBox(t *testing.T) *Box {
	t.Helper()
	t.Setenv(KeyEnv, "")
	b, err := Load(filepath.Join(t.TempDir(), "k"))
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// noPlaintext fails when err's text carries the secret.
func noPlaintext(t *testing.T, err error) {
	t.Helper()
	if err != nil && strings.Contains(err.Error(), plain) {
		t.Fatalf("error text carries the plaintext: %v", err)
	}
}

func TestSealOpenRoundTrip(t *testing.T) {
	b := testBox(t)
	rec := CredentialProfile("cred_1")
	sealed, err := b.Seal(rec, plain)
	if err != nil {
		t.Fatal(err)
	}
	if !IsSealed(sealed) || strings.Contains(sealed, plain) {
		t.Fatalf("value not sealed: %q", sealed)
	}
	again, _ := b.Seal(rec, plain)
	if again == sealed {
		t.Fatal("sealing must use a fresh nonce each time")
	}
	got, err := b.Open(rec, sealed)
	if err != nil || got != plain {
		t.Fatalf("Open = %q, %v", got, err)
	}
	if s, err := b.Seal(rec, ""); s != "" || err != nil {
		t.Fatalf("empty value must stay empty, got %q, %v", s, err)
	}
	// Ids and setting keys with the label's separator round-trip.
	key := Setting("forge_token:github.example.com")
	sealed, _ = b.Seal(key, plain)
	if got, err := b.Open(key, sealed); err != nil || got != plain {
		t.Fatalf("Open(setting with ':') = %q, %v", got, err)
	}
}

func TestBindingRequired(t *testing.T) {
	b := testBox(t)
	for _, rec := range []Binding{{}, CredentialProfile(""), Setting(""), AgentProfileMCPSecrets("")} {
		if _, err := b.Seal(rec, plain); !errors.Is(err, ErrNoBinding) {
			t.Fatalf("Seal(%v) = %v, want ErrNoBinding", rec, err)
		}
		if _, err := b.Seal(rec, ""); !errors.Is(err, ErrNoBinding) {
			t.Fatalf("Seal(%v, \"\") = %v, want ErrNoBinding", rec, err)
		}
		if _, err := b.Open(rec, ""); !errors.Is(err, ErrNoBinding) {
			t.Fatalf("Open(%v) = %v, want ErrNoBinding", rec, err)
		}
	}
}

// TestSealedValueBoundToRecord: a value read as another record (another id, another
// kind with the same id, the binding's fields swapped) does not open, and says so.
func TestSealedValueBoundToRecord(t *testing.T) {
	b := testBox(t)
	sealed, _ := b.Seal(CredentialProfile("cred_a"), plain)
	for _, other := range []Binding{
		CredentialProfile("cred_b"),
		CredentialProfile("cred_a "),
		AgentProfileMCPSecrets("cred_a"),
		Setting("cred_a"),
		{kind: "cred_a", id: kindCredentialProfile}, // fields swapped
	} {
		got, err := b.Open(other, sealed)
		if !errors.Is(err, ErrWrongRecord) || got != "" {
			t.Fatalf("Open(%v) = %q, %v; want ErrWrongRecord", other, got, err)
		}
		if !strings.Contains(err.Error(), "does not belong to this record") {
			t.Fatalf("error does not say the value belongs elsewhere: %v", err)
		}
		noPlaintext(t, err)
	}
}

// TestRelabeledValueDoesNotOpen: rewriting the clear-text label to the reading record's
// does not help, since the AEAD authenticates the binding itself.
func TestRelabeledValueDoesNotOpen(t *testing.T) {
	b := testBox(t)
	from, to := Setting("llm_api_key"), Setting("xai_mgmt:acct")
	sealed, _ := b.Seal(from, plain)
	relabeled := strings.Replace(sealed, from.label(), to.label(), 1)
	if relabeled == sealed {
		t.Fatal("label not found in the sealed value")
	}
	got, err := b.Open(to, relabeled)
	if !errors.Is(err, ErrUndecryptable) || got != "" {
		t.Fatalf("Open(relabeled) = %q, %v; want ErrUndecryptable", got, err)
	}
	noPlaintext(t, err)
}

func TestMalformedValuesRejected(t *testing.T) {
	b := testBox(t)
	rec := Setting("llm_api_key")
	sealed, _ := b.Seal(rec, plain)
	body := sealed[strings.LastIndex(sealed, ":")+1:]
	raw, _ := base64.StdEncoding.DecodeString(body)
	flipped := append([]byte(nil), raw...)
	flipped[len(flipped)-1] ^= 1
	withBody := func(r []byte) string {
		return strings.TrimSuffix(sealed, body) + base64.StdEncoding.EncodeToString(r)
	}
	cases := map[string]struct {
		stored string
		want   error
	}{
		"plaintext":          {plain, ErrNotSealed},
		"unbound older form": {"enc:v1:" + body, ErrNotSealed},
		"no label":           {prefix + body, ErrNotSealed},
		"bad base64":         {strings.TrimSuffix(sealed, body) + "!!!", ErrNotSealed},
		"truncated to nonce": {withBody(raw[:12]), ErrUndecryptable},
		"truncated":          {withBody(raw[:len(raw)-1]), ErrUndecryptable},
		"empty body":         {strings.TrimSuffix(sealed, body), ErrUndecryptable},
		"tampered":           {withBody(flipped), ErrUndecryptable},
		"truncated string":   {sealed[:len(sealed)-6], ErrNotSealed},
	}
	for name, c := range cases {
		got, err := b.Open(rec, c.stored)
		if got != "" || !errors.Is(err, c.want) {
			t.Errorf("%s: Open = %q, %v; want %v", name, got, err, c.want)
		}
		noPlaintext(t, err)
	}
	if got, err := b.Open(rec, ""); err != nil || got != "" {
		t.Fatalf("Open(\"\") = %q, %v; want empty", got, err)
	}
}

func TestKeyFilePersistsAndIsPrivate(t *testing.T) {
	t.Setenv(KeyEnv, "")
	path := filepath.Join(t.TempDir(), "sub", "syre-secret.key")
	b1, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}
	rec := Setting("k")
	sealed, _ := b1.Seal(rec, "v")
	b2, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}
	if got, err := b2.Open(rec, sealed); err != nil || got != "v" {
		t.Fatalf("reloaded key cannot open: %q, %v", got, err)
	}
	if left, _ := filepath.Glob(filepath.Join(filepath.Dir(path), ".*tmp-*")); len(left) > 0 {
		t.Fatalf("temporary key files left behind: %v", left)
	}
	if runtime.GOOS != "windows" {
		info, _ := os.Stat(path)
		if info.Mode().Perm() != 0o600 {
			t.Fatalf("key file mode = %v, want 0600", info.Mode().Perm())
		}
	}
}

func TestKeyFileOthersCanReadRefused(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("file modes do not describe access on Windows")
	}
	t.Setenv(KeyEnv, "")
	path := filepath.Join(t.TempDir(), "k")
	if _, err := Load(path); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(path, 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := Load(path); err == nil || !strings.Contains(err.Error(), "chmod 600") {
		t.Fatalf("Load of a world-readable key file = %v; want a refusal", err)
	}
}

func TestBadKeyFileRefused(t *testing.T) {
	t.Setenv(KeyEnv, "")
	dir := t.TempDir()
	for name, content := range map[string]string{
		"empty":     "",
		"not b64":   "not base64!\n",
		"too short": base64.StdEncoding.EncodeToString(make([]byte, 16)) + "\n",
	} {
		path := filepath.Join(dir, strings.ReplaceAll(name, " ", "-"))
		if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := Load(path); err == nil {
			t.Fatalf("%s key file accepted", name)
		}
		if got, _ := os.ReadFile(path); string(got) != content {
			t.Fatalf("%s key file was rewritten", name)
		}
	}
}

func TestWrongKeyFailsClearly(t *testing.T) {
	t.Setenv(KeyEnv, "")
	b1, _ := Load(filepath.Join(t.TempDir(), "a"))
	b2, _ := Load(filepath.Join(t.TempDir(), "b"))
	rec := CredentialProfile("cred_1")
	sealed, _ := b1.Seal(rec, plain)
	_, err := b2.Open(rec, sealed)
	if !errors.Is(err, ErrUndecryptable) || !strings.Contains(err.Error(), "wrong or rotated") {
		t.Fatalf("expected a clear wrong-key error, got %v", err)
	}
	noPlaintext(t, err)
}

func TestKeyFromEnvironment(t *testing.T) {
	key := make([]byte, 32)
	_, _ = rand.Read(key)
	t.Setenv(KeyEnv, base64.StdEncoding.EncodeToString(key))
	path := filepath.Join(t.TempDir(), "unused.key")
	b, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatal("no key file should be created when the key comes from the environment")
	}
	rec := Setting("k")
	sealed, _ := b.Seal(rec, "v")
	direct, _ := New(key)
	if got, err := direct.Open(rec, sealed); err != nil || got != "v" {
		t.Fatalf("env key mismatch: %q, %v", got, err)
	}
	t.Setenv(KeyEnv, "not-base64!")
	if _, err := Load(path); err == nil || strings.Contains(err.Error(), "not-base64") {
		t.Fatalf("invalid env key must error without echoing it, got %v", err)
	}
}
