package chat

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

// On macOS syred makes cursor-agent use its file store, unless the environment already
// chose one; elsewhere it changes nothing.
func TestUseCursorFileCredentials(t *testing.T) {
	prev := keychainOS
	t.Cleanup(func() { keychainOS = prev })

	keychainOS = "linux"
	t.Setenv(cursorStoreEnv, "")
	os.Unsetenv(cursorStoreEnv)
	UseCursorFileCredentials()
	if v, ok := os.LookupEnv(cursorStoreEnv); ok {
		t.Fatalf("linux: set to %q", v)
	}

	keychainOS = "darwin"
	UseCursorFileCredentials()
	if got := os.Getenv(cursorStoreEnv); got != "file" {
		t.Fatalf("darwin: %q, want file", got)
	}
	t.Setenv(cursorStoreEnv, "memory")
	UseCursorFileCredentials()
	if got := os.Getenv(cursorStoreEnv); got != "memory" {
		t.Fatalf("an explicit store was overridden: %q", got)
	}
}

// With the file store a Cursor login is not a Keychain login: no keychain back-off,
// and the per-account note talks about HOME, not the Keychain.
func TestCursorFileStoreIsNotKeychainBound(t *testing.T) {
	prev := keychainOS
	t.Cleanup(func() { keychainOS = prev })
	keychainOS = "darwin"
	t.Setenv(cursorStoreEnv, "file")
	if keychainLogin("cursor", nil, false) {
		t.Fatal("cursor with the file store counted as a keychain login")
	}
	if !keychainLogin("cursor", map[string]string{cursorStoreEnv: ""}, false) {
		t.Fatal("cursor on its default store should still count as a keychain login")
	}
	if !keychainLogin("copilot", nil, false) {
		t.Fatal("copilot is still keychain-bound")
	}
}

func TestCursorAuthFile(t *testing.T) {
	home := t.TempDir()
	acct := Account{Env: map[string]string{"HOME": home}}
	if got, want := cursorAuthFile(acct, "darwin"), filepath.Join(home, ".cursor", "auth.json"); got != want {
		t.Errorf("darwin: %s, want %s", got, want)
	}
	if got, want := cursorAuthFile(acct, "linux"), filepath.Join(home, ".config", "cursor", "auth.json"); got != want {
		t.Errorf("linux: %s, want %s", got, want)
	}
	acct.Env["XDG_CONFIG_HOME"] = filepath.Join(home, "cfg")
	if got := cursorAuthFile(acct, "linux"); got != filepath.Join(home, "cfg", "cursor", "auth.json") {
		t.Errorf("linux XDG: %s", got)
	}
	acct.Env["APPDATA"] = filepath.Join(home, "AppData")
	if got := cursorAuthFile(acct, "windows"); got != filepath.Join(home, "AppData", "Cursor", "auth.json") {
		t.Errorf("windows: %s", got)
	}
}

// cursorToken finds the login in the file store under the account's HOME.
func TestCursorTokenReadsTheFileStore(t *testing.T) {
	home := t.TempDir()
	path := cursorAuthFile(Account{Env: map[string]string{"HOME": home}}, keychainOSForTokenTest())
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(`{"accessToken":"tok-file","refreshToken":"r"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	tok, note := cursorToken(t.Context(), Account{ID: "cursor", Env: map[string]string{"HOME": home, "XDG_CONFIG_HOME": ""}})
	if tok != "tok-file" {
		t.Fatalf("cursorToken = %q, %q", tok, note)
	}
	if strings.Contains(note, "Keychain") {
		t.Fatalf("note mentions the Keychain: %q", note)
	}
}

func keychainOSForTokenTest() string { return runtime.GOOS }
