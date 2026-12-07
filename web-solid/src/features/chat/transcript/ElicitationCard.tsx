import { For, Match, Show, Switch, createMemo, createSignal, createUniqueId } from 'solid-js';
import { useApp } from '../../../core/app-context';
import type { AgentElicitationOption } from '../../../core/models/agent-chat.models';
import {
  type QuestionOption,
  type QuestionView,
  isPending,
} from '../../../core/models/question.models';
import type { ElicitationItem } from '../../../core/state/chat-transcript';
import {
  graceCountdown,
  graceCountdownLabel,
  isAutoPermissionDelegation,
  sentMessage,
} from '../../../core/state/questions-logic';
import { displayId } from '../../../shared/DisplayId';
import { Icon } from '../../../shared/Icon';
import { MarkdownView } from '../../../shared/MarkdownView';
import { Tooltip } from '../../../shared/Tooltip';
import { ToolCallCard } from './ToolCallCard';
import './ToolCallCard.css';

export interface ElicitationAnswer {
  elicitationId: string;
  optionId?: string;
  text?: string;
  label: string;
}

function permissionIconFor(action: string | undefined): string {
  switch (action) {
    case 'run':
      return 'shell';
    case 'edit':
      return 'file-edit';
    case 'read':
      return 'file';
    case 'fetch':
      return 'globe';
    default:
      return 'hand';
  }
}

function permissionActionLabelFor(action: string | undefined): string {
  switch (action) {
    case 'run':
      return 'Allow command';
    case 'edit':
      return 'Allow file edit';
    case 'read':
      return 'Allow file read';
    case 'fetch':
      return 'Allow request';
    default:
      return 'Allow tool';
  }
}

function isRejectOption(o: { kind?: string; label: string }): boolean {
  return (o.kind ?? '').startsWith('reject') || /^(deny|reject)/i.test(o.label);
}

