import { createMemo, type Accessor } from 'solid-js';
import { writableSignal } from '../../core/state/orchestrator.store';
import { compareTimes } from '../../shared/time-order';
import type { RunbookApiService } from './runbook-api.service';
import type { ApplicationView, Proof, Revision, RunbookCard, RunbookUpdate, RunbookView } from './runbook.models';

function errorText(err: unknown, fallback: string): string {
  return err instanceof Error && err.message ? err.message : fallback;
}

/** The latest proof of each OS image wins: a proof replaces the one with its id, else is added. */
function withProof(list: readonly Proof[], p: Proof): Proof[] {
  const i = list.findIndex((x) => x.id === p.id);
  if (i >= 0) return list.map((x, j) => (j === i ? p : x));
  if (list.length && list[0].digest !== p.digest) return [...list];
  return [...list.filter((x) => !(x.image === p.image && x.arch === p.arch)), p];
}

/**
 * Runbooks in the web app: each project's runbooks (a repo's latest revision, its proofs and
 * each environment's latest application) a view loaded, the applications waiting for a
 * person's approval (each a card in Decisions, on the desktop and the phone), and their
 * approval cards. Kept live by fleet.update frames of kind "runbook".
 */
export class RunbookStore {
  private readonly byProject = writableSignal<Record<string, RunbookView[]>>({});
  private readonly appsById = writableSignal<Record<string, ApplicationView>>({});
  private readonly cards = writableSignal<Record<string, RunbookCard>>({});
  private readonly cardFetches = new Map<string, Promise<void>>();
  /** Cards fetched (plain: a card asks from an effect, which must not read signals). */
  private readonly cardsFetched = new Set<string>();
  readonly error = writableSignal('');
  readonly cardErrors = writableSignal<Record<string, string>>({});
  /** Applications (or repos, for an apply) a call is in flight for. */
  readonly busy = writableSignal<Record<string, boolean>>({});

  /** Applications waiting for a person's approval, oldest first. */
  readonly awaiting: Accessor<ApplicationView[]>;

  constructor(private readonly api: RunbookApiService) {
    this.awaiting = createMemo(() =>
      Object.values(this.appsById())
        .filter((a) => a.state === 'awaiting_approval')
        .sort((a, b) => compareTimes(a.created_at, b.created_at) || a.id.localeCompare(b.id)),
    );
  }

  runbooksFor(projectId: string): RunbookView[] {
    return this.byProject()[projectId] ?? [];
  }

  application(id: string): ApplicationView | undefined {
    return this.appsById()[id];
  }

  /** A project's applications the store holds, newest first. */
  applicationsFor(projectId: string, limit = 20): ApplicationView[] {
    return Object.values(this.appsById())
      .filter((a) => a.project_id === projectId)
      .sort((a, b) => compareTimes(b.created_at, a.created_at) || b.id.localeCompare(a.id))
      .slice(0, limit);
  }

  card(id: string): RunbookCard | undefined {
    return this.cards()[id];
  }

  private putApps(list: readonly ApplicationView[]): void {
    if (!list.length) return;
    this.appsById.update((m) => {
      const next = { ...m };
      for (const a of list) next[a.id] = a;
      return next;
    });
  }

  /** Loads a project's runbooks and its recent applications. */
  async loadProject(projectId: string): Promise<void> {
    try {
      const [views, apps] = await Promise.all([
        this.api.runbooks(projectId),
        this.api.applications({ project: projectId, limit: 50 }),
      ]);
      this.byProject.update((m) => ({ ...m, [projectId]: views }));
      this.putApps([...views.flatMap((v) => v.applications), ...apps]);
      this.error.set('');
    } catch (err) {
      this.error.set(errorText(err, 'Could not load runbooks'));
    }
  }

  /** Loads the applications waiting for approval (on every connect). */
  async loadAwaiting(): Promise<void> {
    try {
      const list = await this.api.applications({ states: ['awaiting_approval'], limit: 100 });
      this.appsById.update((m) => {
        const next: Record<string, ApplicationView> = {};
        for (const [id, a] of Object.entries(m)) if (a.state !== 'awaiting_approval') next[id] = a;
        for (const a of list) next[a.id] = a;
        return next;
      });
    } catch {
      // transient: keep what is shown
    }
  }

