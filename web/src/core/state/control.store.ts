import { createMemo, createSignal, type Accessor, type Setter } from 'solid-js';
import {
  type FleetEvent,
  type FleetPause,
  type Hold,
  type OverrideRequest,
  type UserRequest,
  type Veto,
  type VetoReason,
  isTimelineEvent,
  mergeFleetEvents,
  vetoOpen,
} from '../models/control.models';
import type { ShellReminder } from '../models/activity.models';
import type { PolicyDirective, PolicyProposal } from '../models/syre.models';
import type { ApiClientService } from '../services/api-client.service';
import { compareTimes } from '../../shared/time-order';
import { LocalWrites, mergeFresh } from './local-writes';

const PAUSE_KEY = 'pause';

/** Page size for the Actions timeline. */
export const TIMELINE_PAGE_SIZE = 60;

/**
 * Human control state (PRD §5.8a): fleet Pause everything, active holds, open requests
 * from agents, override requests from the orchestrator, vetoes awaiting the agent's
 * acknowledgement and the Actions timeline. Loaded over REST and kept current by
 * fleet.update frames of kinds "pause", "hold", "request", "override", "veto" and
 * "fleet_event".
 */
export class ControlStore {
  readonly pause: Accessor<FleetPause>;
  private readonly setPause: Setter<FleetPause>;
  /** Active (unreleased) holds, newest first. */
  readonly holds: Accessor<Hold[]>;
  private readonly setHolds: Setter<Hold[]>;
  /** Open requests from agents, newest first. */
  readonly requests: Accessor<UserRequest[]>;
  private readonly setRequests: Setter<UserRequest[]>;
  /** Override requests waiting for the user's decision, newest first. */
  readonly overrides: Accessor<OverrideRequest[]>;
  private readonly setOverrides: Setter<OverrideRequest[]>;
  /** Orchestrator policy changes waiting for approval (orchestrator_policy_writes confirm). */
  readonly proposals: Accessor<PolicyProposal[]>;
  private readonly setProposals: Setter<PolicyProposal[]>;
  /** Vetoes the agent has not acknowledged yet (and the user has not dismissed), newest first. */
  readonly vetoes: Accessor<Veto[]>;
  private readonly setVetoes: Setter<Veto[]>;
  /** Sessions that left shells running past the idle period (SYR-DCEZV), oldest first. */
  readonly shellReminders: Accessor<ShellReminder[]>;
  private readonly setShellReminders: Setter<ShellReminder[]>;
  /** Timeline events (user actions and responses), newest first. */
  readonly events: Accessor<FleetEvent[]>;
  private readonly setEvents: Setter<FleetEvent[]>;
  readonly eventsCursor: Accessor<number | undefined>;
  private readonly setEventsCursor: Setter<number | undefined>;
  readonly error: Accessor<string>;
  private readonly setError: Setter<string>;
  /** Ids of actions in flight, to disable their buttons. */
  readonly busy: Accessor<Record<string, boolean>>;
  private readonly setBusy: Setter<Record<string, boolean>>;

  readonly paused: Accessor<boolean>;
  readonly attentionCount: Accessor<number>;

  /** Pushes by record key, so a reload in flight neither wipes nor resurrects them. */
  private readonly writes = new LocalWrites();

