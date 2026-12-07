import type { ApiClientService } from '../../core/services/api-client.service';
import type {
  ChatSnapshots,
  ForkResult,
  RevertResult,
  SnapshotDiff,
  SnapshotFile,
  SnapshotRange,
  SnapshotRepoSettings,
} from './snapshot.models';

/** The query string of a snapshot range (empty values left out). */
export function rangeQuery(r: SnapshotRange, extra: Record<string, string | undefined> = {}): string {
  const q = new URLSearchParams();
  q.set('scope', r.scope);
  if (r.repo) q.set('repo', r.repo);
  if (r.from_seq) q.set('from_seq', String(r.from_seq));
  if (r.to_seq) q.set('to_seq', String(r.to_seq));
  if (r.from) q.set('from', r.from);
  if (r.to) q.set('to', r.to);
  for (const [k, v] of Object.entries(extra)) if (v) q.set(k, v);
  return q.toString();
}

/**
 * The snapshot domain's REST API (internal/snapshot/snapshothttp): a chat's turn
 * snapshots, diffs and files from the hub's shadow repos, fork and revert.
 */
export class SnapshotApiService {
  constructor(private readonly api: ApiClientService) {}

  list(chat: string): Promise<ChatSnapshots> {
    return this.api.request(`/api/chats/${encodeURIComponent(chat)}/snapshots`);
  }

  diff(chat: string, range: SnapshotRange): Promise<SnapshotDiff> {
    return this.api.request(`/api/chats/${encodeURIComponent(chat)}/snapshots/diff?${rangeQuery(range)}`);
  }

  file(chat: string, range: SnapshotRange, path: string, oldPath?: string): Promise<SnapshotFile> {
    return this.api.request(
      `/api/chats/${encodeURIComponent(chat)}/snapshots/file?${rangeQuery(range, { path, old_path: oldPath })}`,
    );
  }

  /** Forks the chat from the end of turn seq onto machine (id, sid or name; '' its own). */
  fork(chat: string, seq: number, machine: string): Promise<ForkResult> {
    return this.api.request(`/api/chats/${encodeURIComponent(chat)}/snapshots/fork`, {
      method: 'POST',
      body: JSON.stringify({ seq, machine }),
    });
  }

  revert(chat: string, seq: number): Promise<RevertResult> {
    return this.api.request(`/api/chats/${encodeURIComponent(chat)}/snapshots/revert`, {
      method: 'POST',
      body: JSON.stringify({ seq }),
    });
  }

  repoSettings(repo: string): Promise<SnapshotRepoSettings> {
    return this.api.request(`/api/snapshots/repos/${encodeURIComponent(repo)}/settings`);
  }

  setRepoSettings(repo: string, direct: boolean): Promise<SnapshotRepoSettings> {
    return this.api.request(`/api/snapshots/repos/${encodeURIComponent(repo)}/settings`, {
      method: 'PUT',
      body: JSON.stringify({ direct }),
    });
  }
}
