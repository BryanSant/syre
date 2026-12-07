/**
 * Runbooks (docs/design/runbooks.md): a repo's .syre/host.toml recorded at the reviewed
 * commits of its default branch (a revision, pinned by digest), proven twice on a
 * disposable guest of the targets' OS, and applied to an environment's machines by their
 * syred, each step checked, applied and checked again. Mirrors internal/runbook (Revision,
 * Proof, Application, ApplicationView, RunbookView, Card) and the protocol's step types.
 * Pushed to every client as fleet.update kind "runbook": {application} | {proof} | {revision}.
 */

import type { DeployTone } from '../deploy/deploy.models';

/** Where an application is (runbook.State). */
export type ApplicationState =
  | 'proving'
  | 'planning'
  | 'awaiting_approval'
  | 'queued'
  | 'applying'
  | 'succeeded'
  | 'failed'
  | 'canceled';

/** Where an application is on one machine (runbook.TargetState). */
export type TargetState = 'waiting' | 'queued' | 'applying' | 'planned' | 'succeeded' | 'failed' | 'canceled';

/** Where one step is (protocol.RunbookStepOutcome). */
export type StepOutcome = 'pending' | 'running' | 'satisfied' | 'applied' | 'failed' | 'skipped' | 'planned';

/** Where a proof on a disposable guest is (protocol.ProofState). */
export type ProofState = 'queued' | 'running' | 'passed' | 'failed' | 'error' | 'unavailable';

/** Why an application waits for a person (runbook.Reason). */
export type ApprovalReason = 'privileged' | 'environment' | 'unproven';

/** How a file of the runbook changed since the version last applied (runbook.Change). */
export type FileChangeKind = 'added' | 'changed' | 'removed' | 'unchanged';

/** What a step runs (protocol.RunbookStepKind). */
export type StepKind = 'script' | 'tofu';

/** A tofu step's module and settings (protocol.RunbookTofu, without the secret values). */
export interface RunbookTofu {
  dir: string;
  vars?: Record<string, string>;
  backend?: Record<string, string>;
  secret_set?: string;
}

/** One step of a runbook (protocol.RunbookStep). */
export interface RunbookStep {
  name: string;
  kind: StepKind;
  check?: string;
  apply?: string;
  privileged?: boolean;
  tofu?: RunbookTofu;
  timeout_ms: number;
  requires?: { os?: string; arch?: string; distro?: string; version?: string };
}

/** One step's state on a machine or a guest pass (protocol.RunbookStepReport). */
export interface StepReport {
  index: number;
  name: string;
  outcome: StepOutcome;
  note?: string;
  exit: number;
  duration_ms?: number;
  tail?: string;
  /** A tofu step's plan as `tofu plan` printed it (redacted). */
  plan?: string;
  started_at?: string;
  finished_at?: string;
}

/** A script a revision's steps name, pinned by digest (content left out of views). */
export interface RunbookScript {
  path: string;
  digest: string;
  size: number;
}

export interface Revision {
  id: string;
  project_id: string;
  repo_id: string;
  repo: string;
  sha: string;
  run_id: string;
  run_sid: string;
  digest: string;
  scripts: RunbookScript[];
  steps: RunbookStep[];
  privileged: boolean;
  /** Why the revision cannot be applied (a file that does not parse, a missing script). */
  problem?: string;
  created_at: string;
}

export interface Proof {
  id: string;
  sid: string;
  project_id: string;
  repo_id: string;
  revision_id: string;
  digest: string;
  image: string;
  arch: string;
  state: ProofState;
  machine_id?: string;
  backend?: string;
  error?: string;
  refusals?: number;
  first?: StepReport[];
  second?: StepReport[];
  created_at: string;
  started_at?: string;
  finished_at?: string;
}

/** An application on one machine, with its name. */
export interface TargetView {
  application_id: string;
  machine_id: string;
  machine: string;
  image: string;
  arch: string;
  state: TargetState;
  steps?: StepReport[];
  /** Its plan pass (each tofu step's plan in its report). */
  plan?: StepReport[];
  error?: string;
  started_at?: string;
  finished_at?: string;
}

export interface ApplicationView {
  id: string;
  sid: string;
  project_id: string;
  repo_id: string;
  revision_id: string;
  digest: string;
  environment_id: string;
  state: ApplicationState;
  reasons?: ApprovalReason[];
  /** A person, or "orchestrator". */
  requester: string;
  approver?: string;
  error?: string;
  created_at: string;
  approved_at?: string;
  started_at?: string;
  finished_at?: string;
  updated_at: string;
  project: string;
  repo: string;
  environment: string;
  production: boolean;
  sha: string;
  privileged: boolean;
  targets: TargetView[];
  proofs: Proof[];
}

