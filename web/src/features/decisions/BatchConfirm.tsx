import { For, Show, createMemo, createSignal } from 'solid-js';
import type { QuestionView } from '../../core/models/question.models';
import type { ConfirmBatchResult } from '../../core/state/decisions.store';
import { useApp } from '../../core/app-context';
import { askerName } from '../questions/question-shape';
import '../questions/QuestionCard.css';

/**
 * "Go ahead on all N confirms": lists every confirm it would answer, one line each with a
 * checkbox to leave it out, and sends nothing until asked. The answers then go one by one
 * through the same path as a click on "Go ahead", and it says which ones failed. A question
 * from a session Syre only observes is never in the list: answering it adopts the session.
 */
export function BatchConfirm() {
  const app = useApp();
  const [left, setLeft] = createSignal<ReadonlySet<string>>(new Set());
  const [sending, setSending] = createSignal<QuestionView[] | null>(null);
  const [result, setResult] = createSignal<ConfirmBatchResult | null>(null);

  /** While sending, the list as it was: an answered question leaves the live one. */
  const list = createMemo(() => sending() ?? app.decisions.confirmBatch());
  const chosen = createMemo(() => list().filter((q) => !left().has(q.id)));

  const toggle = (id: string, on: boolean) =>
    setLeft((cur) => {
      const next = new Set(cur);
      if (on) next.delete(id);
      else next.add(id);
      return next;
    });

  const send = async () => {
    const questions = chosen();
    if (questions.length === 0 || sending()) return;
    setSending(app.decisions.confirmBatch());
    try {
      setResult(await app.decisions.goAheadOnAll(questions));
    } finally {
      setSending(null);
    }
  };

  const where = (q: QuestionView) => [askerName(q), q.project_name, q.machine_name].filter(Boolean).join(' · ');

  return (
    <section class="sy-q" data-layout="detail" data-testid="decisions-batch" aria-labelledby="sy-decisions-batch-title">
      <Show
        when={result()}
        fallback={
          <>
            <div class="sy-q-scroll">
              <header class="sy-q-meta">
                <span class="sy-q-chip" data-kind="confirm">
                  Confirm
                </span>
                <span class="sy-q-meta-text">Nothing is sent until you say so</span>
              </header>
              <h2 class="sy-q-ask" id="sy-decisions-batch-title">
                Go ahead on {chosen().length} confirm{chosen().length === 1 ? '' : 's'}?
              </h2>
              <p class="m-0 fs-13 text-[var(--sy-text-secondary)]">
                Each agent is told to go ahead with what it proposed. Untick one to leave it waiting.
              </p>
              <ul class="sy-batch-list" data-testid="batch-list">
                <For each={list()} keyed={(q) => q.id}>
                  {(q) => (
                    <li>
                      <label class="sy-batch-row" data-testid="batch-row" data-question={q().sid}>
                        <input
                          type="checkbox"
                          class="sy-batch-check"
                          data-testid={`batch-check-${q().sid}`}
                          checked={!left().has(q().id)}
                          disabled={!!sending()}
                          onChange={(ev) => toggle(q().id, ev.currentTarget.checked)}
                        />
                        <span class="flex-1 min-w-0">
                          <span class="block truncate text-[var(--sy-text)]">{q().prompt}</span>
                          <span class="block truncate fs-11.5 text-[var(--sy-text-secondary)]">{where(q())}</span>
                        </span>
                      </label>
                    </li>
                  )}
                </For>
              </ul>
            </div>
            <div class="sy-q-act">
              <div class="sy-q-row">
                <button
                  type="button"
                  class="sy-btn sy-btn-primary sy-q-btn"
                  data-testid="batch-send"
                  disabled={chosen().length === 0 || !!sending()}
                  onClick={() => void send()}
                >
                  {sending() ? 'Sending…' : `Go ahead on ${chosen().length}`}
                </button>
                <button
                  type="button"
                  class="sy-btn sy-btn-soft sy-q-btn"
                  data-testid="batch-cancel"
                  disabled={!!sending()}
                  onClick={() => app.decisions.closeBatch()}
                >
                  Cancel
                </button>
              </div>
            </div>
          </>
        }
      >
        {(r) => (
          <>
            <div class="sy-q-scroll" role="status" data-testid="batch-result">
              <h2 class="sy-q-ask" id="sy-decisions-batch-title">
                {r().failed.length === 0
                  ? `Told ${r().sent.length} agent${r().sent.length === 1 ? '' : 's'} to go ahead`
                  : `${r().sent.length} sent, ${r().failed.length} not sent`}
              </h2>
              <Show when={r().failed.length > 0}>
                <p class="m-0 fs-13 text-[var(--sy-text-secondary)]">
                  These are still waiting. Open one to answer it by hand.
                </p>
                <ul class="sy-batch-list" data-testid="batch-failed">
                  <For each={r().failed} keyed={(f) => f.question.id}>
                    {(f) => (
                      <li class="sy-batch-row" data-question={f().question.sid}>
                        <span class="flex-1 min-w-0">
                          <span class="block truncate text-[var(--sy-text)]">{f().question.prompt}</span>
                          <span class="block fs-11.5 text-[var(--sy-red)]">{f().error}</span>
                        </span>
                      </li>
                    )}
                  </For>
                </ul>
              </Show>
            </div>
            <div class="sy-q-act">
              <div class="sy-q-row">
                <button
                  type="button"
                  class="sy-btn sy-btn-primary sy-q-btn"
                  data-testid="batch-done"
                  onClick={() => app.decisions.closeBatch()}
                >
                  Done
                </button>
              </div>
            </div>
          </>
        )}
      </Show>
    </section>
  );
}

export default BatchConfirm;
