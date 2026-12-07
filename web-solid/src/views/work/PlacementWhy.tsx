import { For, Show, createMemo, createSignal } from 'solid-js';
import { useApp } from '../../core/app-context';
import type { PlacementLogEntry } from '../../core/models/syre.models';
import { Tooltip } from '../../shared/Tooltip';

export interface PlacementWhyProps {
  taskId: string;
}

/** "Why here?": where a task was placed, who decided, and how the machines compared (SYR-QY2TG). */
export function PlacementWhy(props: PlacementWhyProps) {
  const app = useApp();

  const [open, setOpen] = createSignal(false);
  const [loading, setLoading] = createSignal(false);
  const [error, setError] = createSignal('');
  const [entry, setEntry] = createSignal<PlacementLogEntry | null>(null);

  const nameOf = (id: string): string =>
    app.fleet.workers().find((w) => w.id === id)?.name ?? id;

  const summary = createMemo(() => {
    const e = entry();
    if (!e) return '';
    const who =
      e.decider === 'user'
        ? 'you'
        : e.decider === 'orchestrator'
          ? 'the Orchestrator'
          : 'the scheduler';
    const need =
      e.detail.known && e.detail.peak_mb
        ? `expected to peak at ${Math.round(e.detail.peak_mb / 1024)} GB`
        : 'no profile yet: rotated by headroom';
    const where = e.worker_id
      ? `Placed on ${nameOf(e.worker_id)} by ${who}`
      : `Queued by ${who}: no machine could take it`;
    const rules = e.detail.rules?.length
      ? ` · ${e.detail.rules.length} placement rule${e.detail.rules.length > 1 ? 's' : ''}`
      : '';
    return `${where} (${need})${rules}.`;
  });

  const toggle = async () => {
    const next = !open();
    setOpen(next);
    if (!next) return;
    setLoading(true);
    setError('');
    try {
      const { entries } = await app.api.getPlacementLog(`task:${props.taskId}`, 1);
      setEntry(entries[0] ?? null);
    } catch (e) {
      setError(e instanceof Error ? e.message : String(e));
    } finally {
      setLoading(false);
    }
  };

  return (
    <>
      <Tooltip text="Why this machine">
        <button
          type="button"
          class="sy-btn sy-btn-sm"
          data-testid="placement-why"
          aria-expanded={open() ? 'true' : 'false'}
          onClick={() => void toggle()}
        >
          Why here?
        </button>
      </Tooltip>
      <Show when={open()}>
        <div
          class="mt-1 w-full rounded-[var(--sy-radius-md)] border border-[var(--sy-hairline)] bg-[var(--sy-surface-1)] px-3 py-2 fs-12 space-y-1"
          data-testid="placement-explanation"
          role="region"
          aria-label="Placement"
        >
          <Show
            when={!error()}
            fallback={
              <p class="m-0 text-[var(--sy-red)]" role="alert">
                {error()}
              </p>
            }
          >
            <Show
              when={entry()}
              fallback={
                <p class="m-0 text-[var(--sy-text-muted)]">
                  {loading() ? 'Loading…' : 'No placement recorded for this session.'}
                </p>
              }
            >
              {(e) => (
                <>
                  <p class="m-0" data-testid="placement-summary">
                    {summary()}
                  </p>
                  <ul class="m-0 p-0 list-none space-y-0.5">
                    <For each={e().detail.ranked}>
                      {(r) => (
                        <li
                          class={[
                            'font-mono-ide fs-11',
                            {
                              'text-[var(--sy-text)]': r.ID === e().worker_id,
                              'text-[var(--sy-text-muted)]': r.ID !== e().worker_id,
                            },
                          ]}
                          data-testid="placement-candidate"
                        >
                          {nameOf(r.ID)}: {r.fits ? 'fits' : "doesn't fit"} · fit{' '}
                          {r.fit.toFixed(2)} · locality {r.locality.toFixed(2)} · free capacity{' '}
                          {r.spread.toFixed(2)}
                          {r.rule ? ` · rule ${r.rule > 0 ? '+' : ''}${r.rule}` : ''}
                          {r.weight < 1 ? ' · cooling down after a shed' : ''}
                        </li>
                      )}
                    </For>
                    <For each={e().detail.rejected ?? []}>
                      {(r) => (
                        <li
                          class="font-mono-ide fs-11 text-[var(--sy-text-muted)]"
                          data-testid="placement-rejected"
                        >
                          {r.worker_name}: ruled out ({r.reason})
                        </li>
                      )}
                    </For>
                  </ul>
                </>
              )}
            </Show>
          </Show>
        </div>
      </Show>
    </>
  );
}

export default PlacementWhy;
