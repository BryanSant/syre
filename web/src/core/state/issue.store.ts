import { createSignal, type Accessor, type Setter } from 'solid-js';
import type {
  Issue,
  IssueComment,
  IssueDigestLine,
  IssueEdge,
  IssueRepoBinding,
  Task,
} from '../models/syre.models';
import type { ApiClientService } from '../services/api-client.service';
import { digestLineFromJSON } from '../../views/plan/board-logic';
import { issueMatchesId } from '../models/issue-label';

/**
 * Issues, blocked_by edges and the latest digest line for each issue.
 * Loaded over REST and kept current by fleet.update "issue" (and edge) frames.
 */
export class IssueStore {
  readonly issues: Accessor<Issue[]>;
  private readonly setIssues: Setter<Issue[]>;
  readonly edges: Accessor<IssueEdge[]>;
  private readonly setEdges: Setter<IssueEdge[]>;
  readonly digests: Accessor<Record<string, IssueDigestLine>>;
  private readonly setDigests: Setter<Record<string, IssueDigestLine>>;
  readonly loaded: Accessor<boolean>;
  private readonly setLoadedSignal: Setter<boolean>;
  /** Bumped by every local mutation; touchedAt says which record each bump was for. */
  private rev = 0;
  /** The rev of each record's last local write (an issue, edge or digest key), so a list in flight neither wipes nor resurrects it. */
  private readonly touchedAt = new Map<string, number>();

  constructor(private readonly api: ApiClientService) {
    const [issues, setIssues] = createSignal<Issue[]>([]);
    this.issues = issues;
    this.setIssues = setIssues;
    const [edges, setEdges] = createSignal<IssueEdge[]>([]);
    this.edges = edges;
    this.setEdges = setEdges;
    const [digests, setDigests] = createSignal<Record<string, IssueDigestLine>>({});
    this.digests = digests;
    this.setDigests = setDigests;
    const [loaded, setLoadedSignal] = createSignal(false);
    this.loaded = loaded;
    this.setLoadedSignal = setLoadedSignal;
  }

  setLoaded(loaded: boolean): void {
    this.setLoadedSignal(loaded);
  }

  /**
   * Loads the list. The hub's rows win, except a record written locally (a socket push or
   * this browser's own edit) while the list was in flight: an edit is kept and a removal
   * stays removed. A row the hub no longer has is dropped.
   */
  async load(): Promise<void> {
    const rev = this.rev;
    const res = await this.api.listIssues();
    const fresh = (key: string) => (this.touchedAt.get(key) ?? 0) > rev;
    this.setIssues((cur) => mergeFresh(res.issues ?? [], cur, (t) => issueKey(t.id), fresh));
    this.setEdges((cur) => mergeFresh(res.edges ?? [], cur, edgeKey, fresh));
    this.setDigests((cur) => {
      const merged = mergeFresh(res.digests ?? [], Object.values(cur), (l) => digestKey(l.issue_id), fresh);
      return Object.fromEntries(merged.map((l) => [l.issue_id, l]));
    });
    this.setLoadedSignal(true);
  }

  private touch(key: string): void {
    this.rev++;
    this.touchedAt.set(key, this.rev);
  }

  /** The issue named by its internal SID or ID, or its external ID (SYR-0Q9FS). */
  bySid(sid: string): Issue | undefined {
    if (!sid) return undefined;
    return this.issues().find((t) => t.sid === sid || t.id === sid) ?? this.issues().find((t) => issueMatchesId(t, sid));
  }

  upsert(issue: Issue): void {
    this.touch(issueKey(issue.id));
    this.setIssues((list) => {
      const i = list.findIndex((t) => t.id === issue.id);
      if (i === -1) return [...list, issue];
      const next = list.slice();
      next[i] = issue;
      return next;
    });
  }

  remove(id: string): void {
    const gone = (t: Issue) => t.id === id || t.sid === id;
    const edgeGone = (e: IssueEdge) => e.issue_id === id || e.blocked_by_id === id;
    this.touch(issueKey(id));
    this.setIssues((list) => {
      for (const t of list) if (gone(t)) this.touch(issueKey(t.id));
      return list.filter((t) => !gone(t));
    });
    this.setEdges((list) => {
      for (const e of list) if (edgeGone(e)) this.touch(edgeKey(e));
      return list.filter((e) => !edgeGone(e));
    });
  }

