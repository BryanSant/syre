import { PeopleStore } from '../core/state/people.store';
import { policyChangeLines } from '../features/policy/machine-policy';
import { TooltipDirective } from '../shared/tooltip.directive';
import { Component, DestroyRef, OnInit, computed, inject, signal } from '@angular/core';
import { FormsModule } from '@angular/forms';
import { AuditEvent, AuditQuery } from '../core/models/syre.models';
import { ApiClientService } from '../core/services/api-client.service';
import { AuditStore } from '../core/state/audit.store';
import { FleetStore, basenamePath } from '../core/state/fleet.store';
import { SessionNavService } from '../core/services/session-nav.service';
import { displayId } from '../core/models/ticket-label';

/** Page size for GET /api/audit. */
export const AUDIT_PAGE_SIZE = 50;

/** Audit actions the hub records, with human labels (unknown actions show raw). */
export const AUDIT_ACTIONS: ReadonlyArray<{ id: string; label: string }> = [
  { id: 'task.take_control', label: 'Take control' },
  { id: 'task.release_control', label: 'Release control' },
  { id: 'task.steer', label: 'Steer' },
  { id: 'task.cancel', label: 'Cancel' },
  { id: 'chat.adopt', label: 'Adopt session' },
  { id: 'chat.release', label: 'Release session' },
  { id: 'git.commit', label: 'Git commit' },
  { id: 'worker.remove', label: 'Remove host' },
  { id: 'worker.restart', label: 'Restart syred' },
  { id: 'worker.uninstall', label: 'Uninstall syred' },
  { id: 'settings.update', label: 'Settings change' },
  { id: 'wakelock.host', label: 'Keep Awake (host)' },
  { id: 'wakelock.fleet', label: 'Keep Awake (fleet)' },
  { id: 'machine.join_code', label: 'Join code created' },
  { id: 'machine.join', label: 'Machine joined' },
  { id: 'machine.join_failed', label: 'Join refused' },
  { id: 'machine.credential_mint', label: 'Machine credential issued' },
  { id: 'machine.credential_revoke', label: 'Machine credential revoked' },
  { id: 'machine.credential_rotate', label: 'Machine credentials rotated' },
];

const ACTION_LABELS: Record<string, string> = Object.fromEntries(AUDIT_ACTIONS.map((a) => [a.id, a.label]));

/** Identities that are not people but appear as audit users. */
const BUILTIN_USERS = ['token', 'mcp', 'orchestrator'];

/**
 * Fleet-wide operator audit log (SYR-WP2A5): who took control, steered, canceled,
 * committed, removed a host or changed settings, when, and on which host/task.
 * Lives in the right Inspector so task links open tabs beside it.
 */
