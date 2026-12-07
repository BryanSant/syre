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
  targets: TargetMachine[];
  secret_sets: SecretSet[];
  current_release_id?: string;
  current_release_sid?: string;
  last_deploy?: Deploy;
  created_at: string;
  updated_at: string;
  /** Set on a fleet.update for an environment that was deleted. */
  deleted?: boolean;
}

export interface ReleaseRepo {
  repo_id: string;
  repo: string;
  sha: string;
  run_id: string;
  run_sid: string;
}

export interface Release {
  id: string;
  sid: string;
  project_id: string;
  repos: ReleaseRepo[];
  services: { name: string; kind: ServiceKind; repo: string; sha: string; artifact: { name: string; digest: string; size: number } }[];
  created_at: string;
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

export interface DeployTarget {
  deploy_id: string;
  machine_id: string;
  machine: string;
  state: DeployState;
  health?: HealthVerdict;
  rolled_back?: boolean;
  note?: string;
  error?: string;
  log_tail?: string;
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

/** A commit's short form. */
export function shortSha(sha: string | undefined): string {
  return (sha ?? '').slice(0, 12);
}

/** An artifact digest's short form: `sha256:1a2b3c4d5e6f`. */
export function shortDigest(digest: string | undefined): string {
  const d = digest ?? '';
  const colon = d.indexOf(':');
  return colon < 0 ? d.slice(0, 12) : d.slice(0, colon + 1) + d.slice(colon + 1, colon + 13);
}

/** How a deploy's state reads at a glance: ended well, ended badly, waits for a person, under way, or dropped. */
export type DeployTone = 'ok' | 'bad' | 'waiting' | 'active' | 'muted';

export function deployTone(state: DeployState): DeployTone {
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
