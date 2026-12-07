package protocol

import (
	"fmt"
	"log/slog"
	"time"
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
	// MsgGitMirror (hub → worker, not spooled): bring this machine's mirror of a hosted
	// repo to the refs named (GitMirror). The hub sends it after each push and again when
	// the machine links while a sync is pending.
	MsgGitMirror = "githost.mirror"
	// MsgGitMirrorSynced (worker → hub, spool class final_status): how a mirror sync
	// ended (GitMirrorSynced).
	MsgGitMirrorSynced = "githost.mirror.synced"
)

// GitCredential is the payload of githost.credential.
type GitCredential struct {
	Credential Secret `json:"credential"`
}

// GitMirror is the payload of githost.mirror. A mirror is a bare repository at
// <syred state dir>/mirrors/<Dir>, kept ref for ref equal to the hub's. The objects
// travel as a git bundle in the hub's blob store, downloaded over the link (blob.get,
// scope SyncID): no route to the hub's HTTP port is needed.
type GitMirror struct {
	// SyncID names this sync (the blob download's scope; the answer names it).
	SyncID string `json:"sync_id"`
	RepoID string `json:"repo_id"`
	// Dir is the mirror under the mirrors directory: "<project sid>/<repo sid>.git", the
	// hub's own layout (fixed, whatever the repo is renamed to).
	Dir string `json:"dir"`
	// Bundle holds the objects the mirror lacks (nil: it has them all; only refs move).
	// It is incremental against the refs the mirror last confirmed.
	Bundle *GitMirrorBundle `json:"bundle,omitempty"`
	// Refs are every ref the mirror must have afterwards (others are deleted).
	Refs map[string]string `json:"refs"`
	// Head is the branch HEAD names ("" leaves it).
	Head string `json:"head,omitempty"`
}

// GitMirrorBundle is a bundle in the hub's blob store.
type GitMirrorBundle struct {
	Digest string `json:"digest"`
	Size   int64  `json:"size"`
}

// GitMirrorSynced is the payload of githost.mirror.synced.
type GitMirrorSynced struct {
	SyncID string `json:"sync_id"`
	RepoID string `json:"repo_id"`
	// Path is the mirror on the machine.
	Path string `json:"path,omitempty"`
	// Refs are the mirror's refs afterwards.
	Refs map[string]string `json:"refs,omitempty"`
	// Error says why the sync failed ("" when it succeeded).
	Error string `json:"error,omitempty"`
	// Missing: the mirror lacks objects an incremental bundle assumed (it was deleted or
	// changed by hand); the hub sends everything next.
	Missing bool      `json:"missing,omitzero"`
	At      time.Time `json:"at"`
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
