import type { ApiClientService } from '../../core/services/api-client.service';
import type {
  FileBlame,
  LineBlame,
  ProvenanceHunk,
  ProvenanceMerge,
  ProvenanceRepoSettings,
} from './provenance.models';

const repoPath = (repo: string) => `/api/provenance/repos/${encodeURIComponent(repo)}`;

/** The provenance domain's REST API (internal/provenance/provenancehttp): Agent Blame. */
export class ProvenanceApiService {
  /** One blame-file answer per (repo, path, commit): a gutter asks once per opened file. */
  private readonly files = new Map<string, Promise<FileBlame>>();

  constructor(private readonly api: ApiClientService) {}

  blameFile(repo: string, path: string, commit: string): Promise<FileBlame> {
    const key = `${repo}\u0000${path}\u0000${commit}`;
    let p = this.files.get(key);
    if (!p) {
      const q = new URLSearchParams({ path, commit });
      p = this.api.request<FileBlame>(`${repoPath(repo)}/blame-file?${q}`);
      // A failure is not kept: the next toggle asks again.
      p.catch(() => this.files.delete(key));
      this.files.set(key, p);
    }
    return p;
  }

  blameLine(
    repo: string,
    q: { path: string; line: number; commit?: string; chat?: string; text?: string; before?: string[]; after?: string[] },
  ): Promise<LineBlame> {
    const sp = new URLSearchParams({ path: q.path, line: String(q.line) });
    if (q.commit) sp.set('commit', q.commit);
    if (q.chat) sp.set('chat', q.chat);
    if (q.text) sp.set('text', q.text);
    for (const b of (q.before ?? []).slice(-3)) sp.append('before', b);
    for (const a of (q.after ?? []).slice(0, 3)) sp.append('after', a);
    return this.api.request(`${repoPath(repo)}/blame?${sp}`);
  }

  async merge(id: string, path?: string): Promise<{ merge: ProvenanceMerge; hunks: ProvenanceHunk[] }> {
    return this.api.request(`/api/provenance/merges/${encodeURIComponent(id)}${path ? `?path=${encodeURIComponent(path)}` : ''}`);
  }

  settings(repo: string): Promise<ProvenanceRepoSettings> {
    return this.api.request(`${repoPath(repo)}/settings`);
  }

  setSettings(repo: string, trailers: boolean): Promise<ProvenanceRepoSettings> {
    return this.api.request(`${repoPath(repo)}/settings`, { method: 'PUT', body: JSON.stringify({ trailers }) });
  }
}