  constructor(private readonly api: ApiClientService) {
    const [pause, setPause] = createSignal<FleetPause>({ paused: false });
    this.pause = pause;
    this.setPause = setPause;
    const [holds, setHolds] = createSignal<Hold[]>([]);
    this.holds = holds;
    this.setHolds = setHolds;
    const [requests, setRequests] = createSignal<UserRequest[]>([]);
    this.requests = requests;
    this.setRequests = setRequests;
    const [overrides, setOverrides] = createSignal<OverrideRequest[]>([]);
    this.overrides = overrides;
    this.setOverrides = setOverrides;
    const [proposals, setProposals] = createSignal<PolicyProposal[]>([]);
    this.proposals = proposals;
    this.setProposals = setProposals;
    const [vetoes, setVetoes] = createSignal<Veto[]>([]);
    this.vetoes = vetoes;
    this.setVetoes = setVetoes;
    const [shellReminders, setShellReminders] = createSignal<ShellReminder[]>([]);
    this.shellReminders = shellReminders;
    this.setShellReminders = setShellReminders;
    const [events, setEvents] = createSignal<FleetEvent[]>([]);
    this.events = events;
    this.setEvents = setEvents;
    const [eventsCursor, setEventsCursor] = createSignal<number | undefined>(undefined);
    this.eventsCursor = eventsCursor;
    this.setEventsCursor = setEventsCursor;
    const [error, setError] = createSignal('');
    this.error = error;
    this.setError = setError;
    const [busy, setBusy] = createSignal<Record<string, boolean>>({});
    this.busy = busy;
    this.setBusy = setBusy;

    this.paused = createMemo(() => this.pause().paused);
    this.attentionCount = createMemo(() => this.holds().length + this.requests().length);
  }

  holdsFor(workerId: string): Hold[] {
    return this.holds().filter((h) => h.worker_id === workerId);
  }

  requestsFor(workerId: string): UserRequest[] {
    return this.requests().filter((r) => r.worker_id === workerId);
  }

  /** The active session hold on a task or chat, if any. */
  sessionHold(id: string): Hold | undefined {
    return this.holds().find(
      (h) => h.scope_kind === 'session' && (h.task_id === id || h.chat_id === id),
    );
  }

  isBusy(key: string): boolean {
    return !!this.busy()[key];
  }

  /** Loads everything; individual failures leave the previous value in place. */
  async load(): Promise<void> {
    await Promise.all([
      this.loadPause(),
      this.loadHolds(),
      this.loadRequests(),
      this.loadOverrides(),
      this.loadProposals(),
      this.loadVetoes(),
      this.loadEvents(),
      this.loadShellReminders(),
    ]);
  }

  async loadPause(): Promise<void> {
    try {
      const mark = this.writes.mark();
      const p = await this.api.getFleetPause();
      if (!this.writes.since(mark)(PAUSE_KEY)) this.setPause(normalizePause(p));
    } catch {
      // transient: keep the current state
    }
  }

  async loadHolds(): Promise<void> {
    try {
      const mark = this.writes.mark();
      const res = await this.api.listHolds({ active: true });
      const server = (res.holds ?? []).filter((h) => !h.released_at);
      this.setHolds((cur) => sortNewest(mergeFresh(server, cur, (h) => `hold:${h.id}`, this.writes.since(mark))));
    } catch {
      // keep
    }
  }

  async loadRequests(): Promise<void> {
    try {
      const mark = this.writes.mark();
      const res = await this.api.listRequests({ status: 'open' });
      const server = (res.requests ?? []).filter((r) => r.status === 'open');
      this.setRequests((cur) => sortNewest(mergeFresh(server, cur, (r) => `request:${r.id}`, this.writes.since(mark))));
    } catch {
      // keep
    }
  }

  async loadProposals(): Promise<void> {
    try {
      const mark = this.writes.mark();
      const res = await this.api.listPolicyProposals({ status: 'pending' });
      const server = (res.proposals ?? []).filter((p) => p.status === 'pending');
      this.setProposals((cur) => sortNewest(mergeFresh(server, cur, (p) => `proposal:${p.id}`, this.writes.since(mark))));
    } catch {
      // keep
    }
  }

  async loadOverrides(): Promise<void> {
    try {
      const mark = this.writes.mark();
      const res = await this.api.listOverrides({ status: 'pending' });
      const server = (res.overrides ?? []).filter((o) => o.status === 'pending');
      this.setOverrides((cur) => sortNewest(mergeFresh(server, cur, (o) => `override:${o.id}`, this.writes.since(mark))));
    } catch {
      // keep
    }
  }

