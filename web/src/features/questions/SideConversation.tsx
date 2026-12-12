import { For, Show, createEffect, createMemo, createSignal } from 'solid-js';
import { type QuestionOption, type QuestionView, isPending } from '../../core/models/question.models';
import { sentMessage } from '../../core/state/questions-logic';
import { useApp } from '../../core/app-context';
import { DictateButton } from '../../shared/DictateButton';
import { Icon } from '../../shared/Icon';
import { MarkdownView } from '../../shared/MarkdownView';

export interface SideConversationProps {
  question: QuestionView;
  onClose?: () => void;
  class?: string;
}

/**
 * "Discuss in a side chat" (PRD §5.8b): a side conversation with a read-only fork of the asking
 * agent (or the orchestrator when it can't fork). Shows who answers and on which account,
 * the thread, the answerer's draft answer ("Use this answer"), a follow-up input with
 * dictation, and the ORIGINAL OPTIONS pinned at the bottom (still answerable).
 */
export function SideConversation(props: SideConversationProps) {
  const app = useApp();
  // The follow-up being typed belongs to one question: the dialog reuses this component
  // as it advances, and a draft must never carry over to (and be sent to) the next fork.
  const [typed, setTyped] = createSignal({ id: '', text: '' });
  const draftInput = () => (typed().id === props.question.id ? typed().text : '');
  const setDraftInput = (text: string) => setTyped({ id: props.question.id, text });
  let scrollerEl: HTMLDivElement | undefined;
  let inputEl: HTMLTextAreaElement | undefined;
  let lastCount = -1;

  const pending = createMemo(() => isPending(props.question));
  const draft = createMemo(() => props.question.thread?.draft);
  const draftText = createMemo(() => {
    const d = draft();
    if (!d) return '';
    return d.label && d.text ? `${d.label} — ${d.text}` : d.label || d.text || '';
  });
  const receipt = createMemo(() => sentMessage(props.question));
  const firstRef = createMemo(
    () => props.question.refs?.find((r) => r.kind === 'issue')?.ref ?? '',
  );
  const answererText = createMemo(() => {
    const q = props.question;
    const t = q.thread;
    const where = [
      q.thread_account_label || t?.account_id || q.account_label,
      q.thread_machine_name || q.machine_name,
    ]
      .filter(Boolean)
      .join(' on ');
    if (!t || t.discarded) {
      return `Answered by a read-only copy of the asking agent${where ? ` (${where})` : ''}, or the orchestrator if it can't be copied.`;
    }
    if (t.answerer === 'fork') {
      return `Read-only copy of ${q.agent || 'the agent'}'s session · ${where}`;
    }
    return `The orchestrator (${t.agent || 'agent'} · ${where})${t.note ? ` — ${t.note}` : ''}`;
  });

  createEffect(
    () =>
      props.question.messages.length + (props.question.thread?.status === 'working' ? 1 : 0),
    (n) => {
      if (scrollerEl && n !== lastCount) {
        scrollerEl.scrollTop = scrollerEl.scrollHeight;
        lastCount = n;
      }
    },
  );

  createEffect(
    () => ({ id: props.question.id, count: props.question.messages.length }),
    ({ count }) => {
      if (count === 0) inputEl?.focus();
    },
  );

  const send = () => {
    const t = draftInput().trim();
    if (!t) return;
    const id = props.question.id;
    void app.questions.ask(props.question, t).then((ok) => {
      if (ok) setTyped((cur) => (cur.id === id ? { id, text: '' } : cur));
    });
  };

  const onKeyDown = (ev: KeyboardEvent) => {
    if (ev.key !== 'Enter' || ev.shiftKey || ev.isComposing) return;
    ev.preventDefault();
    send();
  };

  const canAnswerHere = createMemo(() => !props.question.observed || !!props.question.adopt_eligible);

  const useDraft = () => {
    const d = draft();
    if (!d || !canAnswerHere()) return;
    if (props.question.observed) {
      void app.questions.adoptReply(props.question, {
        optionId: d.option_id,
        text: d.text,
      });
      return;
    }
    void app.questions.answer(
      props.question,
      d.option_id ? { option_id: d.option_id, text: d.text } : { text: d.text },
    );
  };

  const choose = (o: QuestionOption) => {
    if (!canAnswerHere()) return;
    if (props.question.observed) {
      void app.questions.adoptReply(props.question, { optionId: o.id });
      return;
    }
    void app.questions.answer(props.question, { option_id: o.id });
  };

  return (
    <div class={['flex flex-col min-h-0 h-full', props.class]}>
      <header class="flex items-start gap-2 px-4 pt-3 pb-2 shrink-0">
        <div class="flex-1 min-w-0">
          <h3 class="fs-12.5 font-semibold text-[var(--sy-text)] m-0">Side conversation</h3>
          <p class="fs-11 text-[var(--sy-text-muted)] m-0" data-testid="thread-answerer">
            {answererText()}
          </p>
        </div>
        <button
          type="button"
          class="sy-icon-btn sy-icon-btn-sm"
          aria-label="Close side conversation"
          data-testid="thread-close"
          onClick={() => props.onClose?.()}
        >
          <Icon name="close" size={13} />
        </button>
      </header>

      <div
        ref={(el) => {
          scrollerEl = el;
        }}
        class="flex-1 min-h-0 overflow-y-auto px-4 space-y-2.5 pb-3"
        data-testid="thread-messages"
        aria-live="polite"
      >
        <Show when={!props.question.messages.length}>
          <p class="fs-12 text-[var(--sy-text-muted)] pt-2">
            Ask what you need to know before answering — “What is {firstRef() || 'this'}, why now,
            and why do you recommend it?” The agent stays paused; a read-only copy of it answers.
          </p>
        </Show>

        <For each={props.question.messages} keyed={(m) => m.seq}>
          {(m) => (
            <Show
              when={m().role === 'user'}
              fallback={
                <div
                  class="mr-4 fs-12.5 text-[var(--sy-text-secondary)]"
                  data-testid="thread-answer"
                >
                  <MarkdownView content={m().text} />
                </div>
              }
            >
              <div
                class="ml-8 rounded-[var(--sy-radius-lg)] bg-[var(--sy-raised)] px-3 py-2 fs-12.5 text-[var(--sy-text)]"
                data-testid="thread-user"
              >
                {m().text}
              </div>
            </Show>
          )}
        </For>

        <Show when={props.question.thread?.status === 'working'}>
          <div
            class="flex items-center gap-2 fs-11.5 text-[var(--sy-text-muted)]"
            role="status"
            data-testid="thread-working"
          >
            <span class="sy-spinner" style={{ width: '10px', height: '10px' }} />
            {props.question.thread?.answerer === 'orchestrator'
              ? 'The orchestrator is answering…'
              : 'The agent is answering…'}
          </div>
        </Show>

        <Show when={props.question.thread?.status === 'failed'}>
          <p class="fs-11.5 text-[var(--sy-red)]" role="alert">
            {props.question.thread?.note || 'The side conversation failed.'}
          </p>
        </Show>

        <Show when={draft() && pending()}>
          <div
            class="rounded-[var(--sy-radius-md)] bg-[var(--sy-blue-soft)] px-3 py-2 space-y-1.5"
            data-testid="thread-draft"
          >
            <div class="fs-10 font-semibold uppercase tracking-wider text-[var(--sy-blue)]">
              Suggested answer
            </div>
            <div class="fs-12.5 text-[var(--sy-text)]">{draftText()}</div>
            <Show when={canAnswerHere()}>
              <button
                type="button"
                class="sy-btn sy-btn-sm sy-btn-primary"
                data-testid="thread-use-draft"
                disabled={app.questions.busy.has(props.question.id)}
                onClick={useDraft}
              >
                {props.question.observed ? 'Adopt and use this answer' : 'Use this answer'}
              </button>
            </Show>
          </div>
        </Show>

        <Show when={props.question.answer && !pending()}>
          <p
            class="flex items-start gap-1.5 fs-12 text-[var(--sy-green)]"
            data-testid="thread-receipt"
            role="status"
          >
            <Icon name="check" size={13} />
            <span>{receipt()}</span>
          </p>
        </Show>
      </div>

      <Show when={pending()}>
        <form
          class="shrink-0 flex items-end gap-1.5 px-3 pb-2"
          onSubmit={(ev) => {
            ev.preventDefault();
            send();
          }}
        >
          <label class="sy-sr-only" for="sy-thread-input">
            Ask about this question
          </label>
          <textarea
            ref={(el) => {
              inputEl = el;
            }}
            id="sy-thread-input"
            rows={1}
            data-testid="thread-input"
            class="sy-field flex-1 min-w-0 resize-none fs-12.5 py-2 max-h-32"
            placeholder={
              props.question.messages.length ? 'Ask a follow-up…' : 'What would you like to know?'
            }
            value={draftInput()}
            onInput={(ev) => setDraftInput(ev.currentTarget.value)}
            onKeyDown={onKeyDown}
            disabled={props.question.thread?.status === 'working'}
          />
          <DictateButton base={draftInput()} onText={(t) => setDraftInput(t)} />
          <button
            type="submit"
            class="sy-send-btn"
            aria-label="Ask"
            data-testid="thread-send"
            disabled={
              !draftInput().trim() ||
              props.question.thread?.status === 'working' ||
              app.questions.busy.has(props.question.id)
            }
          >
            <Icon name="send-up" size={14} />
          </button>
        </form>

        {/* The original options stay pinned and answerable when Syre can answer or adopt. */}
        <Show when={canAnswerHere() && (props.question.options?.length ?? 0) > 0}>
          <section
            class="shrink-0 border-t border-[var(--sy-hairline)] px-3 pt-2 pb-3 space-y-1.5"
            aria-label="Original options"
            data-testid="thread-pinned-options"
          >
            <div class="fs-10 font-semibold uppercase tracking-wider text-[var(--sy-text-muted)]">
              Original options
            </div>
            <div class="flex flex-wrap gap-1.5">
              <For each={props.question.options ?? []}>
                {(o) => (
                  <button
                    type="button"
                    class={[
                      'sy-btn sy-btn-sm',
                      {
                        'sy-btn-soft': !o.recommended,
                        'bg-[var(--sy-green-soft)]': !!o.recommended,
                      },
                    ]}
                    data-testid={`thread-option-${o.id}`}
                    disabled={app.questions.busy.has(props.question.id)}
                    onClick={() => choose(o)}
                  >
                    {o.label}
                    <Show when={o.recommended}>
                      <span class="fs-10 text-[var(--sy-green)]">Recommended</span>
                    </Show>
                  </button>
                )}
              </For>
            </div>
          </section>
        </Show>
      </Show>
    </div>
  );
}

export default SideConversation;
