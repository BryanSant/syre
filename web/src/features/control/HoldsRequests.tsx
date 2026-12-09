import { For, Show, createMemo } from 'solid-js';
import {
  type Hold,
  type UserRequest,
  actorLabel,
  resourceLabel,
  sourceLabel,
} from '../../core/models/control.models';
import { useApp } from '../../core/app-context';
import { displayId } from '../../shared/DisplayId';
import { Icon } from '../../shared/Icon';
import { Tooltip } from '../../shared/Tooltip';
import { shortWhen } from './PauseEverything';

export interface HoldsRequestsProps {
  /** Restrict to one machine; empty shows the whole fleet. */
  workerId?: string;
  class?: string;
}

/**
 * Active holds and open agent requests, fleet-wide or for one machine. Holds block
 * automatic actions on their scope until released; requests are things an agent asked
 * the user to do (mark done or decline).
 */
export function HoldsRequests(props: HoldsRequestsProps) {
  const app = useApp();

  const holds = createMemo(() => {
    const wid = props.workerId ?? '';
    return wid ? app.control.holds().filter((h) => h.worker_id === wid) : app.control.holds();
  });

  const requests = createMemo(() => {
    const wid = props.workerId ?? '';
    return wid
      ? app.control.requests().filter((r) => r.worker_id === wid)
      : app.control.requests();
  });

  const machineName = (id: string | undefined): string => {
    if (!id) return 'fleet';
    const w = app.fleet.workersById()[id];
    return w?.name || displayId(w?.sid) || id;
  };

  const scopeText = (h: Hold): string => {
    const host = machineName(h.worker_id);
    switch (h.scope_kind) {
      case 'resource':
        return `${resourceLabel(h.resource) || 'resource'} on ${host}`;
      case 'machine':
        return `machine ${host}`;
      default: {
        const t = h.task_id ? app.fleet.tasksById()[h.task_id] : undefined;
        return `session ${displayId(t?.sid) || h.task_id || h.chat_id || ''} on ${host}`.trim();
      }
    }
  };

  const actor = (h: Hold): string =>
    [actorLabel(h.cause), sourceLabel(h.cause)].filter(Boolean).join(' ');

  const resource = (r: UserRequest): string => resourceLabel(r.resource);

  return (
    <div class={['block space-y-3', props.class]}>
      <section aria-labelledby="sy-holds-heading" data-testid="holds-list">
        <h3
          id="sy-holds-heading"
          class="flex items-center gap-1.5 fs-11 font-semibold uppercase tracking-wider text-[var(--sy-text-muted)] mb-1.5"
        >
          <Icon name="lock" size={11} />
          Holds
          <span class="font-mono-ide normal-case tracking-normal">{holds().length}</span>
        </h3>
        <Show when={holds().length === 0}>
          <p class="fs-11.5 text-[var(--sy-text-muted)]">
            No holds. Automatic retries and restarts run normally.
          </p>
        </Show>
        <ul class="space-y-1.5 m-0 p-0 list-none">
          <For each={holds()} keyed={(h) => h.id}>
            {(h) => (
              <li
                class="rounded-[var(--sy-radius-md)] bg-[var(--sy-raised)] px-2.5 py-2 fs-11.5"
                data-hold={h().sid}
              >
                <div class="flex items-start gap-2">
                  <div class="flex-1 min-w-0">
                    <div class="text-[var(--sy-text)] break-words">
                      {h().summary || scopeText(h())}
                    </div>
                    <div class="fs-10.5 text-[var(--sy-text-muted)] mt-0.5">
                      {scopeText(h())} · {actor(h())} ·{' '}
                      <span class="font-mono-ide">{displayId(h().sid)}</span> ·{' '}
                      {shortWhen(h().created_at)}
                    </div>
                  </div>
                  <Tooltip text="Allow automatic actions here again">
                    <button
                      type="button"
                      class="sy-btn sy-btn-sm shrink-0"
                      data-testid={`hold-release-${h().sid}`}
                      disabled={app.control.busy.has(h().id)}
                      onClick={() => void app.control.releaseHold(h())}
                    >
                      Release
                    </button>
                  </Tooltip>
                </div>
              </li>
            )}
          </For>
        </ul>
      </section>

      <section aria-labelledby="sy-requests-heading" data-testid="requests-list">
        <h3
          id="sy-requests-heading"
          class="flex items-center gap-1.5 fs-11 font-semibold uppercase tracking-wider text-[var(--sy-text-muted)] mb-1.5"
        >
          <Icon name="hand" size={11} />
          Open requests
          <span class="font-mono-ide normal-case tracking-normal">{requests().length}</span>
        </h3>
        <Show when={requests().length === 0}>
          <p class="fs-11.5 text-[var(--sy-text-muted)]">
            No agent is waiting for you to do something.
          </p>
        </Show>
        <ul class="space-y-1.5 m-0 p-0 list-none">
          <For each={requests()} keyed={(r) => r.id}>
            {(r) => {
              const res = createMemo(() => resource(r()));
              return (
                <li
                  class="rounded-[var(--sy-radius-md)] bg-[var(--sy-amber-soft)] px-2.5 py-2 fs-11.5"
                  data-request={r().sid}
                >
                  <div class="text-[var(--sy-text)] break-words">{r().description}</div>
                  <div class="fs-10.5 text-[var(--sy-text-muted)] mt-0.5">
                    {machineName(r().worker_id)}
                    <Show when={res()}>
                      <span> · {res()}</span>
                    </Show>
                    {' '}· <span class="font-mono-ide">{displayId(r().sid)}</span> ·{' '}
                    {shortWhen(r().created_at)}
                  </div>
                  <div class="flex justify-end gap-1.5 mt-1.5">
                    <button
                      type="button"
                      class="sy-btn sy-btn-sm"
                      data-testid={`request-decline-${r().sid}`}
                      disabled={app.control.busy.has(r().id)}
                      onClick={() => void app.control.resolveRequest(r(), 'declined')}
                    >
                      Decline
                    </button>
                    <Tooltip text="Tell the agent it is done so it continues">
                      <button
                        type="button"
                        class="sy-btn sy-btn-sm sy-btn-soft"
                        data-testid={`request-done-${r().sid}`}
                        disabled={app.control.busy.has(r().id)}
                        onClick={() => void app.control.resolveRequest(r(), 'done')}
                      >
                        <Icon name="check" size={11} />
                        Mark done
                      </button>
                    </Tooltip>
                  </div>
                </li>
              );
            }}
          </For>
        </ul>
      </section>
    </div>
  );
}

export default HoldsRequests;
