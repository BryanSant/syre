import { For, Show, createMemo, createSignal } from 'solid-js';
import type { QuestionView } from '../../core/models/question.models';
import type { DecisionGroup as DecisionGroupModel } from '../../core/state/decisions.store';
import { useApp } from '../../core/app-context';
import { Tooltip } from '../../shared/Tooltip';
import { DecisionItem } from './DecisionItem';

export interface DecisionGroupProps {
  group: DecisionGroupModel;
  class?: string;
}

/**
 * A compact cross-session group of 2+ open Decision cards that share a group_key or
 * referenced issue SID, with bulk "Answer all" and "Dismiss all" actions.
 */
export function DecisionGroup(props: DecisionGroupProps) {
  const app = useApp();

  const [answering, setAnswering] = createSignal(false);
  const [replyText, setReplyText] = createSignal('');
  const [submitting, setSubmitting] = createSignal(false);

  const groupQuestions = createMemo<QuestionView[]>(() =>
    props.group.entries
      .map((e) => e.question)
      .filter((q): q is QuestionView => !!q),
  );

  const busy = createMemo(
    () => submitting() || groupQuestions().some((q) => app.questions.busy.has(q.id)),
  );

  const toggleAnswer = () => {
    const next = !answering();
    setAnswering(next);
    if (!next) setReplyText('');
  };

  const cancelAnswer = (ev?: Event) => {
    ev?.stopPropagation();
    setAnswering(false);
    setReplyText('');
  };

  const submitAnswer = async (ev: Event) => {
    ev.preventDefault();
    const text = replyText().trim();
    if (!text || busy()) return;
    setSubmitting(true);
    try {
      const count = await app.questions.answerMany(groupQuestions(), text);
      if (count > 0) {
        setReplyText('');
        setAnswering(false);
      }
    } finally {
      setSubmitting(false);
    }
  };

  const dismissAll = async () => {
    if (busy()) return;
    setSubmitting(true);
    try {
      await app.questions.dismissMany(groupQuestions());
    } finally {
      setSubmitting(false);
    }
  };

  return (
    <section
      class={[
        'block rounded-[var(--sy-radius-md)] border border-[var(--sy-hairline)] bg-[var(--sy-raised)] p-1.5 space-y-1.5',
        props.class,
      ]}
      data-testid="decision-group"
      data-group-key={props.group.groupKey}
      aria-label={`${props.group.label} (${props.group.entries.length})`}
    >
      <header
        class="flex flex-wrap items-center gap-x-1.5 gap-y-1 px-1.5 pt-0.5 min-w-0"
        data-testid="decision-group-header"
      >
        <Tooltip text={props.group.label}>
          <span class="font-mono-ide fs-11 font-medium text-[var(--sy-text-secondary)] truncate min-w-0">
            {props.group.label}
          </span>
        </Tooltip>
        <span
          class="shrink-0 px-1.5 py-0.5 rounded fs-10 font-mono-ide bg-[var(--sy-amber-soft)] text-[var(--sy-amber)]"
          data-testid="decision-group-count"
        >
          {props.group.entries.length}
        </span>
        <span class="flex-1" />
        <button
          type="button"
          class="sy-btn sy-btn-sm shrink-0 text-[var(--sy-blue)]"
          data-testid="decision-group-answer-all"
          disabled={busy()}
          aria-expanded={answering() ? 'true' : 'false'}
          onClick={toggleAnswer}
        >
          Answer all
        </button>
        <Show when={props.group.dismissibleCount > 0}>
          <Tooltip text="Dismiss all dismissible cards in this group without messaging the agents">
            <button
              type="button"
              class="sy-btn sy-btn-sm shrink-0"
              data-testid="decision-group-dismiss-all"
              disabled={busy()}
              onClick={() => void dismissAll()}
            >
              Dismiss all
            </button>
          </Tooltip>
        </Show>
      </header>

      <Show when={answering()}>
        <form
          class="flex items-center gap-1.5 px-1"
          data-testid="decision-group-answer-form"
          onSubmit={(ev) => void submitAnswer(ev)}
        >
          <input
            type="text"
            class="sy-field flex-1 min-w-0 fs-12"
            data-testid="decision-group-answer-input"
            placeholder={`Reply to all ${props.group.entries.length}…`}
            aria-label={`Reply to all ${props.group.entries.length} questions in ${props.group.label}`}
            value={replyText()}
            disabled={busy()}
            onInput={(ev) => setReplyText(ev.currentTarget.value)}
            onKeyDown={(ev) => {
              if (ev.key === 'Escape') cancelAnswer(ev);
            }}
          />
          <button
            type="submit"
            class="sy-btn sy-btn-primary sy-btn-sm shrink-0"
            data-testid="decision-group-answer-send"
            disabled={busy() || !replyText().trim()}
          >
            Send
          </button>
          <button
            type="button"
            class="sy-btn sy-btn-sm shrink-0"
            data-testid="decision-group-answer-cancel"
            disabled={busy()}
            onClick={() => cancelAnswer()}
          >
            Cancel
          </button>
        </form>
      </Show>

      <ul class="m-0 p-0 list-none space-y-1">
        <For each={props.group.entries} keyed={(e) => e.key}>
          {(e) => (
            <li>
              <DecisionItem entry={e()} />
            </li>
          )}
        </For>
      </ul>
    </section>
  );
}

export default DecisionGroup;
