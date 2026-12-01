import { Injectable, computed, inject, signal } from '@angular/core';
import { UpdateMachine, UpdateSettings, UpdateStatus } from '../models/update.models';
import { ApiClientService } from '../services/api-client.service';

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
@Injectable({ providedIn: 'root' })
export class UpdateStore {
  private readonly api = inject(ApiClientService);

  readonly status = signal<UpdateStatus | null>(null);
  readonly error = signal('');
  readonly busy = signal(false);
  /** A one-second tick for countdowns while something is scheduled. */
  readonly now = signal(Date.now());
  private timer: ReturnType<typeof setInterval> | null = null;

  /** Machines an update concerns now (not current, not offline). */
  readonly pending = computed(() => (this.status()?.machines ?? []).filter((m) => m.state !== 'current' && m.state !== 'offline'));
  /** Machines closed to new work for the update. */
  readonly closed = computed(() => this.pending().filter((m) => CLOSED.has(m.state)));
  readonly restartingHub = computed(() => this.status()?.phase === 'restarting');
  readonly secondsLeft = computed(() => secondsUntil(this.status()?.deadline, this.now()));

  async load(): Promise<void> {
    try {
      this.apply(await this.api.getUpdate());
      this.error.set('');
    } catch (err) {
      this.error.set(err instanceof Error ? err.message : 'Could not read the update status');
    }
  }

  apply(st: UpdateStatus | null | undefined): void {
    if (!st) return;
    // A request's answer can arrive after a newer pushed status: keep the newest.
    const cur = this.status();
    if (cur && typeof st.rev === 'number' && typeof cur.rev === 'number' && st.rev < cur.rev) return;
    this.status.set(st);
    this.tick(!!st.deadline || st.machines.some((m) => CLOSED.has(m.state)));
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
    this.busy.set(true);
    try {
      this.apply(await fn());
      this.error.set('');
    } catch (err) {
      this.error.set(err instanceof Error ? err.message : 'Request failed');
    } finally {
      this.busy.set(false);
    }
  }

  private tick(on: boolean): void {
    if (on && !this.timer) {
      this.timer = setInterval(() => this.now.set(Date.now()), 1000);
    } else if (!on && this.timer) {
      clearInterval(this.timer);
      this.timer = null;
    }
  }
}
