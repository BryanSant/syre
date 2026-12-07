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
