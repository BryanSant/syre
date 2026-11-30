package chat

import (
	"runtime"
	"time"

	"github.com/BryanSant/syre/internal/protocol"
)

// Keychain-bound logins (SYR-SXR52). On macOS some agent CLIs (cursor-agent, copilot, agy)
// read their login from a Keychain item every time they start. When the item doesn't
// trust the reader (the CLI updated itself into a new, unsigned binary), each start
// raises a modal "wants to use your confidential information" prompt; Cancel makes the
// run fail, and a prober that simply tries again a few minutes later buries the user in
// prompts. So a probe of such a login that does not come back signed in is not retried
// for a while (backing off to hours), and a healthy one is re-run hourly, not every few
// minutes.

const (
	// keychainBackoffMin is the wait after the first failed probe of a keychain login;
	// each further failure doubles it, up to keychainBackoffMax.
	keychainBackoffMin = 15 * time.Minute
	keychainBackoffMax = 6 * time.Hour
	// acpKeychainProbeTTL is how long a healthy keychain login's ACP probe is reused
	// (acpProbeTTL for the rest): usage is still refreshed on every report.
	acpKeychainProbeTTL = time.Hour
)

// keychainOS is the platform whose agent CLIs keep their logins in the Keychain (a
// variable so tests on any platform can exercise it).
var keychainOS = runtime.GOOS

// keychainLogin reports whether an agent's CLI reads its login from the macOS Keychain
// for this account: a keychain-bound CLI on macOS with no token of its own.
func keychainLogin(agent string, env map[string]string, hasTokenFile bool) bool {
	if keychainOS != "darwin" {
		return false
	}
	info, ok := lookupAgent(agent)
	if !ok || !info.KeychainBound || hasTokenFile {
		return false
	}
	if agent == "cursor" && cursorFileStore(env) {
		return false // its login is a file (cursor_store.go)
	}
	return info.TokenEnv == "" || env[info.TokenEnv] == ""
}

// KeychainLogin reports whether the account's login is a macOS Keychain item its CLI
// reads at startup.
func (e AccountEntry) KeychainLogin() bool { return keychainLogin(e.Agent, e.Env, e.tokenFile != "") }

// accountKeychainLogin is KeychainLogin for a resolved account (a token file's contents
// are in its environment by then).
func accountKeychainLogin(a Account) bool { return keychainLogin(a.Agent, a.Env, false) }

// keychainBackoff is the wait after the fails-th failed probe in a row.
func keychainBackoff(fails int) time.Duration {
	d := keychainBackoffMin
	for i := 1; i < fails && d < keychainBackoffMax; i++ {
		d *= 2
	}
	return min(d, keychainBackoffMax)
}

// probeBackoff is a keychain login whose probes keep failing: no probe before until.
type probeBackoff struct {
	fails int
	until time.Time
	// last is the failed result, shown (with the note) while backing off.
	last protocol.AgentAccount
}

// keychainNote says why a keychain login is not checked again yet and how to fix it.
func keychainNote(e AccountEntry, until time.Time) string {
	label, relogin := e.Agent, ""
	if info, ok := lookupAgent(e.Agent); ok {
		label, relogin = info.Label, info.Relogin
	}
	fix := "choose Always Allow when macOS asks for the Keychain item"
	if relogin != "" {
		fix = "run `" + relogin + "` or " + fix
	}
	return "Syre couldn't read " + label + "'s login from the macOS Keychain (access was refused or it isn't signed in), so it won't check again until " +
		until.Local().Format("15:04") + ". To fix it now, " + fix + ", then refresh this account."
}

// withKeychainNote adds the back-off note to a failed result's auth detail.
func withKeychainNote(a protocol.AgentAccount, e AccountEntry, until time.Time) protocol.AgentAccount {
	note := keychainNote(e, until)
	if a.Auth.Detail == "" {
		a.Auth.Detail = note
	} else {
		a.Auth.Detail = note + " (" + a.Auth.Detail + ")"
	}
	return a
}
