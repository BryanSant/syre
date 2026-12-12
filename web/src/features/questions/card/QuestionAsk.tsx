import { For, Show, createEffect, createMemo, createSignal } from 'solid-js';
import type { QuestionContextTurns, QuestionRef } from '../../../core/models/question.models';
import { useApp } from '../../../core/app-context';
import { DisclosureButton } from '../../../shared/disclosure/Disclosure';
import { Icon } from '../../../shared/Icon';
import { MarkdownView } from '../../../shared/MarkdownView';
import { Collapse } from '../../../shared/motion/Collapse';
import { safeHttpUrl } from '../../../shared/safe-url';
import { agentName, splitLongContext } from '../question-shape';
import { PermissionDetail } from './PermissionDetail';
import type { QuestionCardState } from './question-card-state';

function refIcon(r: QuestionRef): string {
  switch (r.kind) {
    case 'issue':
      return 'list-todo';
    case 'pr':
      return 'git-branch';
    case 'file':
      return 'file';
    case 'machine':
      return 'server';
    case 'question':
      return 'question';
    default:
      return 'tasks';
  }
}

interface QuestionAskProps {
  card: QuestionCardState;
  titleId: string;
}

/**
 * What is asked, top to bottom: the ask as a headline, what rides on it, a permission's
 * command, the agent's recommendation in its own words, the context (collapsed when it is
 * only the end of the agent's message), and the references as cards.
 */
