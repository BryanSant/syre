import { shortDigest, shortSha } from '../../shared/digest';
import type { Tone } from '../../shared/tone';
/**
 * Deploys (docs/design/factory.md, "Deploys"): a project's environments with their target
 * machines and secret sets, the releases built from its repos' passing pipeline runs, and
 * the deploys that apply a release to an environment. Mirrors internal/deploy
 * (Environment, EnvironmentView, SecretSet, Release, Deploy, DeployView). Pushed to every
 * client as fleet.update kinds "deploy", "environment" and "release".
 */

export type EnvironmentKind = 'staging' | 'production';

export type DeployState =
  | 'awaiting_approval'
  | 'queued'
  | 'applying'
  | 'health_check'
  | 'succeeded'
  | 'failed'
  | 'rolled_back'
  | 'canceled';

/** A deploy's health gate verdict ("" or absent when the gate was not reached; HealthVerdict in Go). */
export type HealthVerdict = 'passed' | 'failed' | 'none';

/** A deploy file's service kind (ServiceKind in Go): a systemd unit, a compose project, an image, static files. */
export type ServiceKind = 'binary' | 'compose' | 'image' | 'static';

/** What asked for a deploy: a new release, a promotion from the previous environment, a rollback. */
export type DeployTrigger = 'release' | 'promote' | 'rollback';

/** How an environment's deploys reach where it runs (deploy.Deployer): each target's syred, or a manifests repo. */
export type Deployer = 'syred' | 'gitops';

/** How a gitops edit writes an image's digest (gitops.Kind). */
export type GitOpsRule = 'kustomize' | 'yaml';

/** One image service's digest written into one file of the manifests repo (deploy.GitOpsEdit). */
export interface GitOpsEdit {
  rule: GitOpsRule;
  service: string;
  /** Relative to the environment's path (kustomize: kustomization.yaml by default). */
  file?: string;
  /** The yaml rule's key path. */
  key?: string;
  /** The kustomize rule's images: entry (default: the repository). */
  name?: string;
  repository?: string;
}

/** The Argo CD application a gitops environment's commits feed (deploy.ArgoCD). */
export interface ArgoCD {
  url: string;
  application: string;
  /** The environment's secret set holding ARGOCD_AUTH_TOKEN. */
  secret_set: string;
  timeout_ms?: number;
}

/** The key of the secret set that holds Argo CD's API token. */
export const ARGO_TOKEN_KEY = 'ARGOCD_AUTH_TOKEN';

/** A gitops environment's manifests repo (deploy.GitOps): a repo of the project, or a URL. */
export interface GitOps {
  repo_id?: string;
  /** The repo's name (on input, the repo by id, sid or name). */
  repo?: string;
  url?: string;
  branch: string;
  path?: string;
  edits: GitOpsEdit[];
  argocd?: ArgoCD;
}

/** Argo CD's sync status of an application (gitops.Sync). */
export type ArgoSync = 'Synced' | 'OutOfSync' | 'Unknown';

/** Argo CD's health status of an application (gitops.Health). */
export type ArgoHealth = 'Healthy' | 'Progressing' | 'Degraded' | 'Suspended' | 'Missing' | 'Unknown';

export interface ArgoStatus {
  sync: ArgoSync;
  revision?: string;
  health: ArgoHealth;
  message?: string;
}

/** What a gitops deploy did in its manifests repo (deploy.GitOpsApply). */
export interface GitOpsApply {
  commit?: string;
  unchanged?: boolean;
  files?: string[];
  pushed_at?: string;
  attempts?: number;
  next_at?: string;
  error?: string;
  argo?: ArgoStatus;
  checked_at?: string;
  rollback_commit?: string;
}

/** A commit's external CI as the release gate records it (deploy.ExternalState; '' when the gate is off). */
export type ExternalState = '' | 'none' | 'pending' | 'passed' | 'failed' | 'unknown';

export interface ExternalCheck {
  state: ExternalState;
  summary?: string;
  url?: string;
  digest?: string;
}

/** Whether a repo's releases wait for its external CI (deploy.ReleaseGate). */
export interface ReleaseGate {
  project_id: string;
  repo_id: string;
  repo?: string;
  external_checks: boolean;
  updated_by?: string;
  updated_at: string;
}

/** A repo's newest default-branch commit the release gate looks at (deploy.Head). */
export interface Head {
  project_id: string;
  repo_id: string;
  repo: string;
  run_id: string;
  run_sid: string;
  sha: string;
  passed: boolean;
  problem?: string;
  external?: ExternalCheck;
  finished_at: string;
}

