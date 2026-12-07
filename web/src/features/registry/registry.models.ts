/**
 * The OCI registry's REST shapes (internal/registry/registryapi; docs/design/registry.md).
 * The registry itself speaks the OCI Distribution API at /v2/ on the hub; these are the
 * web app's view of a project's repositories.
 */

/** A tag and the manifest it names. */
export interface RegistryTag {
  name: string;
  digest: string;
  media_type: string;
  /** The manifest's size and everything it names (an index: its images too). */
  size: number;
  updated_at: string;
}

/** A repository: "<project key>/<path>". */
export interface RegistryRepository {
  id: string;
  project_id: string;
  /** Its full name, what `docker pull <hub>/<name>` takes. */
  name: string;
  path: string;
  tags: RegistryTag[];
  updated_at: string;
}

/** GET /api/projects/{id}/registry. */
export interface RegistryProject {
  project_id: string;
  /** How the project is named in repository names (a slug of its name, or its sid). */
  key: string;
  repositories: RegistryRepository[];
}

/** The registry's size (Settings → Storage). */
export interface RegistryCounts {
  repositories: number;
  tags: number;
  manifests: number;
  blobs: number;
  bytes: number;
}

/** The blob collector's last run (Settings → Storage). */
export interface BlobCollection {
  at: string;
  marked: number;
  swept: number;
  freed_bytes: number;
  duration_ms: number;
  error?: string;
}

/** An external registry's kind (registry.CredentialKind): how the hub signs in to it. */
export type RegistryKind = 'ghcr' | 'dockerhub' | 'ecr' | 'gar';

export const REGISTRY_KINDS: readonly RegistryKind[] = ['ghcr', 'dockerhub', 'ecr', 'gar'];

/** An external registry with its credential's public parts (registry.ExternalRegistry): never a secret. */
export interface ExternalRegistry {
  host: string;
  kind: RegistryKind;
  username?: string;
  access_key_id?: string;
  region?: string;
  client_email?: string;
  from_environment?: boolean;
  /** A token, secret key or JSON key is stored (sealed). */
  has_secret: boolean;
  last_error?: string;
  last_used_at?: string;
  created_at: string;
  updated_at: string;
}

/** PUT /api/registries/{host}/credential (registry.CredentialInput): secrets go in, never out. */
export interface CredentialInput {
  kind?: RegistryKind;
  username?: string;
  token?: string;
  access_key_id?: string;
  secret_access_key?: string;
  session_token?: string;
  region?: string;
  service_account_json?: string;
  from_environment?: boolean;
}

/** Where a project's pipeline image is pushed after every passed run on the default branch. */
export interface PushTarget {
  id: string;
  project_id: string;
  image: string;
  /** "ghcr.io/acme/api": host and repository, no tag. */
  repository: string;
  created_by?: string;
  created_at: string;
}

/** Where a push is (registry.PushState). */
export type PushState = 'queued' | 'pushing' | 'pushed' | 'failed';

export interface ImagePush {
  id: string;
  target_id: string;
  project_id: string;
  run_id: string;
  run_sid?: string;
  image: string;
  commit: string;
  digest: string;
  media_type: string;
  size: number;
  destination: string;
  state: PushState;
  attempts: number;
  next_at: string;
  error?: string;
  created_at: string;
  updated_at: string;
  finished_at?: string;
}

export function registryKindLabel(kind: RegistryKind): string {
  switch (kind) {
    case 'ghcr':
      return 'GitHub Container Registry';
    case 'dockerhub':
      return 'Docker Hub';
    case 'ecr':
      return 'AWS ECR';
    case 'gar':
      return 'Google Artifact Registry';
  }
}

/** The kind a registry's host names (registry.KindOfHost), or undefined when the host does not say. */
export function kindOfHost(host: string): RegistryKind | undefined {
  const h = host.trim().toLowerCase();
  if (h === 'ghcr.io') return 'ghcr';
  if (h === 'docker.io' || h === 'index.docker.io' || h === 'registry-1.docker.io') return 'dockerhub';
  if (/\.dkr\.ecr\.[a-z0-9-]+\.amazonaws\.com$/.test(h)) return 'ecr';
  if (h.endsWith('-docker.pkg.dev') || h === 'gcr.io' || h.endsWith('.gcr.io')) return 'gar';
  return undefined;
}

export function pushStateTone(state: PushState): 'ok' | 'bad' | 'active' | 'waiting' {
  switch (state) {
    case 'pushed':
      return 'ok';
    case 'failed':
      return 'bad';
    case 'pushing':
      return 'active';
    case 'queued':
      return 'waiting';
  }
}

