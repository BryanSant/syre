// Package githost is the git host domain (docs/design/githost.md): bare repositories
// the hub keeps under its git directory (<home>/git/<project sid>/<repo sid>.git), served
// over smart HTTP on the hub's own listener (githosthttp) and, later, over SSH. A push
// is compared ref by ref in Go around git receive-pack (no hook scripts) and becomes a
// RefsUpdated event; the pipeline domain runs a hosted repo's default branch from it.
//
// The domain owns the bare repositories and their table (githostsql); the repo itself
// (its name, its projects, its default branch) is the legacy core's, reached through
// Repos. Who may read and write is decided here (Authorize) for a Principal the
// transport authenticated: any authenticated principal reads; people and machines
// write; MCP credentials only read.
package githost

import (
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"
)

// Errors of the domain. Each is wrapped with what was wrong.
var (
	ErrNotFound = errors.New("not found")
	ErrInvalid  = errors.New("invalid")
	// ErrUnauthorized: no credential, or one the hub does not know (HTTP 401: git asks
	// its credential helper).
	ErrUnauthorized = errors.New("authentication required")
	// ErrForbidden: a known principal that may not do this (HTTP 403).
	ErrForbidden = errors.New("forbidden")
)

// PrincipalKind is what authenticated a git request.
type PrincipalKind string

const (
	// PrincipalPerson: a person's device credential (the CLI's `syre git-credential`),
	// the recovery key, a trusted Tailscale identity, or anyone with --no-auth.
	PrincipalPerson PrincipalKind = "person"
	// PrincipalMachine: a machine credential (syred's `syred git-credential`).
	PrincipalMachine PrincipalKind = "machine"
	// PrincipalMCP: an MCP credential. It may read (clone, fetch), never push: the
	// Orchestrator's credential is not a way around Review.
	PrincipalMCP PrincipalKind = "mcp"
)

// Principal is who a git request is from, as its transport authenticated it.
type Principal struct {
	Kind PrincipalKind
	// Name is who it is in logs and events ("laptop (dv7k2m)", a machine's id).
	Name string
	// MachineID is the machine of a PrincipalMachine.
	MachineID string
}

// Service names the two git services a client asks for.
type GitService string

const (
	// UploadPack serves clone and fetch: a read.
	UploadPack GitService = "git-upload-pack"
	// ReceivePack takes a push: a write.
	ReceivePack GitService = "git-receive-pack"
)

// ParseGitService reads a service name as git sends it.
func ParseGitService(s string) (GitService, error) {
	switch GitService(s) {
	case UploadPack, ReceivePack:
		return GitService(s), nil
	}
	return "", fmt.Errorf("%w: unknown git service %q", ErrInvalid, s)
}

// Writes reports whether the service changes the repository.
func (g GitService) Writes() bool {
	switch g {
	case ReceivePack:
		return true
	case UploadPack:
		return false
	}
	return true
}

// Authorize decides whether p may use svc on a hosted repo. Every authenticated
// principal reads; people and machines write; an MCP credential is read-only.
func Authorize(p Principal, svc GitService) error {
	switch p.Kind {
	case PrincipalPerson, PrincipalMachine:
		return nil
	case PrincipalMCP:
		if svc.Writes() {
			return fmt.Errorf("%w: an MCP credential may clone and fetch, not push", ErrForbidden)
		}
		return nil
	}
	return fmt.Errorf("%w: unknown principal", ErrUnauthorized)
}

// Repo is a hosted repo: the legacy core's repo (by id) and where its bare repository is.
type Repo struct {
	RepoID string `json:"repo_id"`
	// ProjectID is the project the repo was created in: its directory's first segment.
	ProjectID string `json:"project_id"`
	// Dir is the bare repository, relative to the git directory, with forward slashes
	// ("<project sid>/<repo sid>.git"). It never changes, whatever the repo is renamed to.
	Dir       string    `json:"dir"`
	CreatedAt time.Time `json:"created_at"`
}

// Refs maps each ref name (refs/heads/main) to the object it points at.
type Refs map[string]string

// RefChange is one ref a push (or an import) changed. Old is "" for a ref it created,
// New is "" for one it deleted.
type RefChange struct {
	Ref string `json:"ref"`
	Old string `json:"old,omitempty"`
	New string `json:"new,omitempty"`
}

// Branch is the branch a change is on ("" for a tag or another kind of ref).
func (c RefChange) Branch() string {
	b, ok := strings.CutPrefix(c.Ref, "refs/heads/")
	if !ok {
		return ""
	}
	return b
}

// Diff lists what changed from before to after, by ref name.
func Diff(before, after Refs) []RefChange {
	names := slices.Collect(maps.Keys(after))
	for name := range before {
		if _, ok := after[name]; !ok {
			names = append(names, name)
		}
	}
	slices.Sort(names)
	var out []RefChange
	for _, name := range names {
		if before[name] != after[name] {
			out = append(out, RefChange{Ref: name, Old: before[name], New: after[name]})
		}
	}
	return out
}

// RefsUpdated says a hosted repo's refs changed: a push (over HTTP, later SSH) or an
// import. Published once the change is on disk, in the transaction that records the
// repo's new refs; a hub that stopped between the two publishes it when it starts
// (Service.Reconcile compares the refs on disk with the recorded ones).
type RefsUpdated struct {
	RepoID    string `json:"repo_id"`
	ProjectID string `json:"project_id"`
	// DefaultBranch is the bare repository's HEAD branch when the change landed.
	DefaultBranch string `json:"default_branch,omitempty"`
	// Pusher is who pushed (a Principal's name; "" for a change found at start).
	Pusher     string        `json:"pusher,omitempty"`
	PusherKind PrincipalKind `json:"pusher_kind,omitempty"`
	Changes    []RefChange   `json:"changes"`
	At         time.Time     `json:"at"`
}

// EventType names the event in the outbox.
func (RefsUpdated) EventType() string { return "githost.refs_updated" }

// Config tunes the git host (hub.toml [git]).
type Config struct {
	// MaxRequestBytes bounds one request body (a push's pack), after gzip (0: no bound).
	MaxRequestBytes int64
	// Timeout bounds one git request (0: DefaultTimeout).
	Timeout time.Duration
}

// DefaultTimeout bounds a git request when the configuration names none.
const DefaultTimeout = 30 * time.Minute
