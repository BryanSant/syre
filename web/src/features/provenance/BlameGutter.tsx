import { For, Match, Show, Switch, createEffect, createSignal } from 'solid-js';
import { useApp } from '../../core/app-context';
import { Contained } from '../../shared/Contained';
import { Icon } from '../../shared/Icon';
import { Popover } from '../../shared/Popover';
import { safeHttpUrl } from '../../shared/safe-url';
import { blameCell, blameLabel, blameTone, commentMeta, commentWhere, confidenceText, mergeHue, turnHref, workHref } from './blame-logic';
import type { FileBlame, LineBlame } from './provenance.models';
import { errorText } from '../../shared/error-text';

/** The gutter's width in px. */
export const BLAME_GUTTER_PX = 188;

const HUES = ['var(--sy-blue)', 'var(--sy-green)', 'var(--sy-amber)', 'var(--sy-violet)', 'var(--sy-thinking-pink)', 'var(--sy-red)'];

/** Where blame is read: a repo's file at a commit the hub has. */
export interface BlameAt {
  repo: string;
  path: string;
  commit: string;
}

/** The hover/click detail of one line: who wrote it, the prompt, the decisions, the review comments on it. */
function BlameDetail(props: { at: BlameAt; line: number; onNavigate: (href: string) => void }) {
  const app = useApp();
  const [state, setState] = createSignal<{ loading: true } | { blame: LineBlame } | { error: string }>({ loading: true });
  createEffect(
    () => ({ ...props.at, line: props.line }),
    (q) => {
      let live = true;
      setState({ loading: true });
      app.provenanceApi
        .blameLine(q.repo, { path: q.path, line: q.line, commit: q.commit })
        .then((b) => live && setState({ blame: b }))
        .catch((e: unknown) => live && setState({ error: errorText(e, 'Blame failed') }));
      return () => {
        live = false;
      };
    },
  );
  return (
    <div class="flex w-[min(380px,calc(100vw-32px))] flex-col gap-2 p-3 fs-12" data-testid="blame-detail">
      <Switch>
        <Match when={'loading' in state()}>
          <span class="text-[var(--sy-text-muted)]" role="status">
            Looking up line {props.line}…
          </span>
        </Match>
        <Match when={(() => { const s = state(); return 'error' in s ? s.error : undefined; })()}>
          {(err) => (
            <span class="text-[var(--sy-red)]" role="alert">
              {err()}
            </span>
          )}
        </Match>
        <Match when={(() => { const s = state(); return 'blame' in s ? s.blame : undefined; })()}>
          {(b) => (
            <>
              <div class="flex items-center gap-1.5">
                <span
                  class={[
                    'rounded-full px-1.5 fs-10.5 font-semibold uppercase tracking-wide',
                    {
                      'bg-[var(--sy-green-soft)] text-[var(--sy-green)]': b().confidence === 'exact',
                      'bg-[var(--sy-blue-soft)] text-[var(--sy-blue)]': b().confidence === 'trailer',
                      'bg-[var(--sy-amber-soft)] text-[var(--sy-amber-fg)]': b().confidence === 'fingerprint',
                      'bg-[var(--sy-raised)] text-[var(--sy-text-muted)]': b().confidence === 'none',
                    },
                  ]}
                  data-testid="blame-confidence"
                >
                  {b().confidence === 'fingerprint' ? 'probable' : b().confidence}
                </span>
                <span class="text-[var(--sy-text-secondary)]">{confidenceText(b().confidence)}</span>
              </div>
              <Show when={b().match}>
                {(m) => (
                  <span class="text-[var(--sy-text-muted)]">
                    {m().context} of {m().of} lines around it agree
                  </span>
                )}
              </Show>
              <Show when={b().merge}>
                {(m) => (
                  <>
                    <Show when={m().issue_title}>
                      <div class="font-semibold text-[var(--sy-text)]">{m().issue_title}</div>
                    </Show>
                    <Show when={b().hunk?.prompt}>
                      {(p) => <blockquote class="m-0 border-l-2 border-[var(--sy-hairline)] pl-2 text-[var(--sy-text-secondary)] whitespace-pre-wrap break-words">{p()}</blockquote>}
                    </Show>
                    <Show when={m().summary}>
                      {(s) => <p class="m-0 text-[var(--sy-text-secondary)] whitespace-pre-wrap break-words">{s()}</p>}
                    </Show>
                    <Show when={m().decisions.length > 0}>
                      <ul class="m-0 list-none space-y-1 p-0" aria-label="Pinned decisions">
                        <For each={m().decisions} keyed={(d) => d.id}>
                          {(d) => (
                            <li class="flex gap-1.5">
                              <Icon name="bookmark" size={11} class="mt-0.5 shrink-0 text-[var(--sy-amber)]" />
                              <span class="break-words">{d().body}</span>
                            </li>
                          )}
                        </For>
                      </ul>
                    </Show>
                    <Show when={(b().comments ?? []).length > 0}>
                      <ul class="m-0 list-none space-y-1.5 p-0" aria-label="Review comments" data-testid="blame-comments">
                        <For each={b().comments ?? []} keyed={(c) => c.id}>
                          {(c) => (
                            <li class="flex gap-1.5" data-testid="blame-comment" data-anchor={c().anchor} data-status={c().status}>
                              <Icon name="eye" size={11} class="mt-0.5 shrink-0 text-[var(--sy-blue)]" />
                              <span class="flex min-w-0 flex-col gap-0.5">
                                <span class="fs-11 text-[var(--sy-text-muted)]">
                                  {c().author} {commentWhere(c())} · {commentMeta(c())}
                                </span>
                                <span class="break-words text-[var(--sy-text-secondary)] whitespace-pre-wrap">{c().body}</span>
                              </span>
                            </li>
                          )}
                        </For>
                      </ul>
                    </Show>
                    <div class="flex flex-wrap gap-1.5 pt-1">
                      <Show when={b().hunk?.chat_sid || m().chat_sid}>
                        {(chat) => (
                          <a
                            class="sy-btn sy-btn-sm sy-btn-soft"
                            href={safeHttpUrl(turnHref(chat(), b().hunk?.turn_id))}
                            data-testid="blame-open-turn"
                            onClick={(e) => {
                              e.preventDefault();
                              props.onNavigate(turnHref(chat(), b().hunk?.turn_id));
                            }}
                          >
                            <Icon name="agent-history" size={11} /> {b().hunk?.seq ? `Turn ${b().hunk!.seq}` : 'Chat'}
                          </a>
                        )}
                      </Show>
                      <Show when={workHref(m())}>
                        {(href) => (
                          <a
                            class="sy-btn sy-btn-sm sy-btn-soft"
                            href={safeHttpUrl(href())}
                            data-testid="blame-open-issue"
                            onClick={(e) => {
                              e.preventDefault();
                              props.onNavigate(href());
                            }}
                          >
                            <Icon name="list-todo" size={11} /> Issue
                          </a>
                        )}
                      </Show>
                    </div>
                  </>
                )}
              </Show>
              <Show when={b().note}>
                {(n) => <p class="m-0 text-[var(--sy-text-muted)]">{n()}</p>}
              </Show>
            </>
          )}
        </Match>
      </Switch>
    </div>
  );
}

