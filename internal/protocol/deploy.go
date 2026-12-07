package protocol

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"log/slog"
	"maps"
	"slices"
	"strings"
	"time"
)

// Deploys (docs/design/factory.md, "Deploys"). The hub applies a release to an
// environment by sending deploy.apply to each of the environment's target machines; the
// target's syred (internal/worker/deploy) fetches each service's artifact from the hub's
// blob store over its link (blob.get), lays the release out in its own directory, runs the
// services, gates them on their health checks and rolls back to the previous release by
// itself when the gate fails. It reports progress (deploy.status) and the outcome
// (deploy.result); both are spooled, so an outcome reached while the hub sleeps is
// recorded when it wakes. deploy.rollback asks a target to return to the release it ran
// before a deploy (another target of the same deploy failed).
const (
	// MsgDeployApply (hub → worker): apply a release on this machine (DeployApply).
	MsgDeployApply = "deploy.apply"
	// MsgDeployRollback (hub → worker): return to the release this machine ran before a
	// deploy (DeployRollback). The worker answers with a deploy.result.
	MsgDeployRollback = "deploy.rollback"
	// MsgDeployStatus (worker → hub, spooled): a deploy moved on (DeployStatus).
	MsgDeployStatus = "deploy.status"
	// MsgDeployResult (worker → hub, spooled): how a deploy (or a rollback) ended on this
	// machine (DeployResult).
	MsgDeployResult = "deploy.result"
)

// DeployState is where a deploy (or one target of it) is. A deploy waits for a person's
// approval (production, unless the environment opts out), is queued until its targets
// are placed, applies, gates on the services' health, then ends in one of the final
// states. On the wire it is the plain lower-case string.
type DeployState string

const (
	DeployAwaitingApproval DeployState = "awaiting_approval"
	DeployQueued           DeployState = "queued"
	DeployApplying         DeployState = "applying"
	DeployHealthCheck      DeployState = "health_check"
	DeploySucceeded        DeployState = "succeeded"
	// DeployFailed: the release could not be applied (an artifact could not be fetched, a
	// service would not start) and the target is back on its previous release, or has none.
	DeployFailed DeployState = "failed"
	// DeployRolledBack: the release was applied and failed its health gate (or another
	// target's did), and the target runs its previous release again.
	DeployRolledBack DeployState = "rolled_back"
	DeployCanceled   DeployState = "canceled"
)

// DeployStates lists every deploy state.
var DeployStates = []DeployState{DeployAwaitingApproval, DeployQueued, DeployApplying, DeployHealthCheck,
	DeploySucceeded, DeployFailed, DeployRolledBack, DeployCanceled}

// Final reports whether s is a state a deploy ends in.
func (s DeployState) Final() bool {
	switch s {
	case DeploySucceeded, DeployFailed, DeployRolledBack, DeployCanceled:
		return true
	case DeployAwaitingApproval, DeployQueued, DeployApplying, DeployHealthCheck:
		return false
	}
	return false // not a deploy state
}

// Valid reports whether s is a deploy state.
func (s DeployState) Valid() bool {
	switch s {
	case DeployAwaitingApproval, DeployQueued, DeployApplying, DeployHealthCheck,
		DeploySucceeded, DeployFailed, DeployRolledBack, DeployCanceled:
		return true
	}
	return false
}

// HealthVerdict is a deploy's health gate verdict in a deploy.result ("" when the gate
// was not reached).
type HealthVerdict string

const (
	HealthPassed HealthVerdict = "passed"
	HealthFailed HealthVerdict = "failed"
	// HealthNone: no service of the release declares a health check; the gate passed
	// once each service was running for its start grace.
	HealthNone HealthVerdict = "none"
)

// ServiceKind is the kind of a deploy file's service: a binary run as a systemd user
// unit, or a compose project of the repo's images. Static services are not deployable
// yet.
type ServiceKind string

const (
	ServiceBinary  ServiceKind = "binary"
	ServiceCompose ServiceKind = "compose"
	ServiceStatic  ServiceKind = "static"
)

// DeployTailMax caps the log tail of a deploy.result (its last bytes, redacted).
const DeployTailMax = 4 << 10