/** One repo's runbook in a project (GET /api/projects/{id}/runbooks). */
export interface RunbookView {
  repo_id: string;
  repo: string;
  revision: Revision;
  proofs: Proof[];
  /** Each environment's latest application of it. */
  applications: ApplicationView[];
}

/** One file of the approval card: the runbook's own file or a script (a module file). */
export interface FileChange {
  path: string;
  change: FileChangeKind;
  digest?: string;
  privileged?: boolean;
  /** A changed or removed file's unified diff. */
  diff?: string;
  /** An added file's whole text (every file's on a first apply). */
  content?: string;
}

/** One target's plan pass, for a runbook with tofu steps. */
export interface TargetPlan {
  machine_id: string;
  machine: string;
  steps: StepReport[];
}

/** GET /api/runbook-applications/{id}/card. */
export interface RunbookCard {
  application: ApplicationView;
  reasons: ApprovalReason[];
  /** The revision last applied with success in the environment (absent: a first apply). */
  against?: Revision;
  files: FileChange[];
  unproven?: string;
  plans?: TargetPlan[];
}

/** The payload of a fleet.update of kind "runbook". */
export interface RunbookUpdate {
  application?: ApplicationView;
  proof?: Proof;
  revision?: Revision;
}

/** Applications that have not ended. */
export function applicationLive(state: ApplicationState): boolean {
  switch (state) {
    case 'proving':
    case 'planning':
    case 'awaiting_approval':
    case 'queued':
    case 'applying':
      return true;
    case 'succeeded':
    case 'failed':
    case 'canceled':
      return false;
  }
}

export function applicationStateLabel(state: ApplicationState): string {
  switch (state) {
    case 'proving':
      return 'Proving on a guest';
    case 'planning':
      return 'Planning on the targets';
    case 'awaiting_approval':
      return 'Awaiting approval';
    case 'queued':
      return 'Queued';
    case 'applying':
      return 'Applying';
    case 'succeeded':
      return 'Succeeded';
    case 'failed':
      return 'Failed';
    case 'canceled':
      return 'Canceled';
  }
}

export function applicationTone(state: ApplicationState): DeployTone {
  switch (state) {
    case 'succeeded':
      return 'ok';
    case 'failed':
      return 'bad';
    case 'awaiting_approval':
      return 'waiting';
    case 'proving':
    case 'planning':
    case 'queued':
    case 'applying':
      return 'active';
    case 'canceled':
      return 'muted';
  }
}

export function targetStateLabel(state: TargetState): string {
  switch (state) {
    case 'waiting':
      return 'waiting';
    case 'queued':
      return 'queued';
    case 'applying':
      return 'applying';
    case 'planned':
      return 'planned';
    case 'succeeded':
      return 'succeeded';
    case 'failed':
      return 'failed';
    case 'canceled':
      return 'canceled';
  }
}

export function targetTone(state: TargetState): DeployTone {
  switch (state) {
    case 'succeeded':
      return 'ok';
    case 'failed':
      return 'bad';
    case 'planned':
      return 'waiting';
    case 'queued':
    case 'applying':
      return 'active';
    case 'waiting':
    case 'canceled':
      return 'muted';
  }
}

/** A step's outcome in words: what it did to the machine. */
export function stepOutcomeLabel(outcome: StepOutcome): string {
  switch (outcome) {
    case 'pending':
      return 'pending';
    case 'running':
      return 'running';
    case 'satisfied':
      return 'satisfied';
    case 'applied':
      return 'applied';
    case 'failed':
      return 'failed';
    case 'skipped':
      return 'skipped';
    case 'planned':
      return 'would change';
  }
}

export function stepTone(outcome: StepOutcome): DeployTone {
  switch (outcome) {
    case 'satisfied':
    case 'applied':
      return 'ok';
    case 'failed':
      return 'bad';
    case 'planned':
      return 'waiting';
    case 'running':
      return 'active';
    case 'pending':
    case 'skipped':
      return 'muted';
  }
}

/** A glyph beside a step's outcome, so it never rests on color alone. */
export function stepGlyph(outcome: StepOutcome): string {
  switch (outcome) {
    case 'satisfied':
      return '=';
    case 'applied':
      return '✓';
    case 'failed':
      return '✕';
    case 'skipped':
      return '–';
    case 'planned':
      return '~';
    case 'running':
      return '●';
    case 'pending':
      return '…';
  }
}

