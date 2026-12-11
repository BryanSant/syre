import { For, Show } from 'solid-js';
import { useApp } from '../../core/app-context';
import { DecisionItem } from './DecisionItem';

/**
 * The Decisions dialog's left pane: everything that waits, grouped by project (and
 * "Outside Syre" for sessions Syre only observes), oldest first, with the decision the
 * detail pane shows marked. At its foot, when two or more confirms wait: "Go ahead on all
 * N confirms…", which asks before it sends anything.
 */
export function DecisionQueue(props: { class?: string }) {
  const app = useApp();
  const batch = () => app.decisions.confirmBatch().length;

  return (
    <nav class={['sy-decisions-queue', props.class]} aria-label="Waiting decisions" data-testid="decisions-queue">
      <div class="sy-decisions-queue-list">
        <For
          each={app.decisions.sections()}
          keyed={(s) => s.label}
          fallback={<p class="m-0 px-3 py-3 fs-12.5 text-[var(--sy-text-muted)]">Nothing is waiting.</p>}
        >
          {(section) => (
            <section data-testid="decisions-section" data-section={section().label}>
              <h3 class="sy-dec-section">
                <span class="truncate">{section().label}</span>
                <span aria-label={`${section().entries.length} waiting`}>{section().entries.length}</span>
              </h3>
              <ul class="m-0 p-0 list-none">
                <For each={section().entries} keyed={(e) => e.key}>
                  {(e) => (
                    <li>
                      <DecisionItem
                        entry={e()}
                        current={!app.decisions.batchOpen() && e().key === app.decisions.currentKey()}
                        onSelect={(entry) => app.decisions.go(entry.key)}
                      />
                    </li>
                  )}
                </For>
              </ul>
            </section>
          )}
        </For>
      </div>
      <Show when={batch() >= 2}>
        <div class="sy-decisions-queue-foot">
          <button
            type="button"
            class="sy-btn sy-btn-soft w-full"
            data-testid="decisions-batch-open"
            aria-pressed={app.decisions.batchOpen() ? 'true' : 'false'}
            onClick={() => app.decisions.openBatch()}
          >
            Go ahead on all {batch()} confirms…
          </button>
        </div>
      </Show>
    </nav>
  );
}

export default DecisionQueue;