// DeployApply is the payload of deploy.apply. Everything the target needs is in it: the
// target never reads the repo or the deploy file, and its secrets arrive here only.
type DeployApply struct {
	DeployID  string `json:"deploy_id"`
	DeploySID string `json:"deploy_sid"`
	// Project and Environment name where the release runs (for logs and directories).
	Project     string `json:"project"`
	Environment string `json:"environment"`
	ReleaseID   string `json:"release_id"`
	ReleaseSID  string `json:"release_sid"`
	// ReleaseDir is the release's directory name under the project's deploy root on the
	// target (the release's sid): the applier lays each service out in it and points the
	// project's current link at it.
	ReleaseDir string          `json:"release_dir"`
	Services   []DeployService `json:"services"`
	// Previous is the release this environment ran before (nil: none). The applier
	// returns to it when the health gate fails or the hub asks (deploy.rollback). The
	// target keeps its own record of what it runs; Previous is what the hub believes.
	Previous *DeployPrevious `json:"previous,omitzero"`
}

// DeployPrevious names the release an environment ran before a deploy.
type DeployPrevious struct {
	ReleaseID  string `json:"release_id"`
	ReleaseSID string `json:"release_sid"`
	ReleaseDir string `json:"release_dir"`
}

// DeployService is one service of a release, as its deploy file pinned it.
type DeployService struct {
	Name string `json:"name"`
	// Kind is ServiceBinary or ServiceCompose.
	Kind ServiceKind `json:"kind"`
	// Repo and SHA say where the service's code came from.
	Repo string `json:"repo"`
	SHA  string `json:"sha"`
	// Artifact is the file to run, fetched from the hub's blob store by digest with
	// blob.get (scope: the deploy id); a binary service's.
	Artifact DeployArtifact `json:"artifact,omitzero"`
	// Run is the command line; {bin} stands for the artifact's path on the target (a
	// binary service's).
	Run string `json:"run,omitempty"`
	// Compose is a compose service's compose file as the release runs it: the repo's file
	// at SHA with each pinned compose service's image: replaced by its image's local name
	// and digest (DeployImage.Ref + "@" + Digest).
	Compose string `json:"compose,omitempty"`
	// Images are the images a compose service's compose file pins, each fetched from the
	// hub's blob store over the link (manifest, config and layers by digest) and loaded
	// into the target's container runtime before the project starts.
	Images []DeployImage `json:"images,omitempty"`
	// Health is the service's health check (nil: none).
	Health *DeployHealth `json:"health,omitzero"`
	// Logs are regular expressions (RE2) that mark a failing service in its output.
	Logs []string `json:"logs,omitempty"`
	// SecretSet names the environment's secret set the service reads ("" none); Secrets
	// are its values, decrypted by the hub for this apply only. The applier writes them
	// to a file only the service's user can read and never logs them.
	SecretSet string       `json:"secret_set,omitempty"`
	Secrets   SecretValues `json:"secrets,omitempty"`
}

// DeployArtifact is a service's artifact: its name in the pipeline run, its blob's
// digest and size.
type DeployArtifact struct {
	Name   string `json:"name"`
	Digest string `json:"digest"`
	Size   int64  `json:"size"`
}

// DeployImage is one container image a compose service runs, as the release pins it.
type DeployImage struct {
	// Service is the compose service that runs it; Name the pipeline image ([[image]]).
	Service string `json:"service"`
	Name    string `json:"name"`
	// Ref is the name the target loads it under (localhost/<project key>/<name>, never a
	// registry it could be pulled from instead); Reference is where the hub's registry
	// keeps it (<project key>/<name>:<commit>).
	Ref       string `json:"ref"`
	Reference string `json:"reference,omitempty"`
	// Digest, MediaType and Size describe its root manifest (Size: the manifest's own
	// bytes); Blobs are every other digest it reaches (configs, layers, an index's
	// manifests), all in the hub's blob store.
	Digest    string   `json:"digest"`
	MediaType string   `json:"media_type"`
	Size      int64    `json:"size"`
	Blobs     []string `json:"blobs,omitempty"`
	// Platform is its os/arch ("linux/amd64").
	Platform string `json:"platform,omitempty"`
}