export function proofStateLabel(state: ProofState): string {
  switch (state) {
    case 'queued':
      return 'queued';
    case 'running':
      return 'running';
    case 'passed':
      return 'passed';
    case 'failed':
      return 'failed';
    case 'error':
      return 'error';
    case 'unavailable':
      return 'unavailable: not proven';
  }
}

export function proofTone(state: ProofState): DeployTone {
  switch (state) {
    case 'passed':
      return 'ok';
    case 'failed':
      return 'bad';
    case 'unavailable':
    case 'error':
      return 'waiting';
    case 'queued':
    case 'running':
      return 'active';
  }
}

/** Why an application waits for a person, in words. */
export function reasonText(reason: ApprovalReason, environment: string): string {
  switch (reason) {
    case 'privileged':
      return `It runs steps as root, and ${environment} has not approved this exact runbook before.`;
    case 'environment':
      return `${environment} asks a person to approve every new runbook.`;
    case 'unproven':
      return 'It was not proven on a disposable guest of the targets’ OS.';
  }
}

/** What a step runs, in one line: "tofu infra/dns" or the check and the script. */
export function stepSummary(step: RunbookStep): string {
  switch (step.kind) {
    case 'tofu':
      return `tofu ${step.tofu?.dir ?? ''}`.trim();
    case 'script':
      return [step.check ? `check: ${step.check}` : '', step.apply ? `apply: ${step.apply}` : ''].filter(Boolean).join(' · ');
  }
}

/** The scope a person grants by approving: this environment may run this exact digest again with no approval. */
export function grantScopeText(app: Pick<ApplicationView, 'environment' | 'repo' | 'digest'>): string {
  return `Approving lets ${app.environment} run ${app.repo}'s runbook at digest ${shortRunbookDigest(app.digest)} again with no new approval. Any change to the runbook or its scripts needs a new approval.`;
}

/** "sha256:1a2b3c4d5e6f". */
export function shortRunbookDigest(digest: string): string {
  const colon = digest.indexOf(':');
  return colon < 0 ? digest.slice(0, 12) : digest.slice(0, colon + 13);
}

/** A unified diff's line and what it is. */
export type DiffLineKind = 'header' | 'hunk' | 'add' | 'del' | 'context';

export interface DiffLine {
  kind: DiffLineKind;
  text: string;
}

/** Splits a unified diff (runbook.UnifiedDiff) into lines a view colors. */
export function parseUnifiedDiff(diff: string): DiffLine[] {
  const out: DiffLine[] = [];
  const lines = diff.replace(/\r\n/g, '\n').split('\n');
  if (lines.length && lines[lines.length - 1] === '') lines.pop();
  for (const text of lines) {
    let kind: DiffLineKind = 'context';
    if (text.startsWith('+++') || text.startsWith('---')) kind = 'header';
    else if (text.startsWith('@@')) kind = 'hunk';
    else if (text.startsWith('+')) kind = 'add';
    else if (text.startsWith('-')) kind = 'del';
    out.push({ kind, text });
  }
  return out;
}

/** How many lines a diff adds and removes. */
export function diffStat(lines: readonly DiffLine[]): { added: number; removed: number } {
  let added = 0;
  let removed = 0;
  for (const l of lines) {
    if (l.kind === 'add') added++;
    else if (l.kind === 'del') removed++;
  }
  return { added, removed };
}

/** What a line of `tofu plan` output does to infrastructure. */
export type PlanLineKind = 'create' | 'update' | 'destroy' | 'replace' | 'plain';

/** Reads a line of a tofu plan: "+ resource", "~ resource", "- resource", "-/+ resource". */
export function planLineKind(line: string): PlanLineKind {
  const t = line.trimStart();
  if (t.startsWith('-/+') || t.startsWith('+/-')) return 'replace';
  if (t.startsWith('+')) return 'create';
  if (t.startsWith('~')) return 'update';
  if (t.startsWith('-')) return 'destroy';
  return 'plain';
}

/** A machine's steps that would change it in a plan pass. */
export function plannedChanges(steps: readonly StepReport[]): number {
  return steps.filter((s) => s.outcome === 'planned').length;
}

/** The proofs that were not possible: a person decides with nothing having run the runbook. */
export function unavailableProofs(proofs: readonly Proof[]): Proof[] {
  return proofs.filter((p) => p.state === 'unavailable');
}

/** The guest image, short: "ubuntu:24.04". */
export function imageLabel(image: string): string {
  if (!image) return 'unknown OS';
  return image.replace(/^docker\.io\/library\//, '');
}