@Component({
  selector: 'app-audit-log',
  standalone: true,
  imports: [TooltipDirective, FormsModule],
  host: { class: 'flex flex-col min-h-0 h-full' },
  template: `
    <form
      role="search"
      aria-label="Filter audit log"
      (ngSubmit)="reload()"
      class="shrink-0 grid grid-cols-2 gap-2.5 px-4 pt-1.5 pb-3 fs-11.5"
    >
      <div>
        <label for="audit-filter-host" class="block fs-11 text-[var(--sy-text-muted)] mb-1">Host</label>
        <select
          id="audit-filter-host"
          name="host"
          [ngModel]="hostFilter()"
          (ngModelChange)="hostFilter.set($event); reload()"
          class="sy-field sy-field-sm w-full"
        >
          <option value="">All hosts</option>
          @for (w of hosts(); track w.id) {
            <option [value]="w.id">{{ w.name }}</option>
          }
        </select>
      </div>
      <div>
        <label for="audit-filter-action" class="block fs-11 text-[var(--sy-text-muted)] mb-1">Action</label>
        <select
          id="audit-filter-action"
          name="action"
          [ngModel]="actionFilter()"
          (ngModelChange)="actionFilter.set($event); reload()"
          class="sy-field sy-field-sm w-full"
        >
          <option value="">All actions</option>
          @for (a of actions; track a.id) {
            <option [value]="a.id">{{ a.label }}</option>
          }
        </select>
      </div>
      <div>
        <label for="audit-filter-user" class="block fs-11 text-[var(--sy-text-muted)] mb-1">User</label>
        <input
          id="audit-filter-user"
          name="user"
          type="text"
          list="audit-user-options"
          autocomplete="off"
          placeholder="Any user"
          [ngModel]="userFilter()"
          (ngModelChange)="userFilter.set($event)"
          (change)="reload()"
          class="sy-field sy-field-sm w-full"
        />
        <datalist id="audit-user-options">
          @for (u of knownUsers(); track u) {
            <option [value]="u"></option>
          }
        </datalist>
      </div>
      <div>
        <label for="audit-filter-task" class="block fs-11 text-[var(--sy-text-muted)] mb-1">Task ID</label>
        <input
          id="audit-filter-task"
          name="task"
          type="text"
          autocomplete="off"
          placeholder="Any task"
          [ngModel]="taskFilter()"
          (ngModelChange)="taskFilter.set($event)"
          (change)="reload()"
          class="sy-field sy-field-sm w-full font-mono-ide"
        />
      </div>
      <div class="col-span-2 flex items-center justify-between pt-0.5">
        <span class="fs-10 text-[var(--sy-text-muted)]" role="status" aria-live="polite">{{ statusText() }}</span>
        @if (hasFilters()) {
          <button
            type="button"
            (click)="clearFilters()"
            class="sy-btn sy-btn-sm"
          >
            Clear filters
          </button>
        }
        <button type="submit" class="sy-sr-only">Apply filters</button>
      </div>
    </form>

    <div class="flex-1 min-h-0 overflow-y-auto">
      @if (error()) {
        <div role="alert" class="m-3 rounded-md bg-[#e05d5d]/10 px-3 py-2.5 fs-11 text-[var(--sy-red)]">
          {{ error() }}
        </div>
      }
      @if (!loading() && events().length === 0 && !error()) {
        <div class="px-4 py-3 fs-11.5 text-[var(--sy-text-muted)]">
          {{ hasFilters() ? 'No audit events match these filters.' : 'No operator actions recorded yet.' }}
        </div>
      }
      @if (events().length > 0) {
        <table class="w-full table-fixed border-collapse fs-11">
          <caption class="sy-sr-only">Operator audit log, newest first</caption>
          <colgroup>
            <col class="w-[60px]" />
            <col class="w-[64px]" />
            <col />
            <col class="w-[90px]" />
          </colgroup>
          <thead class="sticky top-0 z-10 bg-[var(--sy-bg-chrome)]">
            <tr class="text-left fs-10 uppercase tracking-wider text-[var(--sy-text-muted)]">
              <th scope="col" class="px-3 py-2 font-medium">Time</th>
              <th scope="col" class="px-1.5 py-2 font-medium">User</th>
              <th scope="col" class="px-1.5 py-2 font-medium">Action</th>
              <th scope="col" class="px-3 py-2 font-medium">Host / Task</th>
            </tr>
          </thead>
          <tbody>
            @for (ev of events(); track ev.id) {
              <tr class="align-top border-t border-white/[0.04] hover:bg-white/[0.03]" [attr.data-audit-id]="ev.id">
                <td class="px-3 py-2 font-mono-ide fs-10 text-[var(--sy-text-muted)]">
                  <time [attr.datetime]="ev.created_at" [syTooltip]="fullTime(ev.created_at)">{{ shortTime(ev.created_at) }}</time>
                </td>
                <td class="px-1.5 py-2 text-[var(--sy-text)] truncate" [syTooltip]="ev.user + (ev.source ? ' via ' + ev.source : '')">
                  {{ people.nameOf(ev.user) }}
                </td>
                <td class="px-1.5 py-2">
                  <div class="font-medium text-[#d9a043] truncate">{{ actionLabel(ev.action) }}</div>
                  @if (ev.action === 'machine.policy') {
                    @for (line of policyLines(ev.meta_json); track line) {
                      <div class="fs-10 text-[var(--sy-text)] break-words" data-testid="audit-policy-change">{{ line }}</div>
                    }
                  }
                  @if (ev.message) {
                    <div class="fs-10 text-[var(--sy-text-muted)] break-words line-clamp-2" [syTooltip]="ev.message">{{ ev.message }}</div>
                  }
                </td>
                <td class="px-3 py-2 min-w-0">
                  @if (ev.worker_id) {
                    <div class="truncate text-[var(--sy-text)]" [syTooltip]="ev.worker_sid || ev.worker_id">{{ hostName(ev) }}</div>
                  }
                  @if (ev.task_id) {
                    <button
                      type="button"
                      (click)="openTask(ev)"
                      [attr.aria-label]="'Open task ' + taskLabel(ev)"
                      [syTooltip]="ev.task_sid || ev.task_id"
                      class="max-w-full truncate font-mono-ide fs-10 text-[#7aa2d6] hover:text-[#a8c6ee] underline underline-offset-2 cursor-pointer focus-visible:outline-none focus-visible:bg-[var(--sy-focus-bg)] rounded-sm"
                    >
                      {{ taskLabel(ev) }}
                    </button>
                  }
                  @if (!ev.worker_id && !ev.task_id) {
                    <span class="fs-10 text-[#5e6068]">fleet</span>
                  }
                </td>
              </tr>
            }
          </tbody>
        </table>
      }
      @if (nextCursor()) {
        <div class="px-4 pb-4 pt-2">
          <button
            type="button"
            (click)="loadMore()"
            [disabled]="loadingMore()"
            class="sy-btn sy-btn-sm w-full"
          >
            {{ loadingMore() ? 'Loading…' : 'Load older events' }}
          </button>
        </div>
      }
    </div>
  `,
})
export class AuditLogComponent implements OnInit {
  readonly people = inject(PeopleStore);