/** The credential form a person fills in; secret fields start empty and are never filled back. */
export interface CredentialForm {
  host: string;
  kind: RegistryKind;
  username: string;
  token: string;
  accessKeyId: string;
  secretAccessKey: string;
  sessionToken: string;
  region: string;
  serviceAccountJson: string;
  fromEnvironment: boolean;
}

export function emptyCredentialForm(kind: RegistryKind = 'ghcr', host = ''): CredentialForm {
  return {
    host: host || (kind === 'ghcr' ? 'ghcr.io' : kind === 'dockerhub' ? 'docker.io' : ''),
    kind,
    username: '',
    token: '',
    accessKeyId: '',
    secretAccessKey: '',
    sessionToken: '',
    region: '',
    serviceAccountJson: '',
    fromEnvironment: false,
  };
}

/** A registry's form to replace its credential: the public parts filled in, never a secret. */
export function credentialFormOf(r: ExternalRegistry): CredentialForm {
  return {
    ...emptyCredentialForm(r.kind, r.host),
    username: r.username ?? '',
    accessKeyId: r.access_key_id ?? '',
    region: r.region ?? '',
    fromEnvironment: !!r.from_environment,
  };
}

/** Why a credential cannot be saved (empty: it can). */
export function validateCredential(f: CredentialForm, existing?: ExternalRegistry): Partial<Record<keyof CredentialForm, string>> {
  const e: Partial<Record<keyof CredentialForm, string>> = {};
  const host = f.host.trim();
  if (!host || /[\s/]/.test(host.replace(/^https?:\/\//, ''))) e.host = 'A registry host, like ghcr.io.';
  const keep = !!existing?.has_secret;
  switch (f.kind) {
    case 'ghcr':
      break;
    case 'dockerhub':
      if (!f.username.trim()) e.username = 'Your Docker Hub user name.';
      if (!f.token && !keep) e.token = 'An access token.';
      break;
    case 'ecr':
      if (!f.region.trim() && !/\.dkr\.ecr\.[a-z0-9-]+\.amazonaws\.com$/i.test(host)) {
        e.region = 'The region (the host does not say it).';
      }
      if (!f.fromEnvironment) {
        if (!f.accessKeyId.trim()) e.accessKeyId = 'The access key id (or read it from the hub’s environment).';
        if (!f.secretAccessKey && !keep) e.secretAccessKey = 'The secret access key.';
      }
      break;
    case 'gar':
      if (!f.fromEnvironment && !f.serviceAccountJson.trim() && !keep) {
        e.serviceAccountJson = 'A service account’s JSON key (or read it from the hub’s environment).';
      } else if (f.serviceAccountJson.trim()) {
        try {
          const v = JSON.parse(f.serviceAccountJson) as { client_email?: unknown };
          if (!v || typeof v.client_email !== 'string') e.serviceAccountJson = 'Not a service account key (no client_email).';
        } catch {
          e.serviceAccountJson = 'Not JSON.';
        }
      }
      break;
  }
  return e;
}

/** The input a form sends: the kind's fields only; a secret only when typed. */
export function credentialInputOf(f: CredentialForm): CredentialInput {
  const input: CredentialInput = { kind: f.kind };
  switch (f.kind) {
    case 'ghcr':
      if (f.username.trim()) input.username = f.username.trim();
      if (f.token) input.token = f.token;
      break;
    case 'dockerhub':
      input.username = f.username.trim();
      if (f.token) input.token = f.token;
      break;
    case 'ecr':
      if (f.region.trim()) input.region = f.region.trim();
      if (f.fromEnvironment) input.from_environment = true;
      else {
        input.access_key_id = f.accessKeyId.trim();
        if (f.secretAccessKey) input.secret_access_key = f.secretAccessKey;
        if (f.sessionToken) input.session_token = f.sessionToken;
      }
      break;
    case 'gar':
      if (f.fromEnvironment) input.from_environment = true;
      else if (f.serviceAccountJson.trim()) input.service_account_json = f.serviceAccountJson.trim();
      break;
  }
  return input;
}

/** The host:port images are named with: the hub's own address in the browser. */
export function registryHost(loc: { host: string } = window.location): string {
  return loc.host;
}

/** The command that pulls a tag. */
export function pullCommand(host: string, repo: RegistryRepository, tag: RegistryTag): string {
  return `docker pull ${host}/${repo.name}:${tag.name}`;
}

/** The first 12 hex characters of a digest, after "sha256:". */
export function shortDigest(digest: string): string {
  return digest.replace(/^sha256:/, '').slice(0, 12);
}
