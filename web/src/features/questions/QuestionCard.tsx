import { Show, createEffect, createMemo } from 'solid-js';
import type { JSX } from '@solidjs/web';
import type { QuestionView } from '../../core/models/question.models';
import { fromTextField, questionEscalationReason } from '../../core/state/questions-logic';
import { useApp } from '../../core/app-context';
import { DiscussButton, QuestionActions, QuestionAdoptNote } from './card/QuestionActions';
import { QuestionAsk } from './card/QuestionAsk';
import { QuestionFooter } from './card/QuestionFooter';
import { QuestionHeader } from './card/QuestionHeader';
import { QuestionNotices } from './card/QuestionNotices';
import { QuestionReceipt } from './card/QuestionReceipt';
import { QuestionReply } from './card/QuestionReply';
import { createQuestionCard } from './card/question-card-state';
import './QuestionCard.css';

let questionCardSeq = 0;

/** A key pressed on a control that acts on it itself (a button's Enter is its click). */
function onControl(target: EventTarget | null): boolean {
  const el = target as HTMLElement | null;
  return !!el?.closest?.('button, a[href], summary, [role="button"], [role="menuitem"], [role="checkbox"]');
}

export interface QuestionCardProps {
  question: QuestionView;
  /**
   * `detail`: the Decisions dialog's pane (and, on a phone, the whole screen, with the
   * actions pinned at the bottom). `inline` (default): the card in the asking chat.
   */
  layout?: 'detail' | 'inline';
  /**
   * The card answers to the keyboard and shows the keys: Enter the primary action, N the
   * option that says no, D the side chat, 1–9 a choice's options (a multi: 1–9 tick and
   * untick its items, Enter sends the ones ticked), O the orchestrator.
   * Never while typing in a field. For the one card the Decisions dialog shows.
   */
  shortcuts?: boolean;
  /** At the right of the first row (the dialog's "2 of 7"). */
  trailing?: JSX.Element;
  class?: string;
}

/**
 * One question (PRD §5.8b), the same anatomy for every kind of ask (a confirm, a choice,
 * an open question, an observed session's prompt, a permission): the kind and who asks,
 * the ask as a headline, the agent's recommendation, the context, then one primary action
 * with the rest beside it and "Discuss in a side chat", the typed answer, and the quiet
 * links (Snooze, Let the orchestrator decide, Not waiting on me). Once it no longer waits
 * it shows what was sent. The parts are in ./card; what each kind shows is decided in
 * question-shape.ts.
 */
export function QuestionCard(props: QuestionCardProps) {
  const app = useApp();
  const uid = ++questionCardSeq;
  const titleId = `sy-question-title-${uid}`;
  const inputId = `sy-question-text-${uid}`;
  const card = createQuestionCard(
    () => props.question,
    () => props.layout ?? 'inline',
  );

  const inline = () => props.layout !== 'detail';
  const keys = () => !inline() && !!props.shortcuts;
  const arrived = createMemo(() => app.questions.isRecentlyArrived(props.question.id));
  const escalated = createMemo(
    () => questionEscalationReason(props.question, app.questions.now(), card.graceHeld()) !== null,
  );
  const answering = () => !card.hasProposal() || card.vetoOpen();
  const leads = () => card.layout().kind === 'open' || card.layout().kind === 'prompt';

  const onKey = (ev: KeyboardEvent) => {
    if (ev.defaultPrevented || ev.repeat || ev.metaKey || ev.ctrlKey || ev.altKey) return;
    if (fromTextField(ev.target)) return;
    const el = ev.target as HTMLElement | null;
    // A menu or a dialog opened over the card owns the keyboard.
    if (el?.closest?.('[role="menu"], [role="listbox"], [role="alertdialog"]')) return;
    let handled: boolean;
    switch (ev.key) {
      case 'Enter':
        handled = !onControl(ev.target) && card.primary();
        break;
      case 'n':
      case 'N':
        handled = card.negative();
        break;
      case 'd':
      case 'D':
        handled = card.discuss();
        break;
      case 'o':
      case 'O':
        handled = card.delegate();
        break;
      default:
        handled = /^[1-9]$/.test(ev.key) && card.pick(Number(ev.key) - 1);
    }
    if (handled) ev.preventDefault();
  };

  createEffect(
    () => !!props.shortcuts,
    (on) => {
      if (!on || typeof document === 'undefined') return;
      document.addEventListener('keydown', onKey);
      return () => document.removeEventListener('keydown', onKey);
    },
  );

  return (
    <article
      class={[
        'sy-q',
        { 'sy-dec-arrived': inline() && arrived() && !escalated(), 'sy-dec-escalated': inline() && escalated() },
        props.class,
      ]}
      data-layout={inline() ? 'inline' : 'detail'}
      data-pending={card.pending() ? '' : undefined}
      data-attention={escalated() ? 'escalated' : arrived() ? 'arrived' : undefined}
      data-testid="question-card"
      data-question={props.question.sid}
      data-status={props.question.status}
      data-kind={card.layout().kind}
      aria-labelledby={titleId}
    >
      <div class="sy-q-scroll" data-testid="question-scroll">
        <QuestionHeader card={card} trailing={props.trailing} />
        <QuestionAsk card={card} titleId={titleId} />
        <QuestionNotices card={card} />
      </div>

      <QuestionReceipt card={card} />

      <Show when={card.answerable()}>
        <div class="sy-q-act" data-testid="question-actions">
          <Show
            when={answering()}
            fallback={
              <div class="sy-q-row">
                <DiscussButton card={card} keys={keys()} compact={false} />
              </div>
            }
          >
            <QuestionAdoptNote card={card} />
            {/* An open question has nothing to click: the typed answer leads. */}
            <Show when={leads() && card.takesText()}>
              <QuestionReply card={card} inputId={inputId} compactDiscuss={inline()} />
            </Show>
            <QuestionActions card={card} keys={keys()} compactDiscuss={inline()} />
            <Show when={!leads() && card.takesText()}>
              <QuestionReply card={card} inputId={inputId} compactDiscuss={inline()} />
            </Show>
          </Show>
          <QuestionFooter card={card} keys={keys()} inline={inline()} />
        </div>
      </Show>
    </article>
  );
}

export default QuestionCard;
