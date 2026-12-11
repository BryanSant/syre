import { Show, createMemo } from 'solid-js';
import type { JSX } from '@solidjs/web';
import { useApp } from '../../../core/app-context';
import { displayId } from '../../../shared/DisplayId';
import { Tooltip } from '../../../shared/Tooltip';
import { ELEVATED_STAKES_HINT, askKindLabel, askerName, spokenDuration } from '../question-shape';
import type { QuestionCardState } from './question-card-state';

interface QuestionHeaderProps {
  card: QuestionCardState;
  /** At the right of the row: the dialog's "2 of 7". */
  trailing?: JSX.Element;
}

/**
 * The card's first row: the kind of ask as a chip, then who asks, in which session, for
 * which project, on which machine, and how long it has waited.
 */
export function QuestionHeader(props: QuestionHeaderProps) {
  const app = useApp();
  const q = () => props.card.question();
  const session = createMemo(() => q().chat_title || q().task_title || '');
  const sid = createMemo(() => q().chat_sid || q().task_sid || '');
  const waitedMs = createMemo(() => {
    const since = Date.parse(q().blocked_since);
    return Number.isNaN(since) ? -1 : Math.max(0, app.questions.now() - since);
  });

  return (
    <header class="sy-q-meta">
      <span class="sy-q-chip" data-kind={props.card.layout().kind} data-testid="question-kind">
        <span class="sy-sr-only">Kind of ask: </span>
        {askKindLabel(props.card.layout().kind)}
      </span>
      <Show when={q().prose_stakes === 'elevated'}>
        <span class="sy-q-chip" data-stakes="elevated" data-testid="question-stakes" title={ELEVATED_STAKES_HINT}>
          <span aria-hidden="true">elevated</span>
          <span class="sy-sr-only">{ELEVATED_STAKES_HINT}</span>
        </span>
      </Show>
      <span class="sy-q-meta-text">
        <span data-testid="question-asker">{askerName(q())}</span>
        <Show when={session()}>
          {(title) => (
            <>
              {' · '}
              <Tooltip text={sid() ? displayId(sid()) : null}>
                <b>{title()}</b>
              </Tooltip>
            </>
          )}
        </Show>
        <Show when={!q().observed && q().project_name}>{(project) => <> · {project()}</>}</Show>
        <Show when={q().machine_name}>{(machine) => <> · on {machine()}</>}</Show>
        <Show when={q().account_label && q().account_label !== q().agent}>
          <> · {q().account_label}</>
        </Show>
        <Show when={props.card.pending()}>
          <span data-testid="question-blocked">
            {' · '}
            <span aria-hidden="true">waiting {props.card.waiting()}</span>
            <span class="sy-sr-only">waiting {spokenDuration(waitedMs())}</span>
          </span>
        </Show>
        <Show when={q().ask_count > 1}>
          <Tooltip text="The agent asked this again; it's the same question">
            <span> · asked {q().ask_count}×</span>
          </Tooltip>
        </Show>
        <Show when={props.card.snoozed()}>
          <span data-testid="question-snoozed"> · snoozed</span>
        </Show>
      </span>
      {props.trailing}
    </header>
  );
}