/** A forge's combined state of a commit's checks (forge.ChecksState). */
export type ChecksState = 'none' | 'pending' | 'passed' | 'failed';

export interface ForgeCheck {
  name: string;
  state: ChecksState;
  url?: string;
}

/** GET /api/projects/{id}/repos/{repo}/commits/{sha}/checks. */
export interface CommitStatus {
  sha: string;
  state: ChecksState;
  checks?: ForgeCheck[];
  failure?: { job: string; url?: string; digest: unknown };
  /** The failed job's log digest as text. */
  digest_text?: string;
}

/** A secret set: its name and keys. Its values are write-only and never come back. */
export interface SecretSet {
  id: string;
  environment_id: string;
  name: string;
  keys: string[];
  updated_at: string;
}

/** A target machine with its name and role. */
export interface TargetMachine {
  id: string;
  name: string;
  role?: string;
  allows_deploy: boolean;
}

export interface Deploy {
  id: string;
  sid: string;
  project_id: string;
  release_id: string;
  environment_id: string;
  state: DeployState;
  trigger: DeployTrigger;
  /** A person, "syre" (by itself) or "orchestrator". */
  requester: string;
  approver?: string;
  previous_release_id?: string;
  error?: string;
  created_at: string;
  approved_at?: string;
  started_at?: string;
  finished_at?: string;
  updated_at: string;
  /** Its machines, when the hub read it with them (none for a gitops environment's deploy). */
  targets?: DeployTargetState[];
  /** What a gitops environment's deploy did in its manifests repo. */
  gitops?: GitOpsApply;
}

/** An environment as the hub shows it (GET /api/projects/{id}/environments). */
export interface Environment {
  id: string;
  sid: string;
  project_id: string;
  name: string;
  kind: EnvironmentKind;
  requires_approval: boolean;
  position: number;
  deployer: Deployer;
  gitops?: GitOps;
  targets: TargetMachine[];
  secret_sets: SecretSet[];
  current_release_id?: string;
  current_release_sid?: string;
  last_deploy?: Deploy;
  created_at: string;
  updated_at: string;
}

/** The fleet.update the hub sends for an environment that was deleted. */
export interface EnvironmentDeleted {
  id: string;
  project_id: string;
  deleted: true;
}

export interface ReleaseRepo {
  repo_id: string;
  repo: string;
  sha: string;
  run_id: string;
  run_sid: string;
  /** The commit's external CI when the repo's release gate waits for it ('' or absent: off). */
  external?: ExternalState;
}

export interface Release {
  id: string;
  sid: string;
  project_id: string;
  repos: ReleaseRepo[];
  services: ReleaseService[];
  created_at: string;
}

/** A file a binary service runs, by digest in the hub's blob store (DeployArtifact in Go). */
export interface DeployArtifact {
  name: string;
  digest: string;
  size: number;
}

/** A container image a compose or image service runs, pinned by digest (DeployImage in Go, the fields the browser reads). */
export interface DeployImage {
  service: string;
  name: string;
  /** The name the target loads it under; reference is where it is kept. */
  ref: string;
  reference?: string;
  digest: string;
  /** Its root manifest's media type and size; blobs are every other digest it reaches. */
  media_type: string;
  size: number;
  blobs?: string[];
  platform?: string;
  external?: boolean;
}

/** A service of a release as its deploy file pinned it (DeployService in Go, without secrets). */
export interface ReleaseService {
  name: string;
  kind: ServiceKind;
  repo: string;
  sha: string;
  /** A binary service's artifact (absent for compose, image and static services). */
  artifact?: DeployArtifact;
  /** A compose service's pinned images, or an image service's one image. */
  images?: DeployImage[];
}

/** What a release service runs, each as a short label and its full digest: a binary's artifact, or its images. */
export function releaseServicePins(s: ReleaseService): { label: string; digest: string }[] {
  if (s.artifact) return [{ label: `${s.artifact.name} ${shortDigest(s.artifact.digest)}`, digest: s.artifact.digest }];
  return (s.images ?? []).map((img) => ({ label: `${img.name} ${shortDigest(img.digest)}`, digest: img.digest }));
}

/** A repo of a release: the commit range since what the environment runs. */
export interface RepoChange {
  repo_id: string;
  repo: string;
  /** The commit the environment runs (absent: the repo is new to it). */
  from?: string;
  to: string;
  run_id: string;
  run_sid: string;
}

export type ServiceChangeKind = 'added' | 'changed' | 'removed' | 'unchanged';