  /** What a machine.policy entry changed (SYR-V4RER). */
  readonly policyLines = policyChangeLines;

  private readonly api = inject(ApiClientService);
  private readonly fleet = inject(FleetStore);
  private readonly nav = inject(SessionNavService);
  private readonly auditStore = inject(AuditStore);

  readonly actions = AUDIT_ACTIONS;

  readonly hostFilter = signal('');
  readonly userFilter = signal('');
  readonly actionFilter = signal('');
  readonly taskFilter = signal('');

  readonly events = signal<AuditEvent[]>([]);
  readonly nextCursor = signal<number | undefined>(undefined);
  readonly loading = signal(false);
  readonly loadingMore = signal(false);
  readonly error = signal('');

  /** Increments per reload so a slow, superseded response is dropped. */
  private seq = 0;

  readonly hosts = computed(() =>
    [...this.fleet.workers()].sort((a, b) => (a.name || a.id).localeCompare(b.name || b.id)),
  );
  readonly knownUsers = computed(() => {
    const set = new Set<string>(BUILTIN_USERS);
    for (const ev of this.events()) set.add(ev.user);
    return [...set].sort();
  });
  readonly hasFilters = computed(
    () => !!(this.hostFilter() || this.userFilter().trim() || this.actionFilter() || this.taskFilter().trim()),
  );
  readonly statusText = computed(() => {
    if (this.loading()) return 'Loading audit log…';
    const n = this.events().length;
    const more = this.nextCursor() ? '+' : '';
    return `${n}${more} event${n === 1 && !more ? '' : 's'}`;
  });

  constructor() {
    const unsubscribe = this.auditStore.subscribe((ev) => this.onLive(ev));
    inject(DestroyRef).onDestroy(unsubscribe);
  }

  ngOnInit(): void {
    void this.reload();
  }

  /** The active filters as an API query. */
  query(): AuditQuery {
    return {
      worker_id: this.hostFilter() || undefined,
      user: this.userFilter().trim() || undefined,
      action: this.actionFilter() || undefined,
      task_id: this.taskFilter().trim() || undefined,
      limit: AUDIT_PAGE_SIZE,
    };
  }