function LinkedPermissionView(props: { question: QuestionView }) {
  const app = useApp();
  const titleId = `sy-perm-title-${createUniqueId()}`;
  const pending = createMemo(() => isPending(props.question));
  const busy = createMemo(() => app.questions.isBusy(props.question.id));
  const actionLabel = createMemo(() => permissionActionLabelFor(props.question.permission?.action));
  const actionIcon = createMemo(() => permissionIconFor(props.question.permission?.action));
  const grace = createMemo(() => graceCountdown(props.question, app.questions.now()));
  const graceHeld = createMemo(() => !!props.question.delegation?.held_at);
  const isAutoPerm = createMemo(() => isAutoPermissionDelegation(props.question));
  const groupLabel = createMemo(
    () => `Permission: ${props.question.permission?.command || props.question.prompt}`,
  );

  const pickOption = (o: QuestionOption) => {
    void app.questions.answer(props.question, { option_id: o.id });
  };

  return (
    <article
      class={[
        'rounded-[var(--sy-radius-lg)] bg-[var(--sy-surface-2)] px-3.5 py-3 space-y-2.5',
        { 'ring-1 ring-inset ring-[var(--sy-amber-border)]': pending() },
      ]}
      data-testid="permission-card"
      data-question={props.question.sid}
      data-status={props.question.status}
      aria-labelledby={titleId}
    >
      <div class="flex flex-wrap items-center gap-x-2 gap-y-1 min-w-0">
        <span class="inline-flex items-center gap-1.5 fs-12 font-semibold text-[var(--sy-amber)] shrink-0">
          <Icon name={actionIcon()} size={13} />
          <span id={titleId} data-testid="permission-action">
            {actionLabel()}
          </span>
        </span>
        <Show when={props.question.permission?.summary} fallback={<span class="flex-1" />}>
          {(summary) => (
            <>
              <span class="text-[var(--sy-text-muted)]">·</span>
              <span
                class="fs-12 text-[var(--sy-text-secondary)] truncate min-w-0 flex-1"
                data-testid="permission-summary"
                title={summary()}
              >
                {summary()}
              </span>
            </>
          )}
        </Show>
        <Show when={props.question.permission?.note}>
          {(note) => (
            <span
              class="rounded-full bg-[var(--sy-amber-soft)] px-2 py-0.5 fs-10.5 font-medium text-[var(--sy-amber)] shrink-0"
              data-testid="permission-note"
            >
              {note()}
            </span>
          )}
        </Show>
      </div>

      <Switch
        fallback={
          <div class="fs-13 font-medium text-[var(--sy-text)] break-words" data-testid="question-title">
            {props.question.prompt}
          </div>
        }
      >
        <Match when={props.question.permission?.command}>
          {(cmd) => (
            <div
              class="sy-perm-cmd rounded-[var(--sy-radius-md)] px-3 py-2 font-mono-ide fs-12 leading-relaxed overflow-x-auto select-text"
              data-testid="permission-command"
            >
              <span class="select-none text-[#7a7d87]">$ </span>
              <span class="whitespace-pre-wrap break-all">{cmd()}</span>
              <Show when={props.question.permission?.cwd}>
                {(cwd) => (
                  <div
                    class="mt-1 fs-10.5 text-[#8f9199] truncate"
                    data-testid="permission-cwd"
                    title={cwd()}
                  >
                    {cwd()}
                  </div>
                )}
              </Show>
            </div>
          )}
        </Match>
        <Match when={props.question.permission?.paths?.length}>
          <div
            class="rounded-[var(--sy-radius-md)] bg-[var(--sy-surface-card)] px-3 py-2 space-y-0.5 font-mono-ide fs-12 text-[var(--sy-text)] select-text"
            data-testid="permission-paths"
          >
            <For each={props.question.permission?.paths ?? []}>
              {(path) => <div class="break-all">{path}</div>}
            </For>
          </div>
        </Match>
        <Match when={props.question.permission?.url}>
          {(url) => (
            <div
              class="rounded-[var(--sy-radius-md)] bg-[var(--sy-surface-card)] px-3 py-2 font-mono-ide fs-12 text-[var(--sy-text)] break-all select-text"
              data-testid="permission-url"
            >
              {url()}
            </div>
          )}
        </Match>
      </Switch>

      <Show when={props.question.hard_stop && pending()}>
        <div
          class="sy-hard-stop-badge rounded-[var(--sy-radius-md)] px-3 py-2 flex items-start gap-2 fs-12"
          data-testid="question-hard-stop"
          role="status"
        >
          <Icon name="shield" size={13} class="shrink-0 mt-0.5" />
          <span>
            <strong class="font-medium">Manual approval required</strong>
            <Show when={props.question.hard_stop_reason}>
              {(reason) => <span> · {reason()}</span>}
            </Show>
          </span>
        </div>
      </Show>

      <Show when={grace()}>
        {(g) => (
          <div
            class={[
              'rounded-[var(--sy-radius-md)] px-3 py-2 space-y-1 fs-12',
              isAutoPerm() ? 'bg-[var(--sy-amber-soft)]' : 'bg-[var(--sy-violet-soft)]',
            ]}
            data-testid="question-grace-countdown"
            role="status"
          >
            <div class="flex items-center justify-between gap-2 fs-11.5">
              <span
                class={[
                  'font-mono-ide font-medium',
                  {
                    'text-[var(--sy-red)]': g().urgent && !graceHeld(),
                    'text-[var(--sy-violet)]': graceHeld(),
                    'text-[var(--sy-amber)]': !g().urgent && !graceHeld(),
                  },
                ]}
                data-testid="question-grace-label"
              >
                {graceCountdownLabel(props.question, g())}
              </span>
              <button
                type="button"
                class="sy-btn sy-btn-sm sy-btn-soft"
                data-testid="question-hold"
                aria-pressed={graceHeld() ? 'true' : 'false'}
                disabled={busy()}
                onClick={() => void app.questions.toggleGraceHold(props.question.id)}
              >
                {graceHeld() ? 'Resume' : 'Hold'}
              </button>
            </div>
          </div>
        )}
      </Show>

      <Show
        when={pending()}
        fallback={
          <div class="fs-11.5 text-[var(--sy-text-muted)]" role="status">
            {sentMessage(props.question) || 'Answered'}
          </div>
        }
      >
        <Show when={props.question.options?.length}>
          <div class="flex flex-wrap gap-1.5 pt-0.5" role="group" aria-label={groupLabel()}>
            <For each={props.question.options ?? []} keyed={(o) => o.id}>
              {(o, i) => (
                <button
                  type="button"
                  class={[
                    'sy-btn sy-btn-sm',
                    {
                      'sy-btn-primary': o().recommended || (!isRejectOption(o()) && i() === 0),
                      'sy-btn-soft': !o().recommended && !isRejectOption(o()) && i() !== 0,
                      'sy-btn-danger': isRejectOption(o()),
                    },
                  ]}
                  disabled={busy()}
                  data-option={o().id}
                  onClick={() => pickOption(o())}
                >
                  {o().label}
                </button>
              )}
            </For>
          </div>
        </Show>
      </Show>
    </article>
  );
}

