import { For, Show, createMemo } from 'solid-js';
import {
  type ActionActorBadge,
  type ActionActorKind,
  type FleetEvent,
  actionActorBadge,
  directiveUndoId,
  sourceLabel,
} from '../../core/models/control.models';
import { useApp } from '../../core/app-context';
import { displayId } from '../../shared/DisplayId';
import { Tooltip } from '../../shared/Tooltip';
import { shortWhen } from './PauseEverything';

const KIND_LABELS: Record<string, string> = {
  action: 'Action',
  hold: 'Hold',
  request: 'Request',
  veto: 'Veto',
  override: 'Override',
  notice: 'Told agent',
  status: 'Status',
  directive: 'Directive',
  question: 'Decision',
  pulse: 'Pulse',
};

const ACTOR_BADGE_CLASSES: Record<ActionActorKind, string> = {
  you: 'bg-[var(--sy-green-soft)] text-[var(--sy-green)]',
  auto: 'bg-[var(--sy-amber-soft)] text-[var(--sy-amber)]',
  autopilot: 'bg-[var(--sy-violet-soft)] text-[var(--sy-violet)]',
  orchestrator: 'bg-[var(--sy-blue-soft)] text-[var(--sy-blue)]',
  agent: 'bg-[var(--sy-raised)] text-[var(--sy-text-secondary)]',
};

function actorSourceText(ev: FleetEvent, badge: ActionActorBadge): string {
  const src = (ev.cause?.source ?? '').toLowerCase();
  if (!src) return '';
  if (badge.kind === 'autopilot' && (src === 'autopilot' || src === 'auto-delegate')) return '';
  if (badge.kind === 'orchestrator' && src === 'orchestrator') return '';
  return sourceLabel(ev.cause);
}

function fullTime(iso: string): string {
  const d = new Date(iso);
  return isNaN(d.getTime()) ? iso : d.toLocaleString();
}

export interface ActionsTimelineProps {
  /** Restrict to one machine; empty shows the whole fleet. */
  workerId?: string;
  limit?: number;
  class?: string;
}

/**
 * Actions timeline: attributable history of actions taken across the fleet by you,
 * Auto (90s permission approval / system), Autopilot, and Orchestrator, with one-click
 * undo/override controls.
 */