  async reload(): Promise<void> {
    const seq = ++this.seq;
    this.loading.set(true);
    this.error.set('');
    try {
      const res = await this.api.listAudit(this.query());
      if (seq !== this.seq) return;
      this.events.set(res.events ?? []);
      this.nextCursor.set(res.next_cursor || undefined);
    } catch (err) {
      if (seq !== this.seq) return;
      this.events.set([]);
      this.nextCursor.set(undefined);
      this.error.set(err instanceof Error ? err.message : 'Failed to load the audit log');
    } finally {
      if (seq === this.seq) this.loading.set(false);
    }
  }

  async loadMore(): Promise<void> {
    const cursor = this.nextCursor();
    if (!cursor || this.loadingMore()) return;
    const seq = this.seq;
    this.loadingMore.set(true);
    try {
      const res = await this.api.listAudit({ ...this.query(), before_id: cursor });
      if (seq !== this.seq) return;
      this.events.update((cur) => mergeAudit(cur, res.events ?? []));
      this.nextCursor.set(res.next_cursor || undefined);
    } catch (err) {
      if (seq === this.seq) this.error.set(err instanceof Error ? err.message : 'Failed to load more events');
    } finally {
      this.loadingMore.set(false);
    }
  }

  clearFilters(): void {
    this.hostFilter.set('');
    this.userFilter.set('');
    this.actionFilter.set('');
    this.taskFilter.set('');
    void this.reload();
  }

  /** Whether a live entry belongs in the current filtered view. */
  matches(ev: AuditEvent): boolean {
    const user = this.userFilter().trim();
    const task = this.taskFilter().trim();
    return (
      (!this.hostFilter() || ev.worker_id === this.hostFilter()) &&
      (!user || ev.user === user) &&
      (!this.actionFilter() || ev.action === this.actionFilter()) &&
      (!task || ev.task_id === task || ev.task_sid === task)
    );
  }

  private onLive(ev: AuditEvent): void {
    if (!ev?.id || !this.matches(ev)) return;
    this.events.update((cur) => mergeAudit(cur, [ev]));
  }

  openTask(ev: AuditEvent): void {
    const taskId = ev.task_id ?? '';
    const task = this.fleet.tasksById()[taskId];
    if (task) {
      this.nav.openTask(task);
      return;
    }
    // Not in the loaded fleet snapshot (e.g. an old task): narrow the log to it instead.
    // The filter field is user-facing, so it shows the sid (the API accepts either).
    this.taskFilter.set(ev.task_sid || taskId);
    void this.reload();
  }

  hostName(ev: AuditEvent): string {
    const workerId = ev.worker_id ?? '';
    const w = this.fleet.workersById()[workerId];
    return w?.name || `machine ${displayId(w?.sid || ev.worker_sid) || workerId}`;
  }

  taskLabel(ev: AuditEvent): string {
    const taskId = ev.task_id ?? '';
    const t = this.fleet.tasksById()[taskId];
    const sid = t?.sid || ev.task_sid || taskId;
    const name = t ? basenamePath(t.workdir) || t.agent : '';
    return name ? `${name} · ${displayId(sid)}` : displayId(sid);
  }

  actionLabel(action: string): string {
    return ACTION_LABELS[action] ?? action;
  }

  shortTime(iso: string): string {
    const d = new Date(iso);
    if (isNaN(d.getTime())) return '';
    const sameDay = d.toDateString() === new Date().toDateString();
    const time = d.toLocaleTimeString([], { hour12: false, hour: '2-digit', minute: '2-digit', second: '2-digit' });
    return sameDay ? time : `${d.toLocaleDateString([], { month: 'short', day: 'numeric' })} ${time.slice(0, 5)}`;
  }

  fullTime(iso: string): string {
    const d = new Date(iso);
    return isNaN(d.getTime()) ? iso : d.toLocaleString();
  }
}

/** Merges audit entries by id, newest (highest id) first. */
export function mergeAudit(existing: AuditEvent[], incoming: AuditEvent[]): AuditEvent[] {
  const byId = new Map<number, AuditEvent>();
  for (const ev of existing) byId.set(ev.id, ev);
  for (const ev of incoming) byId.set(ev.id, ev);
  return [...byId.values()].sort((a, b) => b.id - a.id);
}
