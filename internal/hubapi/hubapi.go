// Package hubapi is what a domain's REST handler shares with the hub that mounts it
// (docs/design/modules.md, "One http.Handler per domain"): who may call each route, and
// the JSON helpers every Syre endpoint uses. A domain's handler is a plain http.Handler
// with its routes; the hub mounts each route behind the authentication its Access
// names, so the domain never sees sessions, devices or machine credentials.
package hubapi

import (
	"bytes"
	"context"
	"encoding/json/v2"
	"errors"
	"io"
	"net/http"
	"strings"

	"github.com/BryanSant/syre/internal/ids"
	"github.com/BryanSant/syre/internal/protocol"
)

// Access is who may call a route.
type Access int

const (
	// Person: a person's session or device (the web app, the CLI); MCP credentials too
	// where the hub admits them for browser routes.
	Person Access = iota
	// Machine: a machine credential only.
	Machine
	// MachineOrPerson: a machine credential, or what Person admits.
	MachineOrPerson
	// Public: anyone; the request authenticates itself (a machine's join code), and the
	// domain rate-limits what it must.
	Public
)

// Route is one REST route (a net/http ServeMux pattern) and who may call it.
type Route struct {
	Pattern string
	Access  Access
}

// Module is a domain's REST surface.
type Module interface {
	http.Handler
	// Routes lists the patterns the handler serves.
	Routes() []Route
}

// Tools that are not the web app (git, a container registry client) authenticate each
// request with a token the hub already knows, as HTTP Basic (the password is the token)
// or a bearer, never with a browser session. The hub turns the token into a Principal;
// each domain decides what a principal may do (githost.Authorize, registry.Authorize).

// PrincipalKind is what authenticated a tool's request.
type PrincipalKind string

const (
	// PrincipalPerson: a person's device credential (`syre login`), the recovery key, a
	// trusted Tailscale identity, or anyone with --no-auth.
	PrincipalPerson PrincipalKind = "person"
	// PrincipalMachine: a machine credential (smc_…, syred's own).
	PrincipalMachine PrincipalKind = "machine"
	// PrincipalMCP: an MCP credential. Domains let it read, never write: the
	// Orchestrator's credential is not a way around Review.
	PrincipalMCP PrincipalKind = "mcp"
)

// Principal is who a tool's request is from, as the hub authenticated it.
type Principal struct {
	Kind PrincipalKind
	// Name is who it is in logs and events ("laptop (dv7k2m)", a machine's sid).
	Name string
	// MachineID is the machine of a PrincipalMachine.
	MachineID string
}

// ErrUnauthorized: no credential, or one the hub does not know (HTTP 401 with a
// WWW-Authenticate challenge, so the tool asks its credential helper).
var ErrUnauthorized = errors.New("authentication required")

// Authenticator says who a tool's HTTP request is from. It returns an error wrapping
// ErrUnauthorized for a request without a credential, or with one the hub does not know.
type Authenticator interface {
	Principal(r *http.Request) (Principal, error)
}

type personKey struct{}

// WithPersonName attaches the person a request was authenticated as (the hub does it for
// Person routes; MCP credentials never reach them).
func WithPersonName(ctx context.Context, name string) context.Context {
	return context.WithValue(ctx, personKey{}, name)
}

// PersonName is the person a request was authenticated as ("" for none: a machine
// credential, or a context the hub did not authenticate).
func PersonName(ctx context.Context) string {
	name, _ := ctx.Value(personKey{}).(string)
	return name
}

// WriteJSON writes v as the JSON response with status.
func WriteJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.MarshalWrite(w, v, protocol.JSONOptions)
}

// WriteError writes {"error": msg} with status.
func WriteError(w http.ResponseWriter, status int, msg string) {
	WriteJSON(w, status, map[string]string{"error": msg})
}

// ByRef resolves the {id} path value of a route naming kind (an id, a sid or, for an
// issue, a slug) to its id before calling next. A ref that names more than one record
// (an external ID used in two projects) is a 409 that says so, never a guess; a ref that
// names nothing is left as given for next's own lookup to report as not found.
func ByRef(refs ids.Resolver, kind ids.Kind, next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if ref := strings.TrimSpace(r.PathValue("id")); ref != "" {
			id, err := refs.ResolveID(r.Context(), kind, ref)
			switch {
			case err == nil:
				r.SetPathValue("id", id)
			case errors.Is(err, ids.ErrAmbiguousRef):
				WriteError(w, http.StatusConflict, err.Error())
				return
			default:
				r.SetPathValue("id", ref)
			}
		}
		next(w, r)
	}
}

// DecodeJSON reads the request body as one JSON value into v; false (answered) when it
// is not one or is too large.
func DecodeJSON(w http.ResponseWriter, r *http.Request, v any) bool {
	return decodeBody(w, r, v, false)
}

// DecodeOptionalJSON is DecodeJSON, except that an empty (or all-whitespace) body
// succeeds and leaves v untouched.
func DecodeOptionalJSON(w http.ResponseWriter, r *http.Request, v any) bool {
	return decodeBody(w, r, v, true)
}

// HasBody reports whether r carries a request body: a positive length, or an unknown
// one with a body to read.
func HasBody(r *http.Request) bool {
	return r.ContentLength > 0 || (r.ContentLength < 0 && r.Body != nil && r.Body != http.NoBody)
}

// decodeBody is DecodeJSON; with allowEmpty an empty body succeeds.
func decodeBody(w http.ResponseWriter, r *http.Request, v any, allowEmpty bool) bool {
	b, err := io.ReadAll(r.Body)
	if err == nil {
		if allowEmpty && len(bytes.TrimSpace(b)) == 0 {
			return true
		}
		err = json.Unmarshal(b, v)
	}
	if err != nil {
		var mbe *http.MaxBytesError
		if errors.As(err, &mbe) {
			WriteError(w, http.StatusRequestEntityTooLarge, "request body too large")
			return false
		}
		WriteError(w, http.StatusBadRequest, "invalid json")
		return false
	}
	return true
}