export interface BlameCellProps {
  blame: FileBlame;
  at: BlameAt;
  line: number | null;
  firstVisible: boolean;
  onNavigate: (href: string) => void;
}

/**
 * One row of the Agent Blame gutter: a bar in the color of the work that wrote the line,
 * and on a range's first line (or the first line in view) its label, which opens the
 * line's detail. Exact and trailer ranges are solid (a trailer's is marked), a
 * fingerprint's dashed and faded: probable, never shown as certain.
 */
export function BlameCell(props: BlameCellProps) {
  const cell = () => blameCell(props.blame.ranges, props.line, props.firstVisible);
  return (
    <Show when={cell()} fallback={<span class="block h-full" />}>
      {(c) => {
        const merge = () => props.blame.merges[c().range.merge];
        const tone = () => blameTone(c().range.confidence);
        const color = () => HUES[mergeHue(c().range.merge)];
        return (
          <span
            class={['flex h-full items-center gap-1 pl-1.5 pr-1 fs-10.5', { 'opacity-60 italic': tone() === 'probable' }]}
            style={{
              'border-left': `2px ${tone() === 'probable' ? 'dashed' : 'solid'} ${color()}`,
            }}
            data-testid="blame-cell"
            data-confidence={c().range.confidence}
            data-merge={c().range.merge}
          >
            <Show when={c().label}>
              <Contained name="Blame" inline>
                <Popover
                  label={`Who wrote line ${props.line}`}
                  placement="bottom-start"
                  triggerClass="min-w-0 truncate text-left text-[var(--sy-text-secondary)] hover:text-[var(--sy-text)] cursor-pointer sy-focusable rounded"
                  triggerTestId="blame-label"
                  triggerAriaLabel={`${blameLabel(c().range, merge())}, ${confidenceText(c().range.confidence)}`}
                  trigger={
                    <span title={confidenceText(c().range.confidence)}>
                      {tone() === 'probable' ? '~ ' : ''}
                      {blameLabel(c().range, merge())}
                      {tone() === 'trailer' ? ' ᵗ' : ''}
                    </span>
                  }
                >
                  <BlameDetail at={props.at} line={props.line ?? 1} onNavigate={props.onNavigate} />
                </Popover>
              </Contained>
            </Show>
          </span>
        );
      }}
    </Show>
  );
}