  upsertEdge(edge: IssueEdge): void {
    this.touch(edgeKey(edge));
    this.setEdges((list) => {
      if (list.some((e) => e.issue_id === edge.issue_id && e.blocked_by_id === edge.blocked_by_id)) return list;
      return [...list, edge];
    });
  }

  /** Drops a blocked_by edge locally. Live "issue_edge_deleted" frames use this. */
  dropEdge(issueId: string, blockerId: string): void {
    this.touch(edgeKey({ issue_id: issueId, blocked_by_id: blockerId }));
    this.setEdges((list) => list.filter((e) => !(e.issue_id === issueId && e.blocked_by_id === blockerId)));
  }

  /** A task's digest is newer than the list snapshot once the run finishes. */
  applyTaskDigest(task: Task): void {
    if (!task.issue_id || !task.digest_json) return;
    const line = digestLineFromJSON(task.issue_id, task.digest_json);
    if (!line?.summary && !line?.agent && !line?.machine) return;
    if (!line) return;
    this.touch(digestKey(task.issue_id));
    this.setDigests((m) => ({ ...m, [task.issue_id!]: line }));
  }

  async create(req: Partial<Issue> & { title: string }, opts?: { repos?: IssueRepoBinding[]; blockers?: string[] }): Promise<Issue> {
    const issue = await this.api.createIssue(req);
    this.upsert(issue);
    for (const repo of opts?.repos ?? []) {
      await this.api.putIssueRepo(issue.id, repo.repo_id, { base_branch: repo.base_branch, target_branch: repo.target_branch });
    }
    for (const blockerId of opts?.blockers ?? []) {
      const edge = await this.api.addIssueEdge(issue.id, blockerId);
      this.upsertEdge(edge);
    }
    return issue;
  }

  async update(id: string, patch: Partial<Issue>): Promise<Issue> {
    const issue = await this.api.updateIssue(id, patch);
    this.upsert(issue);
    return issue;
  }

  async addEdge(issueId: string, blockerId: string): Promise<IssueEdge> {
    const edge = await this.api.addIssueEdge(issueId, blockerId);
    this.upsertEdge(edge);
    return edge;
  }

  async removeEdge(issueId: string, blockerId: string): Promise<void> {
    await this.api.removeIssueEdge(issueId, blockerId);
    this.dropEdge(issueId, blockerId);
  }

  async requeue(id: string): Promise<Issue> {
    const issue = await this.api.requeueIssue(id);
    this.upsert(issue);
    return issue;
  }

  async cancel(id: string): Promise<Issue> {
    const issue = await this.api.cancelIssue(id);
    this.upsert(issue);
    return issue;
  }

  async comment(id: string, body: string): Promise<IssueComment> {
    return this.api.createIssueComment(id, body);
  }
}

const issueKey = (id: string) => `i:${id}`;
const edgeKey = (e: Pick<IssueEdge, 'issue_id' | 'blocked_by_id'>) => `e:${e.issue_id}\0${e.blocked_by_id}`;
const digestKey = (issueId: string) => `d:${issueId}`;

/**
 * The hub's list with local writes made while it was in flight laid over it: a fresh local
 * record replaces the hub's, a fresh removal drops it, a fresh addition is appended.
 */
function mergeFresh<T>(server: readonly T[], local: readonly T[], key: (t: T) => string, fresh: (key: string) => boolean): T[] {
  const localBy = new Map(local.map((t) => [key(t), t]));
  const out: T[] = [];
  const listed = new Set<string>();
  for (const t of server) {
    const k = key(t);
    listed.add(k);
    if (!fresh(k)) out.push(t);
    else if (localBy.has(k)) out.push(localBy.get(k)!);
  }
  for (const [k, t] of localBy) if (!listed.has(k) && fresh(k)) out.push(t);
  return out;
}