export function ActionsTimeline(props: ActionsTimelineProps) {
  const app = useApp();

  const events = createMemo(() => {
    const wid = props.workerId ?? '';
    const list = wid
      ? app.control.events().filter((e) => e.worker_id === wid)
      : app.control.events();
    const n = props.limit ?? 0;
    return n > 0 ? list.slice(0, n) : list;
  });

  const machine = (ev: FleetEvent): string => {
    if (!ev.worker_id || props.workerId) return '';
    const w = app.fleet.workersById()[ev.worker_id];
    return w?.name || displayId(w?.sid) || '';
  };

  const taskSid = (ev: FleetEvent): string =>
    ev.task_id ? app.fleet.tasksById()[ev.task_id]?.sid || '' : '';

  const chatSid = (ev: FleetEvent): string =>
    ev.chat_id ? app.orchestrator.sessions().find((s) => s.id === ev.chat_id)?.sid || '' : '';

  const openTask = (ev: FleetEvent) => {
    const t = ev.task_id ? app.fleet.tasksById()[ev.task_id] : undefined;
    if (t) app.sessionNav.openTask(t);
  };

  const openChat = (ev: FleetEvent) => {
    if (ev.chat_id) app.sessionNav.openChat(ev.chat_id);
  };

  const undo = async (id: string) => {
    try {
      await app.fleet.endDirective(id);
    } catch {
      // The directive stays; the user can end it from the machine view.
    }
  };

  return (
    <section
      class={['block', props.class]}
      aria-labelledby="sy-actions-heading"
      data-testid="actions-timeline"
    >
      <h3
        id="sy-actions-heading"
        class="fs-11 font-semibold uppercase tracking-wider text-[var(--sy-text-muted)] mb-1.5"
      >
        Actions
      </h3>
      <Show when={events().length === 0}>
        <p class="fs-11.5 text-[var(--sy-text-muted)]">
          Nothing yet. Actions by you, Auto, Autopilot, and Orchestrator show up here.
        </p>
      </Show>
      <ol class="space-y-1 m-0 p-0 list-none">
        <For each={events()} keyed={(ev) => ev.id}>
          {(ev) => {
            const badge = createMemo(() => actionActorBadge(ev().cause));
            const src = createMemo(() => actorSourceText(ev(), badge()));
            const undoId = createMemo(() => directiveUndoId(ev(), app.fleet.directives()));
            const m = createMemo(() => machine(ev()));
            const tSid = createMemo(() => taskSid(ev()));
            const cSid = createMemo(() => chatSid(ev()));

            return (
              <li
                class="flex gap-2 rounded-[var(--sy-radius-sm)] px-1.5 py-1.5 hover:bg-white/[0.03] fs-11.5"
                data-event={ev().id}
                data-kind={ev().kind}
                data-actor={badge().kind}
              >
                <Tooltip text={fullTime(ev().created_at)}>
                  <time
                    class="font-mono-ide fs-10 text-[var(--sy-text-muted)] w-[38px] shrink-0 pt-0.5"
                    datetime={ev().created_at}
                  >
                    {shortWhen(ev().created_at)}
                  </time>
                </Tooltip>
                <div class="flex-1 min-w-0">
                  <div
                    class={[
                      'break-words',
                      {
                        'text-[var(--sy-text)]': badge().kind === 'you',
                        'text-[var(--sy-text-secondary)]': badge().kind !== 'you',
                      },
                    ]}
                  >
                    {ev().summary || ev().action || ev().kind}
                  </div>
                  <div class="flex flex-wrap items-center gap-x-1.5 gap-y-0.5 fs-10 text-[var(--sy-text-muted)] mt-0.5">
                    <span
                      class={[
                        'inline-flex items-center rounded-full px-1.5 py-px font-medium',
                        ACTOR_BADGE_CLASSES[badge().kind],
                      ]}
                      data-testid="action-actor-badge"
                      data-actor={badge().kind}
                    >
                      {badge().label}
                    </span>
                    <span class="rounded px-1 bg-[var(--sy-raised)]">
                      {KIND_LABELS[ev().kind] ?? ev().kind}
                    </span>
                    <Show when={src()}>
                      <span>{src()}</span>
                    </Show>
                    <Show when={ev().cause.confidence && ev().cause.confidence !== 'certain'}>
                      <Tooltip text={`Attribution confidence: ${ev().cause.confidence}`}>
                        <span>· {ev().cause.confidence}</span>
                      </Tooltip>
                    </Show>
                    <Show when={m()}>
                      {(name) => <span>· {name()}</span>}
                    </Show>
                    <Show when={tSid()}>
                      {(sid) => (
                        <button
                          type="button"
                          class="font-mono-ide text-[var(--sy-blue)] hover:opacity-80 underline underline-offset-2 cursor-pointer"
                          onClick={() => openTask(ev())}
                          aria-label={`Open task ${displayId(sid())}`}
                        >
                          {displayId(sid())}
                        </button>
                      )}
                    </Show>
                    <Show when={cSid()}>
                      {(sid) => (
                        <button
                          type="button"
                          class="font-mono-ide text-[var(--sy-blue)] hover:opacity-80 underline underline-offset-2 cursor-pointer"
                          onClick={() => openChat(ev())}
                          aria-label={`Open chat ${displayId(sid())}`}
                        >
                          {displayId(sid())}
                        </button>
                      )}
                    </Show>
                    <Show when={undoId()}>
                      {(id) => (
                        <button
                          type="button"
                          class="sy-btn sy-btn-sm !h-[max(1.25rem,var(--sy-hit))] !px-1.5"
                          data-testid="directive-undo"
                          onClick={() => void undo(id())}
                        >
                          Undo
                        </button>
                      )}
                    </Show>
                  </div>
                </div>
              </li>
            );
          }}
        </For>
      </ol>
      <Show when={app.control.eventsCursor() && !props.workerId}>
        <button
          type="button"
          class="sy-btn sy-btn-sm w-full mt-2"
          onClick={() => void app.control.loadOlderEvents()}
        >
          Load older
        </button>
      </Show>
    </section>
  );
}

export default ActionsTimeline;