function LinkedQuestionView(props: { question: QuestionView }) {
  const app = useApp();
  const titleId = `sy-q-title-${createUniqueId()}`;
  const otherInputId = `sy-q-other-${createUniqueId()}`;
  const [otherOpen, setOtherOpen] = createSignal(false);
  const [otherText, setOtherText] = createSignal('');

  const pending = createMemo(() => isPending(props.question));
  const busy = createMemo(() => app.questions.isBusy(props.question.id));
  const canAnswer = createMemo(() => app.questions.canAnswer(props.question));

  const pickOption = (o: QuestionOption) => {
    void app.questions.answer(props.question, { option_id: o.id });
  };

  const sendOther = () => {
    const t = otherText().trim();
    if (!t || busy()) return;
    void app.questions.answer(props.question, { text: t }).then((ok) => {
      if (ok) {
        setOtherText('');
        setOtherOpen(false);
      }
    });
  };

  return (
    <article
      class={[
        'rounded-[var(--sy-radius-lg)] bg-[var(--sy-surface-2)] p-4 space-y-3',
        { 'ring-1 ring-inset ring-[var(--sy-amber-border)]': pending() },
      ]}
      data-testid="question-card"
      data-question={props.question.sid}
      data-status={props.question.status}
      aria-labelledby={titleId}
    >
      <div class="space-y-1">
        <div class="flex items-center gap-1.5 fs-10.5 font-semibold uppercase tracking-wide text-[var(--sy-amber)]">
          <Icon name={props.question.kind === 'permission' ? 'hand' : 'question'} size={12} />
          {props.question.source === 'prose' ? 'Replied with a question' : 'Question'}
          <span class="font-mono-ide normal-case tracking-normal text-[var(--sy-text-muted)]">
            {displayId(props.question.sid)}
          </span>
        </div>
        <h2
          id={titleId}
          class="fs-15 font-semibold leading-snug text-[var(--sy-text)]"
          data-testid="question-title"
        >
          {props.question.prompt}
        </h2>
      </div>

      <Show when={props.question.context || props.question.why_now}>
        <section
          class="rounded-[var(--sy-radius-md)] bg-[var(--sy-surface-card)] px-3 py-2.5 space-y-2 fs-12.5 text-[var(--sy-text-secondary)]"
          data-testid="question-context"
        >
          <div class="fs-10 font-semibold uppercase tracking-wider text-[var(--sy-text-muted)]">
            Context · Why now
          </div>
          <Show when={props.question.context}>
            {(ctx) => <MarkdownView content={ctx()} />}
          </Show>
          <Show when={props.question.why_now}>
            {(why) => (
              <div class="flex gap-1.5">
                <span class="shrink-0 font-medium text-[var(--sy-text)]">Why now:</span>
                <MarkdownView content={why()} />
              </div>
            )}
          </Show>
        </section>
      </Show>

      <Show
        when={canAnswer()}
        fallback={
          <div class="fs-11.5 text-[var(--sy-text-muted)]" role="status">
            {sentMessage(props.question) || 'Answered'}
          </div>
        }
      >
        <div class="space-y-2">
          <Show when={props.question.options?.length}>
            <div class="flex flex-wrap gap-1.5" role="group" aria-label={`Answer: ${props.question.prompt}`}>
              <For each={props.question.options ?? []} keyed={(o) => o.id}>
                {(o, i) => (
                  <button
                    type="button"
                    class={[
                      'sy-btn sy-btn-sm',
                      {
                        'sy-btn-primary': o().recommended || i() === 0,
                        'sy-btn-soft': !o().recommended && i() !== 0,
                      },
                    ]}
                    disabled={busy()}
                    data-option={o().id}
                    onClick={() => pickOption(o())}
                  >
                    {o().label}
                  </button>
                )}
              </For>
              <Show when={props.question.allow_text && !otherOpen()}>
                <button
                  type="button"
                  class="sy-btn sy-btn-sm sy-btn-soft"
                  data-testid="question-other"
                  disabled={busy()}
                  onClick={() => setOtherOpen(true)}
                >
                  Other…
                </button>
              </Show>
            </div>
          </Show>

          <Show when={props.question.allow_text && (otherOpen() || !(props.question.options?.length))}>
            <form
              class="flex items-center gap-1.5"
              onSubmit={(ev) => {
                ev.preventDefault();
                sendOther();
              }}
            >
              <label class="sy-sr-only" for={otherInputId}>
                Your answer
              </label>
              <input
                id={otherInputId}
                type="text"
                data-testid="question-other-input"
                class="flex-1 min-w-0 h-8 rounded-[var(--sy-radius-md)] bg-[var(--sy-surface-well)] px-3 fs-12.5 text-[var(--sy-text)] placeholder-[var(--sy-field-placeholder)] outline-none focus-visible:bg-[var(--sy-focus-bg)]"
                placeholder="Type an answer…"
                value={otherText()}
                onInput={(ev) => setOtherText(ev.currentTarget.value)}
                disabled={busy()}
              />
              <button
                type="submit"
                class="sy-btn sy-btn-sm sy-btn-primary"
                disabled={!otherText().trim() || busy()}
              >
                Send
              </button>
            </form>
          </Show>
        </div>
      </Show>
    </article>
  );
}