  async loadVetoes(): Promise<void> {
    try {
      const mark = this.writes.mark();
      const res = await this.api.listVetoes({ open: true });
      const server = (res.vetoes ?? []).filter(vetoOpen);
      this.setVetoes((cur) => sortNewest(mergeFresh(server, cur, (v) => `veto:${v.id}`, this.writes.since(mark))));
    } catch {
      // keep
    }
  }

  async loadShellReminders(): Promise<void> {
    try {
      const mark = this.writes.mark();
      const res = await this.api.listShellReminders();
      this.setShellReminders((cur) =>
        mergeFresh(res.reminders ?? [], cur, (r) => `reminder:${r.id}`, this.writes.since(mark)).sort((a, b) =>
          compareTimes(a.created_at, b.created_at),
        ),
      );
    } catch {
      // keep
    }
  }

  async loadEvents(): Promise<void> {
    try {
      const mark = this.writes.mark();
      const res = await this.api.listFleetEvents({ notable: true, limit: TIMELINE_PAGE_SIZE });
      const fresh = this.writes.since(mark);
      // The first page again, plus events pushed while it was in flight.
      this.setEvents((cur) =>
        mergeFleetEvents(
          cur.filter((e) => fresh(`event:${e.id}`)),
          (res.events ?? []).filter(isTimelineEvent),
        ),
      );
      this.setEventsCursor(res.next_cursor || undefined);
    } catch {
      // keep
    }
  }

  async loadOlderEvents(): Promise<void> {
    const cursor = this.eventsCursor();
    if (!cursor) return;
    try {
      const res = await this.api.listFleetEvents({
        notable: true,
        limit: TIMELINE_PAGE_SIZE,
        before_id: cursor,
      });
      this.setEvents((cur) =>
        mergeFleetEvents(cur, (res.events ?? []).filter(isTimelineEvent), 2000),
      );
      this.setEventsCursor(res.next_cursor || undefined);
    } catch (err) {
      this.setError(errText(err, 'Could not load older events'));
    }
  }

  // --- live updates (fleet.update) ---

  applyPause(p: FleetPause | undefined | null): void {
    if (!p) return;
    this.writes.touch(PAUSE_KEY);
    this.setPause(normalizePause(p));
  }

  applyHold(h: Hold | undefined | null): void {
    if (!h?.id) return;
    this.writes.touch(`hold:${h.id}`);
    this.setHolds((list) => {
      const rest = list.filter((x) => x.id !== h.id);
      return h.released_at ? rest : sortNewest([h, ...rest]);
    });
  }

  applyRequest(r: UserRequest | undefined | null): void {
    if (!r?.id) return;
    this.writes.touch(`request:${r.id}`);
    this.setRequests((list) => {
      const rest = list.filter((x) => x.id !== r.id);
      return r.status === 'open' ? sortNewest([r, ...rest]) : rest;
    });
  }

  applyProposal(p: PolicyProposal | undefined | null): void {
    if (!p?.id) return;
    this.writes.touch(`proposal:${p.id}`);
    this.setProposals((list) => {
      const rest = list.filter((x) => x.id !== p.id);
      return p.status === 'pending' ? sortNewest([p, ...rest]) : rest;
    });
  }

  applyOverride(o: OverrideRequest | undefined | null): void {
    if (!o?.id) return;
    this.writes.touch(`override:${o.id}`);
    this.setOverrides((list) => {
      const rest = list.filter((x) => x.id !== o.id);
      return o.status === 'pending' ? sortNewest([o, ...rest]) : rest;
    });
  }

  applyVeto(v: Veto | undefined | null): void {
    if (!v?.id) return;
    this.writes.touch(`veto:${v.id}`);
    this.setVetoes((list) => {
      const rest = list.filter((x) => x.id !== v.id);
      return vetoOpen(v) ? sortNewest([v, ...rest]) : rest;
    });
  }