export interface ServiceChange {
  name: string;
  repo?: string;
  change: ServiceChangeKind;
  from?: string;
  to?: string;
}

/** A deploy on one machine (Target in Go). */
export interface DeployTargetState {
  deploy_id: string;
  machine_id: string;
  state: DeployState;
  health?: HealthVerdict;
  rolled_back?: boolean;
  /** The hub asked the machine to return to its previous release and waits for its answer. */
  rollback?: boolean;
  note?: string;
  error?: string;
  log_tail?: string;
  started_at?: string;
  finished_at?: string;
}

/** A deploy target with its machine's name (TargetView in Go). */
export interface DeployTarget extends DeployTargetState {
  machine: string;
}

/** A deploy with what approving it needs (GET /api/deploys). */
export interface DeployView extends Deploy {
  project: string;
  environment: string;
  environment_kind: EnvironmentKind;
  release_sid: string;
  from_release_sid?: string;
  commits: RepoChange[];
  services: ServiceChange[];
  targets: DeployTarget[];
}

/** A deploy's state in words. */
export function deployStateLabel(state: DeployState): string {
  switch (state) {
    case 'awaiting_approval':
      return 'Awaiting approval';
    case 'health_check':
      return 'Checking health';
    case 'rolled_back':
      return 'Rolled back';
    default:
      return state.charAt(0).toUpperCase() + state.slice(1);
  }
}

export function deployTone(state: DeployState): Tone {
  switch (state) {
    case 'succeeded':
      return 'ok';
    case 'failed':
    case 'rolled_back':
      return 'bad';
    case 'awaiting_approval':
      return 'waiting';
    case 'queued':
    case 'applying':
    case 'health_check':
      return 'active';
    case 'canceled':
      return 'muted';
  }
}

/** What asked for a deploy, in words. */
export function deployTriggerLabel(trigger: DeployTrigger): string {
  switch (trigger) {
    case 'release':
      return 'new release';
    case 'promote':
      return 'promotion';
    case 'rollback':
      return 'rollback';
  }
}

/** "a1b2c3d4e5f6..0f9e8d7c6b5a", or the one commit when the repo is new. */
export function commitRange(c: RepoChange): string {
  if (!c.from) return shortSha(c.to);
  if (c.from === c.to) return `${shortSha(c.to)} (unchanged)`;
  return `${shortSha(c.from)}..${shortSha(c.to)}`;
}

/** The services a deploy changes (added, changed or removed). */
export function changedServices(v: DeployView): ServiceChange[] {
  return v.services.filter((s) => s.change !== 'unchanged');
}

/** Why a machine cannot be a production target (decision 12), or '' when it can. */
export function productionTargetRefusal(role: string | undefined): string {
  return role === 'serving'
    ? ''
    : 'A production environment takes only serving machines: a machine that runs agent sessions or pipeline runs must not run production.';
}

/** An environment variable's name, as a secret's key must be. */
export const SECRET_KEY_RE = /^[A-Za-z_][A-Za-z0-9_]{0,127}$/;

