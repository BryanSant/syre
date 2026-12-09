import { For, Show, createMemo, createSignal, flush, onSettled, untrack } from 'solid-js';
import { useApp } from '../core/app-context';
import { displayId } from '../core/models/issue-label';
import type { AuditEvent, AuditQuery } from '../core/models/syre.models';
import { basename } from '../shared/path';
import { policyChangeLines } from '../features/policy/machine-policy';
import { Tooltip } from '../shared/Tooltip';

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

const ACTION_LABELS: Record<string, string> = Object.fromEntries(
  AUDIT_ACTIONS.map((a) => [a.id, a.label]),
);

/** Identities that are not people but appear as audit users. */
const BUILTIN_USERS = ['token', 'mcp', 'orchestrator'];

/** Merges audit entries by id, newest (highest id) first. */
export function mergeAudit(existing: AuditEvent[], incoming: AuditEvent[]): AuditEvent[] {
  const byId = new Map<number, AuditEvent>();
  for (const ev of existing) byId.set(ev.id, ev);
  for (const ev of incoming) byId.set(ev.id, ev);
  return [...byId.values()].sort((a, b) => b.id - a.id);
}

function actionLabel(action: string): string {
  return ACTION_LABELS[action] ?? action;
}

function shortTime(iso: string): string {
  const d = new Date(iso);
  if (isNaN(d.getTime())) return '';
  const sameDay = d.toDateString() === new Date().toDateString();
  const time = d.toLocaleTimeString([], {
    hour12: false,
    hour: '2-digit',
    minute: '2-digit',
    second: '2-digit',
  });
  return sameDay
    ? time
    : `${d.toLocaleDateString([], { month: 'short', day: 'numeric' })} ${time.slice(0, 5)}`;
}

function fullTime(iso: string): string {
  const d = new Date(iso);
  return isNaN(d.getTime()) ? iso : d.toLocaleString();
}

export interface AuditLogProps {
  class?: string;
}

/**
 * Fleet-wide operator audit log (SYR-WP2A5): who took control, steered, canceled,
 * committed, removed a host or changed settings, when, and on which host/task.
 * Lives in the right Inspector so task links open tabs beside it.
 */
