package chat

import (
	"os"
	"path/filepath"
	"strings"
)

// Cursor's login without the macOS Keychain. cursor-agent keeps its login in the Keychain
// by default on a Mac, and every start reads it. Each self-update is a new binary the
// Keychain item doesn't trust, so every cursor-agent Syre starts (probes, chats, logins,
// status checks, tasks) raised a "wants to use your confidential information" dialog;
// one that looks like an SSH session also writes and deletes a "cursor-keychain-probe"
// item first. Users drowned in dialogs.
//
// cursor-agent's AGENT_CLI_CREDENTIAL_STORE=file keeps the login in a file instead
// ($HOME/.cursor/auth.json on macOS, $XDG_CONFIG_HOME/cursor/auth.json on Linux) and
// never touches the Keychain: no secret store is built at all, and the keychain probe
// only runs for the default store. syred sets it for itself on macOS, so every agent
// process it starts inherits it. An account's own env can still say otherwise.

// cursorStoreEnv is cursor-agent's credential store switch: "file", "memory" or default.
const cursorStoreEnv = "AGENT_CLI_CREDENTIAL_STORE"

// UseCursorFileCredentials makes cursor-agent processes this one starts keep their login
// in a file, not the macOS Keychain (see above). It changes nothing elsewhere, or when
// the environment already chooses a store. Call it once at daemon start.
func UseCursorFileCredentials() {
	if keychainOS == "darwin" && os.Getenv(cursorStoreEnv) == "" {
		_ = os.Setenv(cursorStoreEnv, "file")
	}
}

// cursorFileStore reports whether a cursor-agent run with the account env env (over
// syred's own) uses the file store.
func cursorFileStore(env map[string]string) bool {
	v, ok := env[cursorStoreEnv]
	if !ok {
		v = os.Getenv(cursorStoreEnv)
	}
	return strings.EqualFold(strings.TrimSpace(v), "file")
}

// cursorAuthFile is where cursor-agent's file store keeps the account's login: under its
// HOME on macOS (CURSOR_CONFIG_DIR does not move it), under APPDATA on Windows, under
// XDG_CONFIG_HOME elsewhere.
func cursorAuthFile(acct Account, goos string) string {
	home := strings.TrimSpace(acct.Env["HOME"])
	if home == "" {
		home, _ = os.UserHomeDir()
	}
	switch goos {
	case "darwin":
		return filepath.Join(home, ".cursor", "auth.json")
	case "windows":
		app := strings.TrimSpace(acct.Env["APPDATA"])
		if app == "" {
			app = os.Getenv("APPDATA")
		}
		if app == "" {
			app = filepath.Join(home, "AppData", "Roaming")
		}
		return filepath.Join(app, "Cursor", "auth.json")
	}
	cfg := strings.TrimSpace(acct.Env["XDG_CONFIG_HOME"])
	if _, set := acct.Env["XDG_CONFIG_HOME"]; !set && strings.TrimSpace(acct.Env["HOME"]) == "" {
		cfg = os.Getenv("XDG_CONFIG_HOME")
	}
	if cfg == "" {
		cfg = filepath.Join(home, ".config")
	}
	return filepath.Join(cfg, "cursor", "auth.json")
}