export interface ElicitationCardProps {
  item: ElicitationItem;
  onAnswer?: (answer: ElicitationAnswer) => void;
  class?: string;
}

/** Inline decision/elicitation card: permission or question. */
export function ElicitationCard(props: ElicitationCardProps) {
  const app = useApp();
  const [text, setText] = createSignal('');
  const uid = createUniqueId();
  const titleId = `sy-elicit-title-${uid}`;
  const textId = `sy-elicit-text-${uid}`;

  const el = () => props.item.elicitation;

  /** The hub question this card shows, while it is pending (or just answered here). */
  const linked = createMemo(() => {
    const q = app.questions.question(props.item.elicitation.question_id);
    if (!q) return null;
    return isPending(q) || props.item.state === 'pending' || props.item.state === 'answering'
      ? q
      : null;
  });

  const icon = createMemo(() =>
    props.item.elicitation.kind === 'permission' ? 'hand' : 'question',
  );
  const kicker = createMemo(() =>
    props.item.elicitation.kind === 'permission' ? 'Permission needed' : 'Question',
  );
  const permissionIcon = createMemo(() =>
    permissionIconFor(props.item.elicitation.permission?.action),
  );
  const permissionActionLabel = createMemo(() =>
    permissionActionLabelFor(props.item.elicitation.permission?.action),
  );

  const statusText = createMemo(() =>
    props.item.state === 'expired' ? 'No longer needed' : props.item.answer || 'Answered',
  );

  const choose = (o: AgentElicitationOption) => {
    props.onAnswer?.({
      elicitationId: props.item.elicitation.id,
      optionId: o.id,
      label: o.label,
    });
  };

  const sendText = () => {
    const t = text().trim();
    if (!t) return;
    props.onAnswer?.({
      elicitationId: props.item.elicitation.id,
      text: t,
      label: t,
    });
    setText('');
  };

  return (
    <div class={['block min-w-0', props.class]}>
      <Switch
        fallback={
          <section
            class="rounded-[var(--sy-radius-lg)] bg-[var(--sy-amber-soft)] ring-1 ring-inset ring-[var(--sy-amber-border)] p-3.5 space-y-3"
            aria-labelledby={titleId}
            data-elicitation-kind={el().kind}
            data-elicitation-state={props.item.state}
          >
            <div class="flex items-start gap-2.5">
              <span class="mt-0.5 text-[var(--sy-amber)] shrink-0">
                <Icon name={icon()} size={16} />
              </span>
              <div class="flex-1 min-w-0">
                <div class="fs-10.5 font-semibold uppercase tracking-wide text-[var(--sy-amber)]">
                  {kicker()}
                </div>
                <h2
                  id={titleId}
                  class="fs-13 font-semibold text-[var(--sy-text)] leading-snug break-words"
                >
                  {el().title}
                </h2>
                <Show when={el().detail}>
                  {(detail) => (
                    <div class="mt-1 fs-12 text-[var(--sy-text-secondary)]">
                      <MarkdownView content={detail()} />
                    </div>
                  )}
                </Show>
              </div>
            </div>

            <Show when={el().tool_call}>
              {(tc) => <ToolCallCard call={tc()} open={true} />}
            </Show>

            <Show when={el().options?.length}>
              <div class="flex flex-wrap gap-1.5" role="group" aria-label={`Answer: ${el().title}`}>
                <For each={el().options ?? []} keyed={(o) => o.id}>
                  {(o, i) => (
                    <button
                      type="button"
                      class={[
                        'sy-btn sy-btn-sm',
                        {
                          'sy-btn-primary':
                            o().kind === 'allow_once' || (el().kind === 'question' && i() === 0),
                          'sy-btn-soft':
                            o().kind !== 'allow_once' &&
                            !isRejectOption(o()) &&
                            !(el().kind === 'question' && i() === 0),
                          'sy-btn-danger': isRejectOption(o()),
                        },
                      ]}
                      disabled={props.item.state === 'answering'}
                      data-option={o().id}
                      onClick={() => choose(o())}
                    >
                      {o().label}
                    </button>
                  )}
                </For>
              </div>
            </Show>

            <Show when={el().allow_text}>
              <form
                class="flex items-center gap-1.5"
                onSubmit={(ev) => {
                  ev.preventDefault();
                  sendText();
                }}
              >
                <label class="sy-sr-only" for={textId}>
                  Your answer
                </label>
                <input
                  id={textId}
                  type="text"
                  data-testid="elicitation-text"
                  class="flex-1 min-w-0 h-8 rounded-[var(--sy-radius-md)] bg-[var(--sy-surface-well)] px-3 fs-12.5 text-[var(--sy-text)] placeholder-[var(--sy-field-placeholder)] outline-none focus-visible:bg-[var(--sy-focus-bg)]"
                  placeholder="Type an answer…"
                  value={text()}
                  onInput={(ev) => setText(ev.currentTarget.value)}
                  disabled={props.item.state === 'answering'}
                />
                <button
                  type="submit"
                  class="sy-btn sy-btn-sm sy-btn-soft"
                  disabled={!text().trim() || props.item.state === 'answering'}
                >
                  Send
                </button>
              </form>
            </Show>

            <Show when={props.item.state === 'answering'}>
              <div
                class="flex min-w-0 items-center gap-2 fs-11.5 text-[var(--sy-text-secondary)]"
                role="status"
              >
                <span class="sy-spinner shrink-0" style={{ width: '10px', height: '10px' }} />
                <Tooltip text={props.item.answer} wrap>
                  <span class="min-w-0 truncate">Sending &ldquo;{props.item.answer}&rdquo;…</span>
                </Tooltip>
              </div>
            </Show>
          </section>
        }
      >
        <Match when={linked()}>
          {(q) => (
            <Show
              when={q().kind === 'permission'}
              fallback={
                <div
                  data-elicitation-kind={el().kind}
                  data-elicitation-state={props.item.state}
                  class="space-y-2"
                >
                  <Show when={el().tool_call}>
                    {(tc) => <ToolCallCard call={tc()} open={true} />}
                  </Show>
                  <LinkedQuestionView question={q()} />
                </div>
              }
            >
              <div
                data-elicitation-kind={el().kind}
                data-elicitation-state={props.item.state}
              >
                <LinkedPermissionView question={q()} />
              </div>
            </Show>
          )}
        </Match>

        <Match when={props.item.state === 'resolved' || props.item.state === 'expired'}>
          <div
            class="flex min-w-0 items-center gap-2 px-1 fs-11.5 text-[var(--sy-text-muted)]"
            data-elicitation-state={props.item.state}
          >
            <Icon name={icon()} size={14} class="shrink-0" />
            <Tooltip text={el().title} wrap>
              <span class="min-w-0 truncate">{el().title}</span>
            </Tooltip>
            <span class="shrink-0">·</span>
            <Tooltip text={statusText()} wrap>
              <span class="shrink-0 max-w-[40%] truncate">{statusText()}</span>
            </Tooltip>
          </div>
        </Match>

        <Match when={el().kind === 'permission'}>
          <section
            class="rounded-[var(--sy-radius-lg)] bg-[var(--sy-surface-2)] ring-1 ring-inset ring-[var(--sy-amber-border)] px-3.5 py-3 space-y-2.5"
            aria-labelledby={titleId}
            data-elicitation-kind={el().kind}
            data-elicitation-state={props.item.state}
          >
            <div class="flex flex-wrap items-center gap-x-2 gap-y-1 min-w-0">
              <span class="inline-flex items-center gap-1.5 fs-12 font-semibold text-[var(--sy-amber)] shrink-0">
                <Icon name={permissionIcon()} size={13} />
                <span id={titleId}>{permissionActionLabel()}</span>
              </span>
              <Show when={el().permission?.summary} fallback={<span class="flex-1" />}>
                {(summary) => (
                  <>
                    <span class="text-[var(--sy-text-muted)]">·</span>
                    <span
                      class="fs-12 text-[var(--sy-text-secondary)] truncate min-w-0 flex-1"
                      title={summary()}
                    >
                      {summary()}
                    </span>
                  </>
                )}
              </Show>
              <Show when={el().permission?.note}>
                {(note) => (
                  <span class="rounded-full bg-[var(--sy-amber-soft)] px-2 py-0.5 fs-10.5 font-medium text-[var(--sy-amber)] shrink-0">
                    {note()}
                  </span>
                )}
              </Show>
            </div>

            <Switch
              fallback={
                <div class="fs-13 font-medium text-[var(--sy-text)] break-words">{el().title}</div>
              }
            >
              <Match when={el().permission?.command}>
                {(cmd) => (
                  <div class="sy-perm-cmd rounded-[var(--sy-radius-md)] px-3 py-2 font-mono-ide fs-12 leading-relaxed overflow-x-auto select-text">
                    <span class="select-none text-[#7a7d87]">$ </span>
                    <span class="whitespace-pre-wrap break-all">{cmd()}</span>
                    <Show when={el().permission?.cwd}>
                      {(cwd) => (
                        <div class="mt-1 fs-10.5 text-[#8f9199] truncate" title={cwd()}>
                          {cwd()}
                        </div>
                      )}
                    </Show>
                  </div>
                )}
              </Match>
              <Match when={el().permission?.paths?.length}>
                <div class="rounded-[var(--sy-radius-md)] bg-[var(--sy-surface-card)] px-3 py-2 space-y-0.5 font-mono-ide fs-12 text-[var(--sy-text)] select-text">
                  <For each={el().permission?.paths ?? []}>
                    {(path) => <div class="break-all">{path}</div>}
                  </For>
                </div>
              </Match>
              <Match when={el().permission?.url}>
                {(url) => (
                  <div class="rounded-[var(--sy-radius-md)] bg-[var(--sy-surface-card)] px-3 py-2 font-mono-ide fs-12 text-[var(--sy-text)] break-all select-text">
                    {url()}
                  </div>
                )}
              </Match>
            </Switch>

            <Show when={el().options?.length}>
              <div
                class="flex flex-wrap gap-1.5 pt-0.5"
                role="group"
                aria-label={`Permission: ${el().title}`}
              >
                <For each={el().options ?? []} keyed={(o) => o.id}>
                  {(o) => (
                    <button
                      type="button"
                      class={[
                        'sy-btn sy-btn-sm',
                        {
                          'sy-btn-primary': o().kind === 'allow_once',
                          'sy-btn-soft': o().kind !== 'allow_once' && !isRejectOption(o()),
                          'sy-btn-danger': isRejectOption(o()),
                        },
                      ]}
                      disabled={props.item.state === 'answering'}
                      data-option={o().id}
                      onClick={() => choose(o())}
                    >
                      {o().label}
                    </button>
                  )}
                </For>
              </div>
            </Show>

            <Show when={props.item.state === 'answering'}>
              <div
                class="flex min-w-0 items-center gap-2 fs-11.5 text-[var(--sy-text-secondary)]"
                role="status"
              >
                <span class="sy-spinner shrink-0" style={{ width: '10px', height: '10px' }} />
                <Tooltip text={props.item.answer} wrap>
                  <span class="min-w-0 truncate">Sending &ldquo;{props.item.answer}&rdquo;…</span>
                </Tooltip>
              </div>
            </Show>
          </section>
        </Match>
      </Switch>
    </div>
  );
}

export default ElicitationCard;