/** "gitops → manifests@main /apps/api" (or the URL's repo): how a gitops environment reads at a glance. */
export function gitopsSummary(g: GitOps | undefined): string {
  if (!g) return 'gitops (not set up)';
  const where = g.repo || (g.url ? g.url.replace(/^https?:\/\//, '').replace(/\.git$/, '') : '?');
  return `gitops → ${where}@${g.branch}${g.path ? ` /${g.path.replace(/^\/+/, '')}` : ''}`;
}

export type GitOpsField = 'source' | 'branch' | 'edits' | 'argocd';

/** Why a gitops configuration cannot be saved, field by field (empty: it can). */
export function gitopsErrors(g: GitOps): Partial<Record<GitOpsField, string>> {
  const out: Partial<Record<GitOpsField, string>> = {};
  const repo = (g.repo ?? '').trim();
  const url = (g.url ?? '').trim();
  if (!!repo === !!url) out.source = 'Pick a repo of the project or give a git URL (one of them).';
  else if (url && !/^https?:\/\/[^/\s]+\/\S+$/.test(url)) out.source = 'The URL is an http(s) git URL.';
  if (!g.branch.trim()) out.branch = 'Name the branch Argo CD or Flux follows.';
  if (g.edits.length === 0) out.edits = 'Add at least one edit: which image service goes into which file.';
  for (const e of g.edits) {
    if (!e.service.trim()) {
      out.edits = 'Every edit names the image service whose digest it writes.';
      break;
    }
    if (e.rule === 'yaml' && (!(e.file ?? '').trim() || !(e.key ?? '').trim())) {
      out.edits = 'A yaml edit names its file and the key path it sets.';
      break;
    }
  }
  if (g.argocd) {
    const a = g.argocd;
    if (!/^https?:\/\/\S+$/.test(a.url.trim()) || !a.application.trim() || !a.secret_set.trim()) {
      out.argocd = `Argo CD needs its URL, the application, and the secret set that holds ${ARGO_TOKEN_KEY}.`;
    }
  }
  return out;
}

/** A gitops configuration as the hub takes it: trimmed, empty optionals left out. */
export function gitopsInput(g: GitOps): GitOps {
  const trim = (s: string | undefined) => (s ?? '').trim();
  const out: GitOps = {
    branch: trim(g.branch),
    edits: g.edits.map((e) => {
      const edit: GitOpsEdit = { rule: e.rule, service: trim(e.service) };
      if (trim(e.file)) edit.file = trim(e.file);
      if (e.rule === 'yaml' && trim(e.key)) edit.key = trim(e.key);
      if (e.rule === 'kustomize' && trim(e.name)) edit.name = trim(e.name);
      if (trim(e.repository)) edit.repository = trim(e.repository);
      return edit;
    }),
  };
  if (trim(g.repo)) out.repo = trim(g.repo);
  else out.url = trim(g.url);
  if (trim(g.path)) out.path = trim(g.path);
  if (g.argocd) {
    out.argocd = { url: trim(g.argocd.url), application: trim(g.argocd.application), secret_set: trim(g.argocd.secret_set) };
    if (g.argocd.timeout_ms) out.argocd.timeout_ms = g.argocd.timeout_ms;
  }
  return out;
}

export function argoSyncTone(sync: ArgoSync): Tone {
  switch (sync) {
    case 'Synced':
      return 'ok';
    case 'OutOfSync':
      return 'waiting';
    case 'Unknown':
      return 'muted';
  }
}

export function argoHealthTone(health: ArgoHealth): Tone {
  switch (health) {
    case 'Healthy':
      return 'ok';
    case 'Degraded':
    case 'Missing':
      return 'bad';
    case 'Progressing':
      return 'active';
    case 'Suspended':
      return 'waiting';
    case 'Unknown':
      return 'muted';
  }
}

/** A release gate's external CI in words ('' when the gate is off). */
export function externalStateLabel(state: ExternalState | undefined): string {
  const s: ExternalState = state ?? '';
  switch (s) {
    case '':
      return '';
    case 'none':
      return 'external CI: none reported yet';
    case 'pending':
      return 'external CI running';
    case 'passed':
      return 'external CI passed';
    case 'failed':
      return 'external CI failed';
    case 'unknown':
      return 'external CI unknown';
  }
}

export function externalStateTone(state: ExternalState | undefined): Tone {
  const s: ExternalState = state ?? '';
  switch (s) {
    case 'passed':
      return 'ok';
    case 'failed':
      return 'bad';
    case 'none':
    case 'unknown':
      return 'waiting';
    case 'pending':
      return 'active';
    case '':
      return 'muted';
  }
}

export function checksStateTone(state: ChecksState): Tone {
  switch (state) {
    case 'passed':
      return 'ok';
    case 'failed':
      return 'bad';
    case 'pending':
      return 'active';
    case 'none':
      return 'muted';
  }
}

export function checksStateLabel(state: ChecksState): string {
  switch (state) {
    case 'passed':
      return 'passed';
    case 'failed':
      return 'failed';
    case 'pending':
      return 'running';
    case 'none':
      return 'no external CI';
  }
}

/**
 * A commit's page on the forge a git remote names (GitHub, GitLab, Forgejo, Bitbucket), or
 * undefined when the remote is not an http(s) or scp-style URL of one (a repo Syre hosts has
 * no web page).
 */
export function commitUrl(remote: string | undefined, sha: string): string | undefined {
  const r = (remote ?? '').trim().replace(/\.git$/, '').replace(/\/+$/, '');
  if (!/^[0-9a-f]{7,64}$/i.test(sha)) return undefined;
  let web = r;
  const scp = /^[\w.-]+@([\w.-]+):(.+)$/.exec(r);
  if (scp) web = `https://${scp[1]}/${scp[2]}`;
  if (!/^https?:\/\/[^/]+\/.+/.test(web)) return undefined;
  const host = new URL(web).host.toLowerCase();
  if (host.includes('gitlab')) return `${web}/-/commit/${sha}`;
  if (host.includes('bitbucket')) return `${web}/commits/${sha}`;
  return `${web}/commit/${sha}`;
}