  applyShellReminder(r: ShellReminder | undefined | null): void {
    if (!r?.id) return;
    this.writes.touch(`reminder:${r.id}`);
    this.setShellReminders((list) => {
      const rest = list.filter((x) => x.id !== r.id);
      return r.resolved ? rest : [...rest, r].sort((a, b) => compareTimes(a.created_at, b.created_at));
    });
  }

  applyEvent(ev: FleetEvent | undefined | null): void {
    if (!ev?.id || !isTimelineEvent(ev)) return;
    this.writes.touch(`event:${ev.id}`);
    this.setEvents((cur) => mergeFleetEvents(cur, [ev]));
  }

  // --- actions ---

  /** Runs an action with its busy flag; errors land in `error` and return undefined. */
  private async run<T>(
    key: string,
    fallback: string,
    fn: () => Promise<T>,
  ): Promise<T | undefined> {
    this.setBusy((b) => ({ ...b, [key]: true }));
    this.setError('');
    try {
      return await fn();
    } catch (err) {
      this.setError(errText(err, fallback));
      return undefined;
    } finally {
      this.setBusy((b) => {
        const next = { ...b };
        delete next[key];
        return next;
      });
    }
  }

  async pauseEverything(): Promise<boolean> {
    const res = await this.run('fleet', 'Could not pause the fleet', () => this.api.pauseFleet());
    if (res) this.applyPause(res);
    return !!res;
  }

  async stopEverything(graceS = 10): Promise<boolean> {
    const res = await this.run('fleet', 'Could not stop the fleet', () => this.api.stopFleet(graceS));
    if (res) this.applyPause(res);
    return !!res;
  }

  async resumeEverything(): Promise<boolean> {
    const res = await this.run('fleet', 'Could not resume the fleet', () => this.api.resumeFleet());
    if (res) this.applyPause(res);
    return !!res;
  }

  async releaseHold(hold: Hold, note?: string): Promise<boolean> {
    const res = await this.run(hold.id, 'Could not release the hold', () =>
      this.api.releaseHold(hold.id, note),
    );
    if (res)
      this.applyHold({ ...hold, ...res, released_at: res.released_at || new Date().toISOString() });
    return !!res;
  }

  /** Holds a session (nothing automatic touches it until released); returns the hold. */
  async holdSession(kind: 'task' | 'chat', id: string, note?: string): Promise<Hold | undefined> {
    const res = await this.run(id, 'Could not place the hold', () =>
      this.api.createHold(kind === 'task' ? { task_id: id, note } : { chat_id: id, note }),
    );
    if (res) this.applyHold(res);
    return res;
  }

  async resolveRequest(
    req: UserRequest,
    status: 'done' | 'declined',
    note?: string,
  ): Promise<boolean> {
    const res = await this.run(req.id, 'Could not update the request', () =>
      this.api.resolveRequest(req.id, status, note),
    );
    if (res) this.applyRequest({ ...req, ...res, status: res.status || status });
    return !!res;
  }

  /**
   * Acts on a "shells left running" reminder: Kill all, Ask agent to clean up, or Keep
   * running (snoozes it). The item goes once the hub confirms.
   */
  async remedyShells(r: ShellReminder, action: 'kill' | 'ask' | 'keep'): Promise<boolean> {
    const kind = r.chat_id ? 'chat' : 'task';
    const id = r.chat_id || r.task_id || '';
    const fallback = { kill: 'Could not kill the shells', ask: 'Could not ask the agent', keep: 'Could not keep the shells running' }[action];
    const res = await this.run(r.id, fallback, () => (action === 'keep' ? this.api.keepShells(kind, id) : this.api.shellAction(kind, id, action)));
    if (res) this.applyShellReminder({ ...r, resolved: true });
    return !!res;
  }

