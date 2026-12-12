import { For, Show, createMemo, createSignal } from 'solid-js';
import type { QuestionOption } from '../../../core/models/question.models';
import { autopilotRuleLabel, sentMessage } from '../../../core/state/questions-logic';
import { useApp } from '../../../core/app-context';
import { shortSha } from '../../../shared/digest';
import { Icon } from '../../../shared/Icon';
import { Tooltip } from '../../../shared/Tooltip';
import type { QuestionCardState } from './question-card-state';

interface QuestionReceiptProps {
  card: QuestionCardState;
}

/**
 * A question that no longer waits: what was sent (or why it closed), and, for an answer
 * that has a checkpoint, "Revert to checkpoint & re-run" with another answer.
 */
export function QuestionReceipt(props: QuestionReceiptProps) {
  const app = useApp();
  const q = () => props.card.question();
  const [confirming, setConfirming] = createSignal('');
  const [replacement, setReplacement] = createSignal('');
  const confirmOpen = () => confirming() === q().id;

  const receipt = createMemo(() => {
    const base = sentMessage(q());
    const actor = q().answer?.by?.actor;
    if ((actor === 'orchestrator' || actor === 'system') && q().delegation?.rationale) {
      return `${base}. Reason: ${q().delegation?.rationale}`;
    }
    return base;
  });
  // An automatic answer names the rule that fired; an answer of the user's has none.
  const rule = createMemo(() => {
    const actor = q().answer?.by?.actor;
    if (actor !== 'orchestrator' && actor !== 'system') return '';
    return autopilotRuleLabel(q().delegation?.rule);
  });
  const closedText = createMemo(() => {
    switch (q().status) {
      case 'canceled':
        return 'Cancelled: the turn was stopped.';
      case 'expired':
        return 'No longer needed: the agent moved on.';
      case 'dismissed':
        return 'Dismissed: not waiting on you.';
    }
    return '';
  });
  // A managed question's answer can be rolled back to its checkpoint; a permission's too,
  // once, to its Deny.
  const canRevert = createMemo(() => {
    if (props.card.pending() || !q().checkpoint_ref || !q().answer) return false;
    return q().kind === 'permission' ? !q().answer?.reverted : app.questions.canAnswer(q());
  });
  const checkpoint = createMemo(() => shortSha(q().checkpoint_sha?.trim()));

  const revert = (req: { option_id?: string; text?: string }) => {
    void app.questions.revert(q(), req).then((ok) => {
      if (!ok) return;
      setReplacement('');
      setConfirming('');
    });
  };
  const revertOptions = createMemo<QuestionOption[]>(() => {
    const options = q().options ?? [];
    if (q().kind !== 'permission') return options;
    const deny = props.card.layout().negative;
    return deny ? [deny] : [];
  });

  return (
    <Show when={!props.card.pending()}>
      <div class="sy-q-done">
        <Show
          when={q().answer}
          fallback={
            <p class="sy-q-receipt m-0" data-closed="" data-testid="question-receipt">
              {closedText()}
            </p>
          }
        >
          <p class="sy-q-receipt m-0" data-testid="question-receipt" role="status">
            <Icon name="check" size={14} class="mt-[3px] shrink-0" />
            <span>
              {receipt()}
              <Show when={rule()}>
                {(label) => (
                  <span
                    class="block fs-11.5 text-[var(--sy-text-muted)]"
                    data-testid="question-receipt-rule"
                    data-rule={q().delegation?.rule}
                  >
                    Autopilot · {label()}
                  </span>
                )}
              </Show>
            </span>
          </p>
        </Show>

        <Show when={canRevert()}>
          <div class="sy-q-note flex-col" data-testid="question-checkpoint-bar">
            <div class="flex flex-wrap items-center justify-between gap-2 w-full">
              <span>
                <Show
                  when={q().kind !== 'permission'}
                  fallback={<span class="font-medium text-[var(--sy-text)]">Undo this approval</span>}
                >
                  <span class="font-medium text-[var(--sy-text)]">Override (roll forward)</span>
                  <span> · pick an option above to send a correction note</span>
                </Show>
                <Show when={checkpoint()}>
                  {(sha) => <span class="font-mono-ide fs-11 text-[var(--sy-text-muted)]"> · checkpoint {sha()}</span>}
                </Show>
              </span>
              <Show when={!confirmOpen()}>
                <Tooltip text="Reset the checkout to the snapshot taken before this decision and re-run with another answer">
                  <button
                    type="button"
                    class="sy-btn sy-btn-sm sy-btn-soft"
                    data-testid="question-revert-open"
                    disabled={props.card.busy()}
                    onClick={() => setConfirming(q().id)}
                  >
                    <Icon name="refresh" size={12} />
                    Revert to checkpoint &amp; re-run
                  </button>
                </Tooltip>
              </Show>
            </div>
            <Show when={confirmOpen()}>
              <div
                class="w-full rounded-[var(--sy-radius-sm)] bg-[var(--sy-surface-card)] px-2.5 py-2 space-y-2"
                data-testid="question-revert-confirm"
                role="alertdialog"
                aria-label="Confirm revert to checkpoint"
              >
                <p class="m-0 fs-11.5">
                  Reset the checkout to the checkpoint
                  <Show when={checkpoint()}>
                    {(sha) => <span class="font-mono-ide text-[var(--sy-text)]"> {sha()}</span>}
                  </Show>{' '}
                  (changes made since are discarded) and re-run with:
                </p>
                <div class="flex flex-wrap gap-1.5">
                  <For each={revertOptions()}>
                    {(o) => (
                      <button
                        type="button"
                        class="sy-btn sy-btn-sm sy-btn-soft"
                        data-testid={`question-revert-option-${o.id}`}
                        disabled={props.card.busy()}
                        onClick={() => revert({ option_id: o.id })}
                      >
                        Revert &amp; pick “{o.label}”
                      </button>
                    )}
                  </For>
                  <Show when={q().kind === 'permission' && revertOptions().length === 0}>
                    <button
                      type="button"
                      class="sy-btn sy-btn-sm sy-btn-danger"
                      data-testid="question-revert-deny"
                      disabled={props.card.busy()}
                      onClick={() => revert({ text: 'Reverted auto-approval; do not run this action.' })}
                    >
                      Revert &amp; deny
                    </button>
                  </Show>
                </div>
                <Show when={q().kind !== 'permission' && (q().allow_text || !q().options?.length)}>
                  <form
                    class="flex items-center gap-1.5"
                    onSubmit={(ev) => {
                      ev.preventDefault();
                      const text = replacement().trim();
                      if (text) revert({ text });
                    }}
                  >
                    <input
                      type="text"
                      class="sy-field flex-1 min-w-0 fs-12"
                      data-testid="question-revert-input"
                      aria-label="Replacement answer"
                      placeholder="Another answer to revert and re-run with…"
                      value={replacement()}
                      onInput={(ev) => setReplacement(ev.currentTarget.value)}
                      disabled={props.card.busy()}
                    />
                    <button
                      type="submit"
                      class="sy-btn sy-btn-sm sy-btn-soft"
                      data-testid="question-revert-send"
                      disabled={!replacement().trim() || props.card.busy()}
                    >
                      Revert &amp; re-run
                    </button>
                  </form>
                </Show>
                <div class="flex justify-end">
                  <button
                    type="button"
                    class="sy-btn sy-btn-sm"
                    data-testid="question-revert-cancel"
                    onClick={() => setConfirming('')}
                  >
                    Cancel
                  </button>
                </div>
              </div>
            </Show>
          </div>
        </Show>
      </div>
    </Show>
  );
}
