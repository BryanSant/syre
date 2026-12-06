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
  /** Bumped by every local mutation so an in-flight list does not wipe a newer edit. */
  private rev = 0;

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

  async load(): Promise<void> {
    const rev = this.rev;
    const res = await this.api.listIssues();
    const serverIssues = res.issues ?? [];
    const serverEdges = res.edges ?? [];
    const serverDigests: Record<string, IssueDigestLine> = {};
    for (const line of res.digests ?? []) serverDigests[line.issue_id] = line;
    if (this.rev !== rev) {
      this.setIssues((cur) => {
        const localIssues = new Map(cur.map((t) => [t.id, t]));
        const merged = serverIssues.map((t) => localIssues.get(t.id) ?? t);
        const seen = new Set(merged.map((t) => t.id));
        for (const t of localIssues.values()) {
          if (!seen.has(t.id)) merged.push(t);
        }
        return merged;
      });
      const edgeKey = (e: IssueEdge) => `${e.issue_id}\0${e.blocked_by_id}`;
      this.setEdges((cur) => {
        const edges = new Map(serverEdges.map((e) => [edgeKey(e), e]));
        for (const e of cur) edges.set(edgeKey(e), e);
        return [...edges.values()];
      });
      this.setDigests((cur) => ({ ...serverDigests, ...cur }));
    } else {
      this.setIssues(serverIssues);
      this.setEdges(serverEdges);
      this.setDigests(serverDigests);
    }
    this.setLoadedSignal(true);
  }

  /** The issue named by its internal SID or ID, or its external ID (SYR-0Q9FS). */
  bySid(sid: string): Issue | undefined {
    if (!sid) return undefined;
    return this.issues().find((t) => t.sid === sid || t.id === sid) ?? this.issues().find((t) => issueMatchesId(t, sid));
  }

  upsert(issue: Issue): void {
    this.rev++;
    this.setIssues((list) => {
      const i = list.findIndex((t) => t.id === issue.id);
      if (i === -1) return [...list, issue];
      const next = list.slice();
      next[i] = issue;
      return next;
    });
  }

  remove(id: string): void {
    this.rev++;
    this.setIssues((list) => list.filter((t) => t.id !== id && t.sid !== id));
    this.setEdges((list) => list.filter((e) => e.issue_id !== id && e.blocked_by_id !== id));
  }

  upsertEdge(edge: IssueEdge): void {
    this.rev++;
    this.setEdges((list) => {
      if (list.some((e) => e.issue_id === edge.issue_id && e.blocked_by_id === edge.blocked_by_id)) return list;
      return [...list, edge];
    });
  }

  /** Drops a blocked_by edge locally. Live "issue_edge_deleted" frames use this. */
  dropEdge(issueId: string, blockerId: string): void {
    this.rev++;
    this.setEdges((list) => list.filter((e) => !(e.issue_id === issueId && e.blocked_by_id === blockerId)));
  }

  /** A task's digest is newer than the list snapshot once the run finishes. */
  applyTaskDigest(task: Task): void {
    if (!task.issue_id || !task.digest_json) return;
    const line = digestLineFromJSON(task.issue_id, task.digest_json);
    if (!line?.summary && !line?.agent && !line?.machine) return;
    if (!line) return;
    this.rev++;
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
