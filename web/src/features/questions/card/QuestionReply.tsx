import { Show } from 'solid-js';
import { DiscussButton } from './QuestionActions';
import type { QuestionCardState } from './question-card-state';

interface QuestionReplyProps {
  card: QuestionCardState;
  inputId: string;
  /** "Discuss" as an icon beside the field (the card in a chat). */
  compactDiscuss: boolean;
}

/**
 * The typed answer, on every card that takes one: sent alone with Send (or Enter in the
 * field), or along with a clicked option as a note. For an open question it leads, so its
 * Send is the primary button.
 */
export function QuestionReply(props: QuestionReplyProps) {
  const layout = () => props.card.layout();
  const hasButtons = () => !!layout().primary || layout().others.length > 0;
  const leads = () => layout().kind === 'open' || layout().kind === 'prompt';
  const placeholder = () => {
    if (props.card.adopting() && layout().kind === 'permission') return 'Add a note, or reply instead…';
    if (props.card.adopting()) return hasButtons() ? 'Reply instead…' : 'Type your reply…';
    if (leads()) return 'Type your answer…';
    if (layout().checks) return 'Add a note, or type your own answer…';
    return layout().list ? 'Or something else…' : 'Or type your own answer…';
  };
  const sendLabel = () => (props.card.adopting() && !hasButtons() ? 'Adopt and reply' : 'Send');

  return (
    <form
      class="sy-q-reply"
      data-testid="question-reply"
      onSubmit={(ev) => {
        ev.preventDefault();
        props.card.sendText();
      }}
    >
      <Show when={props.card.takesText()}>
        <label class="sy-sr-only" for={props.inputId}>
          {props.card.adopting() ? 'Your reply (adopts the session into Syre)' : 'Your own answer'}
        </label>
        <input
          id={props.inputId}
          type="text"
          class="sy-field sy-q-field"
          data-testid="question-reply-input"
          placeholder={placeholder()}
          autocomplete="off"
          value={props.card.text()}
          onInput={(ev) => props.card.setText(ev.currentTarget.value)}
          disabled={!props.card.canAct() || props.card.busy()}
        />
        <button
          type="submit"
          class={['sy-btn sy-q-btn', { 'sy-btn-primary': leads(), 'sy-btn-soft': !leads() }]}
          data-testid="question-reply-send"
          disabled={!props.card.text().trim() || !props.card.canAct() || props.card.busy()}
        >
          {sendLabel()}
        </button>
      </Show>
      <Show when={props.compactDiscuss}>
        <DiscussButton card={props.card} keys={false} compact={true} />
      </Show>
    </form>
  );
}