export function AuditLog(props: AuditLogProps) {
  const app = useApp();

  const [hostFilter, setHostFilter] = createSignal('');
  const [userFilter, setUserFilter] = createSignal('');
  const [actionFilter, setActionFilter] = createSignal('');
  const [taskFilter, setTaskFilter] = createSignal('');

  const [events, setEvents] = createSignal<AuditEvent[]>([]);
  const [nextCursor, setNextCursor] = createSignal<number | undefined>(undefined);
  const [loading, setLoading] = createSignal(false);
  const [loadingMore, setLoadingMore] = createSignal(false);
  const [error, setError] = createSignal('');

  /** Increments per reload so a slow, superseded response is dropped. */
  let seq = 0;

  const hosts = createMemo(() =>
    [...app.fleet.workers()].sort((a, b) => (a.name || a.id).localeCompare(b.name || b.id)),
  );

  const knownUsers = createMemo(() => {
    const set = new Set<string>(BUILTIN_USERS);
    for (const ev of events()) set.add(ev.user);
    return [...set].sort();
  });

  const hasFilters = createMemo(
    () => !!(hostFilter() || userFilter().trim() || actionFilter() || taskFilter().trim()),
  );

  const statusText = createMemo(() => {
    if (loading()) return 'Loading audit log…';
    const n = events().length;
    const more = nextCursor() ? '+' : '';
    return `${n}${more} event${n === 1 && !more ? '' : 's'}`;
  });

  function query(): AuditQuery {
    return {
      worker_id: hostFilter() || undefined,
      user: userFilter().trim() || undefined,
      action: actionFilter() || undefined,
      task_id: taskFilter().trim() || undefined,
      limit: AUDIT_PAGE_SIZE,
    };
  }

  function matches(ev: AuditEvent): boolean {
    const user = userFilter().trim();
    const task = taskFilter().trim();
    return (
      (!hostFilter() || ev.worker_id === hostFilter()) &&
      (!user || ev.user === user) &&
      (!actionFilter() || ev.action === actionFilter()) &&
      (!task || ev.task_id === task || ev.task_sid === task)
    );
  }

  async function reload(): Promise<void> {
    const mySeq = ++seq;
    setLoading(true);
    setError('');
    try {
      const res = await app.api.listAudit(query());
      if (mySeq !== seq) return;
      setEvents(res.events ?? []);
      setNextCursor(res.next_cursor || undefined);
    } catch (err) {
      if (mySeq !== seq) return;
      setEvents([]);
      setNextCursor(undefined);
      setError(err instanceof Error ? err.message : 'Failed to load the audit log');
    } finally {
      if (mySeq === seq) setLoading(false);
    }
  }

  async function loadMore(): Promise<void> {
    const cursor = nextCursor();
    if (!cursor || loadingMore()) return;
    const mySeq = seq;
    setLoadingMore(true);
    try {
      const res = await app.api.listAudit({ ...query(), before_id: cursor });
      if (mySeq !== seq) return;
      setEvents((cur) => mergeAudit(cur, res.events ?? []));
      setNextCursor(res.next_cursor || undefined);
    } catch (err) {
      if (mySeq === seq) {
        setError(err instanceof Error ? err.message : 'Failed to load more events');
      }
    } finally {
      setLoadingMore(false);
    }
  }

  function clearFilters(): void {
    setHostFilter('');
    setUserFilter('');
    setActionFilter('');
    setTaskFilter('');
    flush();
    void reload();
  }

  function openTask(ev: AuditEvent): void {
    const taskId = ev.task_id ?? '';
    const task = app.fleet.tasksById()[taskId];
    if (task) {
      app.sessionNav.openTask(task);
      return;
    }
    // Not in the loaded fleet snapshot (e.g. an old task): narrow the log to it instead.
    // The filter field is user-facing, so it shows the sid (the API accepts either).
    setTaskFilter(ev.task_sid || taskId);
    flush();
    void reload();
  }

  function hostName(ev: AuditEvent): string {
    const workerId = ev.worker_id ?? '';
    const w = app.fleet.workersById()[workerId];
    return w?.name || `machine ${displayId(w?.sid || ev.worker_sid) || workerId}`;
  }

  function taskLabel(ev: AuditEvent): string {
    const taskId = ev.task_id ?? '';
    const t = app.fleet.tasksById()[taskId];
    const sid = t?.sid || ev.task_sid || taskId;
    const name = t ? basename(t.workdir) || t.agent : '';
    return name ? `${name} · ${displayId(sid)}` : displayId(sid);
  }

  function onLive(ev: AuditEvent): void {
    if (!ev?.id || !untrack(() => matches(ev))) return;
    setEvents((cur) => mergeAudit(cur, [ev]));
  }

  onSettled(() => {
    void reload();
    const unsub = app.audit.subscribe(onLive);
    return () => {
      unsub();
    };
  });

  return (
    <div class={['flex flex-col min-h-0 h-full', props.class]} data-testid="audit-log">
      <form
        role="search"
        aria-label="Filter audit log"
        onSubmit={(e) => {
          e.preventDefault();
          flush();
          void reload();
        }}
        class="shrink-0 grid grid-cols-2 gap-2.5 px-4 pt-1.5 pb-3 fs-11.5"
      >
        <div>
          <label for="audit-filter-host" class="block fs-11 text-[var(--sy-text-muted)] mb-1">
            Host
          </label>
          <select
            id="audit-filter-host"
            name="host"
            value={hostFilter()}
            onChange={(e) => {
              setHostFilter(e.currentTarget.value);
              flush();
              void reload();
            }}
            class="sy-field sy-field-sm w-full"
          >
            <option value="">All hosts</option>
            <For each={hosts()}>
              {(w) => <option value={w.id}>{w.name}</option>}
            </For>
          </select>
        </div>

        <div>
          <label for="audit-filter-action" class="block fs-11 text-[var(--sy-text-muted)] mb-1">
            Action
          </label>
          <select
            id="audit-filter-action"
            name="action"
            value={actionFilter()}
            onChange={(e) => {
              setActionFilter(e.currentTarget.value);
              flush();
              void reload();
            }}
            class="sy-field sy-field-sm w-full"
          >
            <option value="">All actions</option>
            <For each={AUDIT_ACTIONS}>
              {(a) => <option value={a.id}>{a.label}</option>}
            </For>
          </select>
        </div>

        <div>
          <label for="audit-filter-user" class="block fs-11 text-[var(--sy-text-muted)] mb-1">
            User
          </label>
          <input
            id="audit-filter-user"
            name="user"
            type="text"
            list="audit-user-options"
            autocomplete="off"
            placeholder="Any user"
            value={userFilter()}
            onInput={(e) => setUserFilter(e.currentTarget.value)}
            onChange={() => {
              flush();
              void reload();
            }}
            class="sy-field sy-field-sm w-full"
          />
          <datalist id="audit-user-options">
            <For each={knownUsers()}>
              {(u) => <option value={u} />}
            </For>
          </datalist>
        </div>

        <div>
          <label for="audit-filter-task" class="block fs-11 text-[var(--sy-text-muted)] mb-1">
            Task ID
          </label>
          <input
            id="audit-filter-task"
            name="task"
            type="text"
            autocomplete="off"
            placeholder="Any task"
            value={taskFilter()}
            onInput={(e) => setTaskFilter(e.currentTarget.value)}
            onChange={() => {
              flush();
              void reload();
            }}
            class="sy-field sy-field-sm w-full font-mono-ide"
          />
        </div>

        <div class="col-span-2 flex items-center justify-between pt-0.5">
          <span class="fs-10 text-[var(--sy-text-muted)]" role="status" aria-live="polite">
            {statusText()}
          </span>
          <Show when={hasFilters()}>
            <button type="button" onClick={clearFilters} class="sy-btn sy-btn-sm">
              Clear filters
            </button>
          </Show>
          <button type="submit" class="sy-sr-only">
            Apply filters
          </button>
        </div>
      </form>

      <div class="flex-1 min-h-0 overflow-y-auto">
        <Show when={error()}>
          {(err) => (
            <div
              role="alert"
              class="m-3 rounded-md bg-[var(--sy-red-soft)] px-3 py-2.5 fs-11 text-[var(--sy-red)]"
            >
              {err()}
            </div>
          )}
        </Show>

        <Show when={!loading() && events().length === 0 && !error()}>
          <div class="px-4 py-3 fs-11.5 text-[var(--sy-text-muted)]">
            {hasFilters()
              ? 'No audit events match these filters.'
              : 'No operator actions recorded yet.'}
          </div>
        </Show>

        <Show when={events().length > 0}>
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
                <th scope="col" class="px-3 py-2 font-medium">
                  Time
                </th>
                <th scope="col" class="px-1.5 py-2 font-medium">
                  User
                </th>
                <th scope="col" class="px-1.5 py-2 font-medium">
                  Action
                </th>
                <th scope="col" class="px-3 py-2 font-medium">
                  Host / Task
                </th>
              </tr>
            </thead>
            <tbody>
              <For each={events()} keyed={(ev) => ev.id}>
                {(ev) => (
                  <tr
                    class="align-top border-t border-white/[0.04] hover:bg-white/[0.03]"
                    data-audit-id={ev().id}
                  >
                    <td class="px-3 py-2 font-mono-ide fs-10 text-[var(--sy-text-muted)]">
                      <Tooltip text={fullTime(ev().created_at)}>
                        <time datetime={ev().created_at}>{shortTime(ev().created_at)}</time>
                      </Tooltip>
                    </td>
                    <td class="px-1.5 py-2 text-[var(--sy-text)] truncate">
                      <Tooltip
                        text={ev().user + (ev().source ? ` via ${ev().source}` : '')}
                        triggerClass="block truncate"
                      >
                        <span class="truncate">{app.people.nameOf(ev().user)}</span>
                      </Tooltip>
                    </td>
                    <td class="px-1.5 py-2">
                      <div class="font-medium text-[var(--sy-amber)] truncate">
                        {actionLabel(ev().action)}
                      </div>
                      <Show when={ev().action === 'machine.policy'}>
                        <For each={policyChangeLines(ev().meta_json)}>
                          {(line) => (
                            <div
                              class="fs-10 text-[var(--sy-text)] break-words"
                              data-testid="audit-policy-change"
                            >
                              {line}
                            </div>
                          )}
                        </For>
                      </Show>
                      <Show when={ev().message}>
                        {(msg) => (
                          <Tooltip text={msg()} triggerClass="block">
                            <div class="fs-10 text-[var(--sy-text-muted)] break-words line-clamp-2">
                              {msg()}
                            </div>
                          </Tooltip>
                        )}
                      </Show>
                    </td>
                    <td class="px-3 py-2 min-w-0">
                      <Show when={ev().worker_id}>
                        <Tooltip text={ev().worker_sid || ev().worker_id} triggerClass="block truncate">
                          <div class="truncate text-[var(--sy-text)]">{hostName(ev())}</div>
                        </Tooltip>
                      </Show>
                      <Show when={ev().task_id}>
                        <Tooltip text={ev().task_sid || ev().task_id} triggerClass="block max-w-full">
                          <button
                            type="button"
                            onClick={() => openTask(ev())}
                            aria-label={`Open task ${taskLabel(ev())}`}
                            class="max-w-full truncate font-mono-ide fs-10 text-[#7aa2d6] hover:text-[#a8c6ee] underline underline-offset-2 cursor-pointer focus-visible:outline-none focus-visible:bg-[var(--sy-focus-bg)] rounded-sm"
                          >
                            {taskLabel(ev())}
                          </button>
                        </Tooltip>
                      </Show>
                      <Show when={!ev().worker_id && !ev().task_id}>
                        <span class="fs-10 text-[var(--sy-text-muted)]">fleet</span>
                      </Show>
                    </td>
                  </tr>
                )}
              </For>
            </tbody>
          </table>
        </Show>

        <Show when={nextCursor()}>
          <div class="px-4 pb-4 pt-2">
            <button
              type="button"
              onClick={() => void loadMore()}
              disabled={loadingMore()}
              class="sy-btn sy-btn-sm w-full"
            >
              {loadingMore() ? 'Loading…' : 'Load older events'}
            </button>
          </div>
        </Show>
      </div>
    </div>
  );
}

export default AuditLog;
