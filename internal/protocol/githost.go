package protocol

import (
	"fmt"
	"log/slog"
)

// The git host (docs/design/githost.md). The hub serves the repos it hosts over smart
// HTTP on its own listener; machines fetch and push with a machine credential that git
// asks `syred git-credential` for. A machine that joined with a code has its own; the
// machines the hub attaches to itself (its own, over the local socket, or over SSH) have
// none, so the hub mints one for each when it links and sends it as githost.credential.
const (
	// MsgGitCredential (hub → worker, not spooled): the machine credential syred hands
	// git for the hub's hosted repos (GitCredential). syred saves it with its identity.
	MsgGitCredential = "githost.credential"
)

// GitCredential is the payload of githost.credential.
type GitCredential struct {
	Credential Secret `json:"credential"`
}

// Secret is a credential on the wire. JSON carries it; printing it (fmt, slog) never
// shows it.
type Secret string

// String hides the value.
func (Secret) String() string { return "[secret]" }

// GoString hides the value (%#v).
func (s Secret) GoString() string { return s.String() }

// Format hides the value, whatever the verb.
func (s Secret) Format(f fmt.State, _ rune) { _, _ = f.Write([]byte(s.String())) }

// LogValue hides the value.
func (s Secret) LogValue() slog.Value { return slog.StringValue(s.String()) }