export function QuestionAsk(props: QuestionAskProps) {
  const app = useApp();
  const q = () => props.card.question();
  const waiting = createMemo(() => q().blocks ?? []);
  const highImpact = createMemo(() => (q().impact ?? '').trim().toLowerCase() === 'high');
  const hardToReverse = createMemo(
    () => (q().reversibility ?? '').trim().toLowerCase() === 'hard_to_reverse',
  );
  const refs = createMemo(() => q().refs ?? []);
  const [openRef, setOpenRef] = createSignal('');

  // The context starts as its kind and layout say (question-shape's askContext) and follows
  // the user's toggle after; a card reused for another question starts over.
  const [toggled, setToggled] = createSignal<{ id: string; open: boolean } | null>(null);
  const contextOpen = createMemo(() => {
    const t = toggled();
    return t && t.id === q().id ? t.open : !!props.card.context()?.open;
  });

  // For long messages (> 3.5K chars), show the closing section first and let the user
  // expand the earlier part of the message in place.
  const [fullExpandedFor, setFullExpandedFor] = createSignal('');
  const contextSplit = createMemo(() => {
    const text = q().context ?? '';
    return text ? splitLongContext(text) : null;
  });
  const showFullContext = createMemo(() => !contextSplit() || fullExpandedFor() === q().id);

  // On-demand preceding conversation turns for multi-turn back-references in the Decisions dialog.
  const [turnsOpenFor, setTurnsOpenFor] = createSignal('');
  const [turnsLoading, setTurnsLoading] = createSignal(false);
  const [turnsCache, setTurnsCache] = createSignal<{ id: string; data: QuestionContextTurns } | null>(null);
  const turnsOpen = createMemo(() => turnsOpenFor() === q().id);
  const turnsData = createMemo(() => {
    const c = turnsCache();
    return c && c.id === q().id ? c.data : null;
  });
  const canLoadTurns = createMemo(() => props.card.detail() && !!(q().chat_id || q().task_id));

  const toggleTurns = () => {
    const id = q().id;
    if (turnsOpen()) {
      setTurnsOpenFor('');
      return;
    }
    setTurnsOpenFor(id);
    if (turnsData() || turnsLoading()) return;
    setTurnsLoading(true);
    void app.api
      .getQuestionTurns(id)
      .then((data) => {
        if (q().id === id) setTurnsCache({ id, data });
      })
      .catch((err: unknown) => {
        const msg = err instanceof Error ? err.message : 'Could not load earlier turns';
        if (q().id === id) setTurnsCache({ id, data: { available: false, reason: msg } });
      })
      .finally(() => {
        if (q().id === id) setTurnsLoading(false);
      });
  };

  createEffect(
    () => q().id,
    () => {
      setOpenRef('');
      setTurnsLoading(false);
    },
  );

  return (
    <>
      <h2 id={props.titleId} class="sy-q-ask" data-testid="question-title">
        {q().prompt}
      </h2>

      <Show when={highImpact() || hardToReverse() || waiting().length > 0}>
        <div class="flex flex-col gap-1.5">
          <div class="flex flex-wrap items-center gap-1.5" data-testid="question-metadata-pills">
            <Show when={highImpact()}>
              <span class="sy-q-pill" data-tone="amber" data-testid="question-impact-badge">
                High impact
              </span>
            </Show>
            <Show when={hardToReverse()}>
              <span class="sy-q-pill" data-tone="red" data-testid="question-reversibility-badge">
                Hard to reverse
              </span>
            </Show>
            <Show when={waiting().length > 0}>
              <span class="sy-q-pill" data-testid="question-blocks-badge">
                Blocks {waiting().length}
              </span>
            </Show>
          </div>
          <Show when={waiting().length > 0}>
            <p class="m-0 fs-11.5 text-[var(--sy-text-muted)]" data-testid="question-waiting">
              Waiting: {waiting().join(' · ')}
            </p>
          </Show>
        </div>
      </Show>

      <Show when={q().permission}>{(p) => <PermissionDetail permission={p()} />}</Show>

      <Show when={props.card.recommendation()}>
        {(rec) => (
          <div class="sy-q-rec" data-testid="question-recommendation">
            <div class="sy-q-label">{agentName(q())} recommends</div>
            <div>“{rec()}”</div>
          </div>
        )}
      </Show>

      <Show when={canLoadTurns()}>
        <div class="min-w-0">
          <DisclosureButton
            class="sy-q-quiet"
            expanded={turnsOpen()}
            data-testid="question-earlier-turns-toggle"
            onClick={toggleTurns}
          >
            {turnsOpen() ? 'Hide earlier turns' : 'Show earlier turns'}
          </DisclosureButton>
          <Collapse when={turnsOpen()}>
            <section class="sy-q-earlier-turns mt-1.5 space-y-2.5" data-testid="question-earlier-turns">
              <Show when={turnsLoading()}>
                <div class="flex items-center gap-2 fs-12 text-[var(--sy-text-muted)]">
                  <span class="sy-spinner" style={{ width: '10px', height: '10px' }} />
                  Loading earlier turns…
                </div>
              </Show>
              <Show when={!turnsLoading() && turnsData()}>
                {(data) => (
                  <Show
                    when={data().available && (data().turns?.length ?? 0) > 0}
                    fallback={
                      <p class="m-0 fs-12 text-[var(--sy-text-muted)]" data-testid="question-earlier-turns-empty">
                        {data().reason || 'No earlier turns in this session.'}
                      </p>
                    }
                  >
                    <Show when={data().truncated}>
                      <p class="m-0 fs-11 text-[var(--sy-text-muted)]">Showing the most recent earlier turns</p>
                    </Show>
                    <For each={data().turns ?? []} keyed={false}>
                      {(turn) => (
                        <div class="sy-q-turn" data-role={turn().role} data-testid="question-earlier-turn">
                          <div class="sy-q-label">
                            {turn().role === 'user' ? 'You' : agentName(q())}
                          </div>
                          <MarkdownView content={turn().text} />
                        </div>
                      )}
                    </For>
                  </Show>
                )}
              </Show>
            </section>
          </Collapse>
        </div>
      </Show>

      <Show when={props.card.context()}>
        {(ctx) => (
          <div class="min-w-0">
            <DisclosureButton
              class="sy-q-quiet"
              expanded={contextOpen()}
              data-testid="question-context-toggle"
              onClick={() => setToggled({ id: q().id, open: !contextOpen() })}
            >
              {q().source === 'prose' ? `${contextOpen() ? 'Hide' : 'Show'} ${ctx().label}` : ctx().label}
            </DisclosureButton>
            <Collapse when={contextOpen()}>
              <section class="sy-q-context mt-1.5 space-y-2" data-testid="question-context">
                <Show when={contextSplit()}>
                  {(split) => (
                    <button
                      type="button"
                      class="sy-q-quiet sy-q-expand-earlier"
                      data-testid="question-context-expand-earlier"
                      onClick={() => setFullExpandedFor((cur) => (cur === q().id ? '' : q().id))}
                    >
                      {showFullContext()
                        ? 'Collapse earlier part of message'
                        : `Show earlier in this message (${split().earlierLines} lines)`}
                    </button>
                  )}
                </Show>
                <Show when={q().context}>
                  {(text) => (
                    <MarkdownView content={showFullContext() ? text() : (contextSplit()?.recent ?? text())} />
                  )}
                </Show>
                <Show when={q().why_now}>
                  {(why) => (
                    <div class="flex gap-1.5">
                      <span class="shrink-0 font-medium text-[var(--sy-text)]">Why now:</span>
                      <MarkdownView content={why()} />
                    </div>
                  )}
                </Show>
              </section>
            </Collapse>
          </div>
        )}
      </Show>

      <Show when={refs().length > 0}>
        <ul
          class="flex flex-wrap gap-1.5 m-0 p-0 list-none"
          data-testid="question-refs"
          aria-label="References"
        >
          <For each={refs()} keyed={(r) => r.ref}>
            {(r) => (
              <li class="max-w-full">
                <button
                  type="button"
                  class={[
                    'sy-btn sy-btn-sm max-w-full !h-auto min-h-[max(26px,var(--sy-hit))] py-1 text-left',
                    { 'sy-btn-soft': !!r().resolved },
                  ]}
                  aria-expanded={openRef() === r().ref ? 'true' : 'false'}
                  data-ref={r().ref}
                  onClick={() => setOpenRef((cur) => (cur === r().ref ? '' : r().ref))}
                >
                  <Icon name={refIcon(r())} size={11} />
                  <span class="font-mono-ide">{r().ref}</span>
                  <Show when={r().title && r().title !== r().ref}>
                    <span class="truncate max-w-[240px]">{r().title}</span>
                  </Show>
                  <Show when={r().status}>
                    {(st) => <span class="fs-10 text-[var(--sy-text-secondary)]">{st()}</span>}
                  </Show>
                </button>
                <Show when={openRef() === r().ref && (r().excerpt || r().url)}>
                  <div
                    class="mt-1 max-w-[440px] rounded-[var(--sy-radius-md)] bg-[var(--sy-surface-3)] px-2.5 py-2 fs-11.5 text-[var(--sy-text-secondary)]"
                    data-testid="question-ref-detail"
                  >
                    {r().excerpt}
                    <Show when={safeHttpUrl(r().url)}>
                      {(url) => (
                        <a
                          class="block mt-1 text-[var(--sy-blue)] underline"
                          href={url()}
                          target="_blank"
                          rel="noopener noreferrer"
                        >
                          Open
                        </a>
                      )}
                    </Show>
                  </div>
                </Show>
              </li>
            )}
          </For>
        </ul>
      </Show>
    </>
  );
}
