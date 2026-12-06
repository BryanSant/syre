import { createMemo, createSignal, type Accessor, type Setter } from 'solid-js';
import type { UpdateMachine, UpdateSettings, UpdateStatus } from '../models/update.models';
import type { ApiClientService } from '../services/api-client.service';

/** Machine states during which a machine takes no new work. */
const CLOSED = new Set(['waiting', 'updating', 'restarting']);

/** What an update interrupts on one machine, in words ("2 chats, 1 terminal"). */
export function busyLine(m: Pick<UpdateMachine, 'chats' | 'tasks' | 'jobs'>): string {
  const parts: string[] = [];
  const n = (count: number, one: string, many: string) => `${count} ${count === 1 ? one : many}`;
  if (m.chats) parts.push(n(m.chats, 'chat will pause and resume', 'chats will pause and resume'));
  if (m.tasks) parts.push(n(m.tasks, 'terminal task will stop', 'terminal tasks will stop'));
  if (m.jobs) parts.push(n(m.jobs, 'background job will stop', 'background jobs will stop'));
  return parts.join(', ');
}

/** Seconds until an ISO time (0 when past or absent). */
export function secondsUntil(iso: string | undefined, now: number): number {
  if (!iso) return 0;
  const t = Date.parse(iso);
  return Number.isFinite(t) ? Math.max(0, Math.round((t - now) / 1000)) : 0;
}

/** "4:05" / "1:02:03". */
export function clock(secs: number): string {
  const h = Math.floor(secs / 3600);
  const m = Math.floor((secs % 3600) / 60);
  const s = secs % 60;
  const mm = h ? String(m).padStart(2, '0') : String(m);
  return (h ? `${h}:` : '') + `${mm}:${String(s).padStart(2, '0')}`;
}

/**
 * Self-update (SYR-6CE34): the hub's update status, kept live by update.status frames.
 * The Update dialog and the update banner read it.
 */
export class UpdateStore {
  readonly status: Accessor<UpdateStatus | null>;
  private readonly setStatus: Setter<UpdateStatus | null>;
  readonly error: Accessor<string>;
  private readonly setError: Setter<string>;
  readonly busy: Accessor<boolean>;
  private readonly setBusy: Setter<boolean>;
  /** A one-second tick for countdowns while something is scheduled. */
  readonly now: Accessor<number>;
  private readonly setNow: Setter<number>;
  private timer: ReturnType<typeof setInterval> | null = null;

  /** Machines an update concerns now (not current, not offline). */
  readonly pending: Accessor<UpdateMachine[]>;
  /** Machines closed to new work for the update. */
  readonly closed: Accessor<UpdateMachine[]>;
  readonly restartingHub: Accessor<boolean>;
  readonly secondsLeft: Accessor<number>;

  constructor(private readonly api: ApiClientService) {
    const [status, setStatus] = createSignal<UpdateStatus | null>(null);
    this.status = status;
    this.setStatus = setStatus;
    const [error, setError] = createSignal('');
    this.error = error;
    this.setError = setError;
    const [busy, setBusy] = createSignal(false);
    this.busy = busy;
    this.setBusy = setBusy;
    const [now, setNow] = createSignal(Date.now());
    this.now = now;
    this.setNow = setNow;

    this.pending = createMemo(() =>
      (this.status()?.machines ?? []).filter((m) => m.state !== 'current' && m.state !== 'offline'),
    );
    this.closed = createMemo(() => this.pending().filter((m) => CLOSED.has(m.state)));
    this.restartingHub = createMemo(() => this.status()?.phase === 'restarting');
    this.secondsLeft = createMemo(() => secondsUntil(this.status()?.deadline, this.now()));
  }

  dispose(): void {
    this.tick(false);
  }

  async load(): Promise<void> {
    try {
      this.apply(await this.api.getUpdate());
      this.setError('');
    } catch (err) {
      this.setError(err instanceof Error ? err.message : 'Could not read the update status');
    }
  }

  apply(st: UpdateStatus | null | undefined): void {
    if (!st) return;
    // A request's answer can arrive after a newer pushed status: keep the newest.
    let applied = false;
    this.setStatus((cur) => {
      if (cur && typeof st.rev === 'number' && typeof cur.rev === 'number' && st.rev < cur.rev) {
        return cur;
      }
      applied = true;
      return st;
    });
    if (applied) {
      this.tick(!!st.deadline || st.machines.some((m) => CLOSED.has(m.state)));
    }
  }

  async check(): Promise<void> {
    await this.run(() => this.api.checkUpdate());
  }

  async updateNow(): Promise<void> {
    await this.run(() => this.api.applyUpdate());
  }

  async saveSettings(s: UpdateSettings): Promise<void> {
    await this.run(() => this.api.putUpdateSettings(s));
  }

  private async run(fn: () => Promise<UpdateStatus>): Promise<void> {
    this.setBusy(true);
    try {
      this.apply(await fn());
      this.setError('');
    } catch (err) {
      this.setError(err instanceof Error ? err.message : 'Request failed');
    } finally {
      this.setBusy(false);
    }
  }

  private tick(on: boolean): void {
    if (on && !this.timer) {
      this.timer = setInterval(() => this.setNow(Date.now()), 1000);
    } else if (!on && this.timer) {
      clearInterval(this.timer);
      this.timer = null;
    }
  }
}
