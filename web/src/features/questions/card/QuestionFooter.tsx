import { For, Show, createSignal } from 'solid-js';
import { Popover } from '../../../shared/Popover';
import { Tooltip } from '../../../shared/Tooltip';
import type { QuestionCardState } from './question-card-state';

const SNOOZE_CHOICES = [
  { minutes: 15, label: 'For 15 minutes' },
  { minutes: 60, label: 'For 1 hour' },
  { minutes: 240, label: 'For 4 hours' },
  { minutes: 0, label: 'Unsnooze' },
] as const;

interface QuestionFooterProps {
  card: QuestionCardState;
  /** Show the key hints (the Decisions dialog on a desktop). */
  keys: boolean;
  /** The card in a chat: a link to the same decision in the Decisions dialog. */
  inline: boolean;
}

/**
 * The quiet links under the actions: set the decision aside, hand it to the orchestrator,
 * or say it is not waiting on you (only where it can be dismissed without telling the
 * agent). The dialog's key hints sit at the right.
 */
export function QuestionFooter(props: QuestionFooterProps) {
  const [snoozeOpen, setSnoozeOpen] = createSignal(false);

  return (
    <div class="sy-q-foot" data-testid="question-footer">
      <Show when={props.card.pending()}>
        <Popover
          label="Snooze"
          role="menu"
          placement="top-start"
          open={snoozeOpen()}
          onOpenChange={setSnoozeOpen}
          trigger={props.card.snoozed() ? 'Snoozed' : 'Snooze'}
          triggerClass="sy-q-quiet"
          triggerTestId="question-snooze"
        >
          <For each={SNOOZE_CHOICES}>
            {(s) => (
              <button
                role="menuitem"
                type="button"
                class="sy-menu-item"
                data-snooze={s.minutes}
                onClick={() => props.card.snooze(s.minutes)}
              >
                {s.label}
              </button>
            )}
          </For>
        </Popover>
      </Show>
      <Show when={props.card.delegable()}>
        <Tooltip text={`The orchestrator decides and tells you why; you can override it${props.keys ? ' (O)' : ''}`}>
          <button
            type="button"
            class="sy-q-quiet"
            data-testid="question-delegate"
            aria-keyshortcuts={props.keys ? 'O' : undefined}
            disabled={props.card.busy()}
            onClick={() => props.card.delegate()}
          >
            <span class="max-md:hidden">Let the orchestrator decide</span>
            <span class="md:hidden">Orchestrator decides</span>
          </button>
        </Tooltip>
      </Show>
      <Show when={props.card.dismissible()}>
        <Tooltip text="Clears it from Decisions without sending the agent anything">
          <button
            type="button"
            class="sy-q-quiet"
            data-testid="question-dismiss"
            disabled={props.card.busy()}
            onClick={() => props.card.dismiss()}
          >
            Not waiting on me
          </button>
        </Tooltip>
      </Show>
      <Show when={props.inline}>
        <button
          type="button"
          class="sy-q-quiet ml-auto"
          data-testid="question-open-queue"
          onClick={() => props.card.openInDecisions()}
        >
          Open in Decisions
        </button>
      </Show>
      <Show when={props.keys}>
        <span class="sy-q-hints" aria-hidden="true">
          <span class="sy-q-key">J</span> <span class="sy-q-key">K</span> next and previous
        </span>
      </Show>
    </div>
  );
}
