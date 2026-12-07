package protocol

import "time"

// Runbooks (docs/design/runbooks.md). A repo's .syre/host.toml is an ordered list of
// idempotent steps (check, apply script, check again) that prepare a host. The hub never
// runs one itself: it sends a reviewed commit's runbook, scripts included and pinned by
// digest, to syred, which either proves it on a disposable guest (runbook.prove: apply it
// to a fresh guest of the target's OS twice; the second pass must find every step
// satisfied) or applies it to the machine it runs on (runbook.apply). Steps and results
// are spooled, so an outcome reached while the hub sleeps is recorded when it wakes.
const (
	// MsgRunbookApply (hub → worker): apply a runbook to this machine (RunbookApply).
	MsgRunbookApply = "runbook.apply"
	// MsgRunbookStep (worker → hub, spooled): a step of an application moved on
	// (RunbookStepReport).
	MsgRunbookStep = "runbook.step"
	// MsgRunbookResult (worker → hub, spooled): how an application ended on this machine
	// (RunbookResult).
	MsgRunbookResult = "runbook.result"
	// MsgRunbookProve (hub → worker): prove a runbook on a disposable guest (RunbookProve).
	MsgRunbookProve = "runbook.prove"
	// MsgRunbookProof (worker → hub, spooled): how a proof ended (RunbookProof).
	MsgRunbookProof = "runbook.proof"
)

// RunbookTailMax caps a step's output tail (its last bytes, redacted); RunbookPlanMax a
// tofu step's plan.
const (
	RunbookTailMax = 4 << 10
	RunbookPlanMax = 32 << 10
)

// RunbookStepKind is what a step runs: a check command and an apply script, or an
// OpenTofu module (its check is `tofu plan -detailed-exitcode`, its apply `tofu apply`
// of the plan that check made).
type RunbookStepKind string

const (
	RunbookStepScript RunbookStepKind = "script"
	RunbookStepTofu   RunbookStepKind = "tofu"
)

// RunbookStep is one step of a runbook as syred runs it.
type RunbookStep struct {
	Name string          `json:"name"`
	Kind RunbookStepKind `json:"kind"`
	// Check is the shell command that exits 0 when the host has what the step makes (a
	// script step's).
	Check string `json:"check,omitempty"`
	// Apply is the repo path of the step's script (one of the message's Scripts; a script
	// step's).
	Apply      string `json:"apply,omitempty"`
	Privileged bool   `json:"privileged,omitzero"`
	// Tofu is a tofu step's module and settings.
	Tofu *RunbookTofu `json:"tofu,omitzero"`
	// TimeoutMS bounds the apply script (a tofu step's init, plan and apply, each).
	TimeoutMS int64           `json:"timeout_ms"`
	Requires  RunbookRequires `json:"requires,omitzero"`
}

// RunbookTofu is a tofu step: the module's directory in the repo (its files are among
// the message's Scripts), its variables (-var), its backend configuration
// (-backend-config), and the environment's secret set whose values tofu sees in its
// environment (TF_VAR_name, a provider's token).
type RunbookTofu struct {
	Dir       string            `json:"dir"`
	Vars      map[string]string `json:"vars,omitempty"`
	Backend   map[string]string `json:"backend,omitempty"`
	SecretSet string            `json:"secret_set,omitempty"`
	// Secrets are SecretSet's values, decrypted by the hub for one runbook.apply only:
	// never in a revision, a proof or a report. syred redacts them from every output.
	Secrets SecretValues `json:"secrets,omitempty"`
}

// RunbookRequires limits a step to hosts that have these (internal/runbook/spec).
type RunbookRequires struct {
	OS      string `json:"os,omitempty"`
	Arch    string `json:"arch,omitempty"`
	Distro  string `json:"distro,omitempty"`
	Version string `json:"version,omitempty"`
}

// RunbookScript is a script a runbook's steps name, with its content and its digest
// ("sha256:<hex>" of the content): syred writes it only when the content matches.
type RunbookScript struct {
	Path    string `json:"path"`
	Digest  string `json:"digest"`
	Content string `json:"content"`
}

// RunbookApply is the payload of runbook.apply. Everything syred runs is in it: it never
// reads the repo.
type RunbookApply struct {
	ApplicationID  string `json:"application_id"`
	ApplicationSID string `json:"application_sid"`
	Project        string `json:"project"`
	Repo           string `json:"repo"`
	SHA            string `json:"sha"`
	// Digest is the runbook's (its file and every script).
	Digest  string          `json:"digest"`
	Steps   []RunbookStep   `json:"steps"`
	Scripts []RunbookScript `json:"scripts"`
	// Plan asks for a plan pass: every step's check runs, nothing is applied, and a tofu
	// step's plan is kept on the machine for the apply of the same application, which a
	// person approves having seen it (RunbookStepReport.Plan).
	Plan bool `json:"plan,omitzero"`
}

// RunbookStepOutcome is where one step of a runbook is.
type RunbookStepOutcome string

