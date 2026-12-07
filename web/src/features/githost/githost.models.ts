/**
 * The git host's REST shapes (internal/githost/githostapi; docs/design/githost.md): git
 * over SSH (the server and people's keys). A hosted repo's mirror is on the Repo
 * (RepoMirror in core/models).
 */

/** GET /api/git/ssh: the hub's SSH server; off until [git] ssh_listen is set. */
export interface GitSsh {
  enabled: boolean;
  listen?: string;
  port?: number;
  /** The server's public host key ("ssh-ed25519 AAAA…"). */
  host_key?: string;
  /** Its SHA256 fingerprint, which ssh asks a person to accept the first time. */
  fingerprint?: string;
}

/** A person's public key for git over SSH (Settings → Devices). */
export interface SshKey {
  id: string;
  name: string;
  /** "<type> <base64>", without a comment. */
  public_key: string;
  fingerprint: string;
  added_by?: string;
  created_at: string;
  last_used_at?: string;
}