  /** Fetches an application's approval card (again when it changed since). */
  ensureCard(id: string, force = false): Promise<void> {
    if (!force && this.cardsFetched.has(id)) return Promise.resolve();
    const inflight = this.cardFetches.get(id);
    if (inflight) return inflight;
    const p = (async () => {
      try {
        const c = await this.api.card(id);
        this.cardsFetched.add(id);
        this.cards.update((m) => ({ ...m, [id]: c }));
        this.putApps([c.application]);
        this.cardErrors.update((m) => {
          const next = { ...m };
          delete next[id];
          return next;
        });
      } catch (err) {
        this.cardErrors.update((m) => ({ ...m, [id]: errorText(err, 'Could not load the approval card') }));
      } finally {
        this.cardFetches.delete(id);
      }
    })();
    this.cardFetches.set(id, p);
    return p;
  }

  /** A frame of kind "runbook". */
  applyUpdate(u: RunbookUpdate): void {
    if (u.application) this.applyApplication(u.application);
    if (u.proof) this.applyProof(u.proof);
    if (u.revision) this.applyRevision(u.revision);
  }

  applyApplication(a: ApplicationView): void {
    const prev = this.appsById()[a.id];
    this.putApps([a]);
    this.byProject.update((m) => {
      const list = m[a.project_id];
      if (!list) return m;
      return {
        ...m,
        [a.project_id]: list.map((v) => {
          if (v.repo_id !== a.repo_id) return v;
          const others = v.applications.filter((x) => x.environment_id !== a.environment_id);
          const current = v.applications.find((x) => x.environment_id === a.environment_id);
          if (current && compareTimes(current.created_at, a.created_at) > 0) return v;
          return { ...v, applications: [...others, a] };
        }),
      };
    });
    // A card shows what the application waits for: read it again once that changes.
    if (this.cardsFetched.has(a.id) && prev && (prev.state !== a.state || prev.updated_at !== a.updated_at)) {
      void this.ensureCard(a.id, true);
    }
  }

  private applyProof(p: Proof): void {
    this.byProject.update((m) => {
      const list = m[p.project_id];
      if (!list) return m;
      return {
        ...m,
        [p.project_id]: list.map((v) => (v.revision.digest === p.digest ? { ...v, proofs: withProof(v.proofs, p) } : v)),
      };
    });
    this.appsById.update((m) => {
      let changed = false;
      const next = { ...m };
      for (const a of Object.values(m)) {
        if (a.digest !== p.digest) continue;
        if (!a.targets.some((t) => t.image === p.image && t.arch === p.arch) && !a.proofs.some((x) => x.id === p.id)) continue;
        next[a.id] = { ...a, proofs: withProof(a.proofs, p) };
        changed = true;
      }
      return changed ? next : m;
    });
  }

  private applyRevision(r: Revision): void {
    const list = this.byProject()[r.project_id];
    if (!list) return;
    if (!list.some((v) => v.repo_id === r.repo_id)) {
      // A repo's first runbook: its view (proofs, applications) comes from the hub.
      void this.loadProject(r.project_id);
      return;
    }
    this.byProject.update((m) => ({
      ...m,
      [r.project_id]: (m[r.project_id] ?? []).map((v) =>
        v.repo_id === r.repo_id && v.revision.id !== r.id ? { ...v, revision: r, proofs: [] } : v,
      ),
    }));
  }

  private setBusy(key: string, on: boolean): void {
    this.busy.update((b) => {
      const next = { ...b };
      if (on) next[key] = true;
      else delete next[key];
      return next;
    });
  }

  /** Asks for a repo's latest runbook in an environment; the application, or null (error set). */
  async requestApply(projectId: string, repo: string, environment: string): Promise<ApplicationView | null> {
    const key = `apply:${repo}:${environment}`;
    this.setBusy(key, true);
    try {
      const a = await this.api.apply(projectId, repo, environment);
      this.applyApplication(a);
      this.error.set('');
      return a;
    } catch (err) {
      this.error.set(errorText(err, 'Could not ask for the runbook'));
      return null;
    } finally {
      this.setBusy(key, false);
    }
  }

  /** Approves or denies an application awaiting approval; false (error set) on failure. */
  async decide(a: ApplicationView, decision: 'approve' | 'deny', note?: string): Promise<boolean> {
    this.setBusy(a.id, true);
    try {
      const res = decision === 'approve' ? await this.api.approve(a.id) : await this.api.deny(a.id, note);
      this.applyApplication(res);
      this.error.set('');
      return true;
    } catch (err) {
      this.error.set(
        errorText(err, decision === 'approve' ? 'Could not approve the runbook' : 'Could not deny the runbook'),
      );
      return false;
    } finally {
      this.setBusy(a.id, false);
    }
  }
}