// Digests are every blob a service pins: its artifact's, or its images' manifests and
// what they reach. A target may fetch these for its deploy; the blob collector keeps them
// while the release is live.
func (s DeployService) Digests() []string {
	var out []string
	if s.Artifact.Digest != "" {
		out = append(out, s.Artifact.Digest)
	}
	for _, im := range s.Images {
		out = append(out, im.Digest)
		out = append(out, im.Blobs...)
	}
	return out
}

// Pin is what identifies the service's code in a release: its artifact's digest, or for
// a compose service the digest of its compose file as it runs (which names every image by
// digest). Two releases that pin a service alike run the same thing.
func (s DeployService) Pin() string {
	if s.Kind == ServiceCompose {
		sum := sha256.Sum256([]byte(s.Compose))
		return "sha256:" + hex.EncodeToString(sum[:])
	}
	return s.Artifact.Digest
}

// DeployHealth is a service's health check: an HTTP GET of HTTP must answer 2xx within
// Timeout, every Interval, once StartGrace has passed since the service started.
type DeployHealth struct {
	HTTP         string `json:"http"`
	IntervalMS   int64  `json:"interval_ms"`
	TimeoutMS    int64  `json:"timeout_ms"`
	StartGraceMS int64  `json:"start_grace_ms"`
}

// DeployRollback is the payload of deploy.rollback: return to the release this machine
// ran before deploy DeployID (Previous of its deploy.apply; with none, stop the
// release's services). The worker answers with a deploy.result of state rolled_back.
type DeployRollback struct {
	DeployID string `json:"deploy_id"`
	Reason   string `json:"reason,omitempty"`
}

// DeployStatus is the payload of deploy.status: a deploy moved to State (applying or
// health_check) on this machine; Note says what it is doing ("fetching api-linux-amd64").
type DeployStatus struct {
	DeployID string      `json:"deploy_id"`
	State    DeployState `json:"state"`
	Note     string      `json:"note,omitempty"`
	At       time.Time   `json:"at"`
}

// DeployResult is the payload of deploy.result.
type DeployResult struct {
	DeployID string `json:"deploy_id"`
	// State is DeploySucceeded, DeployFailed or DeployRolledBack.
	State DeployState `json:"state"`
	// Health is the health gate's verdict ("" when the gate was not reached).
	Health HealthVerdict `json:"health,omitempty"`
	// RolledBack: the machine runs the previous release again (or none, when there was
	// none).
	RolledBack bool   `json:"rolled_back,omitzero"`
	Error      string `json:"error,omitempty"`
	// Services are each service's outcome, in release order.
	Services []DeployServiceResult `json:"services,omitempty"`
	// LogTail is the end of the failing service's output, redacted (DeployTailMax).
	LogTail    string    `json:"log_tail,omitempty"`
	StartedAt  time.Time `json:"started_at,omitzero"`
	FinishedAt time.Time `json:"finished_at,omitzero"`
}

// DeployServiceResult is one service's outcome on a machine.
type DeployServiceResult struct {
	Name   string        `json:"name"`
	Health HealthVerdict `json:"health,omitempty"`
	Error  string        `json:"error,omitempty"`
}

// SecretValues are a secret set's values (key → value). They travel in deploy.apply
// only. Printing them (fmt, slog) shows their keys, never their values; JSON carries the
// values, because the target needs them.
type SecretValues map[string]string

// Keys are the set's keys, sorted.
func (s SecretValues) Keys() []string { return slices.Sorted(maps.Keys(s)) }

// String shows the keys only.
func (s SecretValues) String() string {
	return "secrets[" + strings.Join(s.Keys(), " ") + "]"
}

// GoString shows the keys only (%#v).
func (s SecretValues) GoString() string { return s.String() }

// Format prints the keys only, whatever the verb.
func (s SecretValues) Format(f fmt.State, _ rune) { _, _ = f.Write([]byte(s.String())) }

// LogValue logs the keys only.
func (s SecretValues) LogValue() slog.Value { return slog.StringValue(s.String()) }