const (
	RunbookStepPending RunbookStepOutcome = "pending"
	RunbookStepRunning RunbookStepOutcome = "running"
	// RunbookStepSatisfied: the check passed before apply; nothing was changed.
	RunbookStepSatisfied RunbookStepOutcome = "satisfied"
	// RunbookStepApplied: the check failed, the script ran, and the check passed after it.
	RunbookStepApplied RunbookStepOutcome = "applied"
	// RunbookStepFailed: the script failed, timed out, or the check still failed after it.
	RunbookStepFailed RunbookStepOutcome = "failed"
	// RunbookStepSkipped: not for this host (its requires), or an earlier step failed.
	RunbookStepSkipped RunbookStepOutcome = "skipped"
	// RunbookStepPlanned: a plan pass found the step not satisfied: applying it would
	// change the host (a tofu step: its plan is in the report).
	RunbookStepPlanned RunbookStepOutcome = "planned"
)

// Final reports whether o is an outcome a step ends in.
func (o RunbookStepOutcome) Final() bool {
	switch o {
	case RunbookStepSatisfied, RunbookStepApplied, RunbookStepFailed, RunbookStepSkipped, RunbookStepPlanned:
		return true
	case RunbookStepPending, RunbookStepRunning:
		return false
	}
	return false
}

// RunbookStepReport is one step's state: in runbook.step as it moves, and in a result.
type RunbookStepReport struct {
	// ApplicationID is set in runbook.step only.
	ApplicationID string             `json:"application_id,omitempty"`
	Index         int                `json:"index"`
	Name          string             `json:"name"`
	Outcome       RunbookStepOutcome `json:"outcome"`
	// Note says why a step was skipped or failed ("needs distro debian", "the check still
	// fails after apply").
	Note string `json:"note,omitempty"`
	// Exit is the apply script's exit code (-1: did not start or timed out; 0 when apply
	// did not run).
	Exit       int    `json:"exit"`
	DurationMS int64  `json:"duration_ms,omitzero"`
	Tail       string `json:"tail,omitempty"`
	// Plan is a tofu step's plan as `tofu plan` printed it, redacted (its end, at most
	// RunbookPlanMax bytes).
	Plan       string     `json:"plan,omitempty"`
	StartedAt  *time.Time `json:"started_at,omitzero"`
	FinishedAt *time.Time `json:"finished_at,omitzero"`
}

// RunbookOutcome is how a runbook ended on a machine (or a guest pass).
type RunbookOutcome string

const (
	// RunbookSucceeded: every step is satisfied, applied or not for this host.
	RunbookSucceeded RunbookOutcome = "succeeded"
	// RunbookFailed: a step failed (or the machine could not run the runbook at all:
	// refused, no passwordless sudo for a privileged step, a script that did not match its
	// digest); the steps after it did not run.
	RunbookFailed RunbookOutcome = "failed"
)

// RunbookResult is the payload of runbook.result.
type RunbookResult struct {
	ApplicationID string              `json:"application_id"`
	Outcome       RunbookOutcome      `json:"outcome"`
	Error         string              `json:"error,omitempty"`
	Steps         []RunbookStepReport `json:"steps,omitempty"`
	StartedAt     time.Time           `json:"started_at,omitzero"`
	FinishedAt    time.Time           `json:"finished_at,omitzero"`
}

// RunbookProve is the payload of runbook.prove: apply the runbook to a fresh disposable
// guest of Image (its OS, as the targets report theirs) twice, then destroy the guest.
type RunbookProve struct {
	ProofID  string `json:"proof_id"`
	ProofSID string `json:"proof_sid"`
	// Image is the guest's base: an OCI reference of the distribution's official image
	// ("docker.io/library/ubuntu:24.04").
	Image string `json:"image"`
	// Arch is the targets' architecture (the guest runs natively, never emulated).
	Arch    string          `json:"arch"`
	Digest  string          `json:"digest"`
	Steps   []RunbookStep   `json:"steps"`
	Scripts []RunbookScript `json:"scripts"`
}

// ProofState is where a proof is.
type ProofState string

const (
	ProofQueued  ProofState = "queued"
	ProofRunning ProofState = "running"
	// ProofPassed: the first pass succeeded and the second found every step satisfied.
	ProofPassed ProofState = "passed"
	// ProofFailed: a step failed on the guest, or a step was not satisfied on the second
	// pass (not idempotent, or its check does not see what apply made).
	ProofFailed ProofState = "failed"
	// ProofError: the guest could not be made or reached (an image pull failed); the
	// proof says nothing about the runbook.
	ProofError ProofState = "error"
	// ProofUnavailable: no machine can run a disposable guest (Podman, Docker, or WSL on
	// Windows), or the targets' OS is not known. Never a pass: a person decides.
	ProofUnavailable ProofState = "unavailable"
)

// Final reports whether s is a state a proof ends in.
func (s ProofState) Final() bool {
	switch s {
	case ProofPassed, ProofFailed, ProofError, ProofUnavailable:
		return true
	case ProofQueued, ProofRunning:
		return false
	}
	return false
}

// RunbookProof is the payload of runbook.proof.
type RunbookProof struct {
	ProofID string     `json:"proof_id"`
	State   ProofState `json:"state"`
	// Backend is the guest runtime that ran it (podman, docker, wsl).
	Backend string `json:"backend,omitempty"`
	Error   string `json:"error,omitempty"`
	// Refused: the machine did not take the proof (its directives or policy, now); the
	// hub places it again. State is error then.
	Refused bool `json:"refused,omitzero"`
	// First and Second are the two passes' steps.
	First      []RunbookStepReport `json:"first,omitempty"`
	Second     []RunbookStepReport `json:"second,omitempty"`
	StartedAt  time.Time           `json:"started_at,omitzero"`
	FinishedAt time.Time           `json:"finished_at,omitzero"`
}