  /**
   * Approves or denies a confirm-mode policy change. On approval the created
   * directive is returned so the caller can show it immediately; the hub also
   * pushes it over the socket.
   */
  async decideProposal(p: PolicyProposal, decision: 'approve' | 'deny'): Promise<PolicyDirective | true | undefined> {
    let created: PolicyDirective | undefined;
    const res = await this.run(p.id, 'Could not decide the policy change', async () => {
      if (decision === 'approve') {
        created = await this.api.approvePolicyProposal(p.id);
        return { ...p, status: 'approved', applied_id: created.id } satisfies PolicyProposal;
      }
      return this.api.denyPolicyProposal(p.id);
    });
    if (res) this.applyProposal(res);
    if (!res) return undefined;
    return decision === 'approve' ? created : true;
  }

  /** Approves or denies an override request (with an optional note for the orchestrator). */
  async decideOverride(o: OverrideRequest, decision: 'approve' | 'deny', note?: string): Promise<boolean> {
    const res = await this.run(o.id, 'Could not decide the override request', () =>
      this.api.decideOverride(o.id, decision, note),
    );
    if (res) this.applyOverride({ ...o, ...res, status: res.status || (decision === 'approve' ? 'approved' : 'denied') });
    return !!res;
  }

  /** Dismisses a veto the agent never acknowledged. */
  async dismissVeto(v: Veto): Promise<boolean> {
    const res = await this.run(v.id, 'Could not dismiss the veto', () => this.api.dismissVeto(v.id));
    if (res) this.applyVeto({ ...v, ...res, dismissed_at: res.dismissed_at || new Date().toISOString() });
    return !!res;
  }

  suspendTask(id: string): Promise<boolean> {
    return this.ok(id, 'Could not suspend', () => this.api.suspendTask(id));
  }

  resumeTask(id: string): Promise<boolean> {
    return this.ok(id, 'Could not resume', () => this.api.resumeTask(id));
  }

  cancelTask(id: string): Promise<boolean> {
    return this.ok(id, 'Could not cancel', () => this.api.cancelTask(id));
  }

  vetoTask(id: string, reason: VetoReason, note?: string): Promise<boolean> {
    return this.ok(id, 'Could not veto', () => this.api.vetoTask(id, reason, note));
  }

  suspendChat(id: string): Promise<boolean> {
    return this.ok(id, 'Could not suspend', () => this.api.suspendChat(id));
  }

  resumeChat(id: string): Promise<boolean> {
    return this.ok(id, 'Could not resume', () => this.api.resumeChat(id));
  }

  stopChatTurn(id: string): Promise<boolean> {
    return this.ok(id, 'Could not stop the turn', () => this.api.stopChatTurn(id));
  }

  vetoChat(id: string, reason: VetoReason, note?: string): Promise<boolean> {
    return this.ok(id, 'Could not veto', () => this.api.vetoChat(id, reason, note));
  }

  setDrained(workerId: string, drained: boolean): Promise<boolean> {
    return this.ok(
      workerId,
      drained ? 'Could not drain the machine' : 'Could not undrain the machine',
      () => this.api.setWorkerDrained(workerId, drained),
    );
  }

  workerBulk(
    workerId: string,
    action: 'suspend-all' | 'resume-all' | 'stop-all',
    graceS?: number,
  ): Promise<boolean> {
    return this.ok(workerId, 'Could not apply the action to the machine', () =>
      this.api.workerBulk(workerId, action, graceS),
    );
  }

  private async ok(key: string, fallback: string, fn: () => Promise<unknown>): Promise<boolean> {
    const res = await this.run(key, fallback, fn);
    return res !== undefined;
  }
}

function normalizePause(p: FleetPause): FleetPause {
  return {
    paused: !!p.paused,
    paused_at: p.paused_at || undefined,
    paused_by: p.paused_by || undefined,
  };
}

function sortNewest<T extends { created_at: string }>(list: T[]): T[] {
  return [...list].sort((a, b) => (b.created_at || '').localeCompare(a.created_at || ''));
}

function errText(err: unknown, fallback: string): string {
  return err instanceof Error && err.message ? err.message : fallback;
}
