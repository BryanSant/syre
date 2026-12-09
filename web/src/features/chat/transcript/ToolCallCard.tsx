import { For, Match, Show, Switch, createMemo, createSignal, createUniqueId } from 'solid-js';
import { useApp } from '../../../core/app-context';
import type { ShownToolCall, ToolCallKind } from '../../../core/models/agent-chat.models';
import { toolCallTone, toolToneClass } from '../../../core/state/chat-activity';
import { stripTerminal } from '../../../core/state/agent-text';
import type { ToolItem } from '../../../core/state/chat-transcript';
import { PathChip } from '../../../shared/file-path/PathChip';
import { isWriteCall, viewerCall } from '../../../shared/file-viewer/file-view-model';
import { useTranscriptHost } from '../../../shared/file-viewer/transcript-source';
import { DisclosureButton } from '../../../shared/disclosure/Disclosure';
import { Icon } from '../../../shared/Icon';
import { Collapse } from '../../../shared/motion/Collapse';
import { MarkdownView } from '../../../shared/MarkdownView';
import { Tooltip } from '../../../shared/Tooltip';
import { ChatImages } from './ChatImages';
import { AgentLinkChip, resolveAgentLinks } from './SessionLinks';
import { ActivityStamp } from './ActivityStamp';
import {
  type AnsiSpan,
  type DiffLine,
  type FileDiff,
  type ToolView,
  ansiSpans,
  clipLines,
  shortCommand,
  tidyOutput,
  toolView,
} from './tool-view';
import './ToolCallCard.css';
import { safeHttpUrl } from '../../../shared/safe-url';

export function toolIcon(kind: ToolCallKind | undefined, name = ''): string {
  switch (toolCallTone(kind, name)) {
    case 'read':
      return 'file';
    case 'edit':
      return 'file-edit';
    case 'shell':
      return 'shell';
    case 'search':
      return 'search';
    case 'websearch':
    case 'fetch':
      return 'globe';
    case 'think':
    case 'agent':
      return 'brain';
    case 'skill':
      return 'sparkle';
    case 'other':
      return 'wrench';
  }
}

type ToolBadge =
  | { kind: 'diff'; add: number; del: number }
  | { kind: 'exit'; code: number; failed: boolean }
  | { kind: 'text'; text: string };

/** A diff longer than this shows its first lines until expanded. */
const DIFF_LINES_SHOWN = 160;

function filePathOf(p: string): string {
  return p.split(' → ').pop() || p;
}

function prettyJson(raw: string): string {
  try {
    return JSON.stringify(JSON.parse(raw), null, 2);
  } catch {
    return raw;
  }
}

function AnsiSpansView(props: { text: string }) {
  const spans = createMemo<AnsiSpan[]>(() => ansiSpans(props.text));
  return (
    <For each={spans()} keyed={false}>
      {(s) => <span class={s().cls || undefined}>{s().text}</span>}
    </For>
  );
}

export interface ToolCallCardProps {
  call: ShownToolCall;
  /** UTC start time of the tool call (falls back to call.started_at). */
  startedAt?: string;
  /** UTC end time of the tool call (falls back to call.ended_at). */
  endedAt?: string;
  /** Monotonic duration in ms (falls back to call.duration_ms). */
  durationMs?: number;
  /** Sub-agent tool calls nested under this call (parent_tool_call_id === call.id). */
  children?: readonly ToolItem[];
  /** Rendered inside a parent tool card. */
  nested?: boolean;
  /** Starts expanded. */
  open?: boolean;
  class?: string;
}

/**
 * One tool call: icon by kind, title, live status, and a body formatted for people
 * (tool-view.ts): a shell command with output & exit code, an edit diff, a read's path
 * and range, a search's pattern, a sub-agent's prompt & result, plus a Raw toggle.
 */
export function ToolCallCard(props: ToolCallCardProps) {
  const app = useApp();
  const host = useTranscriptHost();

  const [expanded, setExpanded] = createSignal(() => !!props.open);
  const [raw, setRaw] = createSignal(false);
  const [showAll, setShowAll] = createSignal(false);
  const bodyId = `sy-tool-${createUniqueId()}`;

  const childItems = () => props.children ?? [];
  const startedAt = () => props.call.started_at || props.startedAt;
  const endedAt = () => props.call.ended_at || props.endedAt;
  const durationMs = () => props.call.duration_ms ?? props.durationMs;
  const showTimestamps = () => app.chatActivityPref.showTimestamps();
  const roots = createMemo(() => app.pathRoots.peek(host?.source()));
  const view = createMemo<ToolView>(() => toolView(props.call));
  const links = createMemo(() => resolveAgentLinks(props.call.links ?? []));
  const tone = createMemo(() => toolCallTone(props.call.kind, props.call.name));
  const icon = createMemo(() => toolIcon(props.call.kind, props.call.name));

  const header = createMemo<{ text: string; strong?: string; code?: string; path?: string }>(() => {
    const v = view();
    const c = props.call;
    if (v.shape === 'shell') {
      if (v.description) return { text: v.description };
      const short = shortCommand(v.command);
      return short ? { text: 'Shell command: ', code: short } : { text: 'Shell command' };
    }
    if (v.shape === 'skill') return { text: 'Using skill: ', strong: v.skill };
    if (v.shape === 'agent' && v.description) return { text: `Agent: ${v.description}` };
    const titled = (c.title || '').match(/^(\w[\w ]*):\s+(.+)$/);
    if (v.shape === 'read' && v.path) return { text: titled?.[1] ?? 'Read', path: v.path };
    if (v.shape === 'edit' && v.files.length === 1 && v.files[0].path) {
      return { text: titled?.[1] ?? 'Edit', path: filePathOf(v.files[0].path) };
    }
    return { text: c.title || c.name || 'tool' };
  });

  const headerFullText = createMemo(() => {
    const h = header();
    return `${h.text}${h.strong ?? ''}${h.code ?? ''}`;
  });

  const badge = createMemo<ToolBadge | null>(() => {
    const v = view();
    if (v.shape === 'edit') {
      const add = v.files.reduce((n, f) => n + f.added, 0);
      const del = v.files.reduce((n, f) => n + f.removed, 0);
      return { kind: 'diff', add, del };
    }
    const ec = v.shape === 'shell' ? v.exitCode : (props.call.exit_code ?? null);
    if (ec !== null && ec !== 0) {
      return { kind: 'exit', code: ec, failed: props.call.status === 'failed' };
    }
    const n = childItems().length;
    if (n > 0) return { kind: 'text', text: `${n} ${n === 1 ? 'step' : 'steps'}` };
    const imgs = props.call.images?.length ?? 0;
    if (imgs > 0) {
      return { kind: 'text', text: `${imgs} ${imgs === 1 ? 'image' : 'images'}` };
    }
    return null;
  });

  const clipped = createMemo(() => {
    const v = view();
    return v.shape === 'shell' && !showAll() ? clipLines(v.output) : null;
  });

  const hits = createMemo<number | null>(() => {
    const v = view();
    if (v.shape !== 'search' || !v.output.trim()) return null;
    const m = v.output.match(/^Found (\d+) (?:files?|matches|results?)/i);
    return m ? Number(m[1]) : null;
  });

  const statusClass = createMemo(() => {
    const s = props.call.status;
    if (s === 'running' || s === 'pending') return 'running';
    if (s === 'completed') return 'completed';
    if (s === 'failed') return view().shape === 'shell' ? 'nonzero' : 'failed';
    return 'other';
  });

  const statusLabel = createMemo(() => {
    switch (statusClass()) {
      case 'running':
        return props.call.status === 'pending' ? 'Pending' : 'Running';
      case 'completed':
        return 'Completed';
      case 'nonzero':
        return 'Exited non-zero';
      case 'failed':
        return 'Failed';
      default:
        return 'Stopped';
    }
  });

  const rawOutput = createMemo(() => {
    const out = props.call.output ?? '';
    return stripTerminal(raw() ? out : tidyOutput(out));
  });

  const openEdit = (p: string) => {
    const call = props.call;
    app.fileViewer.open({
      source: host?.source() ?? null,
      path: filePathOf(p),
      mode: isWriteCall(call) ? 'file' : 'diff',
      call: viewerCall(call),
    });
  };

  const openRead = (p: string) => {
    const call = props.call;
    const offset = Number(/"offset"\s*:\s*(\d+)/.exec(call.input ?? '')?.[1] ?? 0);
    app.fileViewer.open({
      source: host?.source() ?? null,
      path: p,
      mode: 'file',
      call: viewerCall(call),
      line: offset > 1 ? offset : undefined,
    });
  };

  const openMarkdownFile = (path: string, line?: number) => {
    app.fileViewer.open({
      source: host?.source() ?? null,
      path,
      mode: 'file',
      line,
    });
  };

  const shownLines = (f: FileDiff): DiffLine[] =>
    showAll() || f.lines.length <= DIFF_LINES_SHOWN ? f.lines : f.lines.slice(0, DIFF_LINES_SHOWN);

  const renderNestedSteps = () => (
    <div data-testid="tool-children">
      <div class="mb-1 fs-10.5 uppercase tracking-wide text-[var(--sy-text-muted)]">
        Steps ({childItems().length})
      </div>
      <div class="border-l-2 border-[var(--sy-hairline)] pl-2.5 space-y-1.5">
        <For each={childItems()} keyed={(ch) => ch.key}>
          {(ch) => (
            <ToolCallCard
              call={ch().call}
              startedAt={ch().at}
              endedAt={ch().endedAt}
              durationMs={ch().durationMs}
              children={ch().children ?? []}
              nested={true}
            />
          )}
        </For>
      </div>
    </div>
  );

  const renderRawBody = () => (
    <>
      <Show when={props.call.paths?.length}>
        <div class="flex flex-wrap gap-1">
          <For each={props.call.paths ?? []}>
            {(p) => (
              <PathChip
                inline
                class="rounded-full bg-[var(--sy-raised)] px-2 py-0.5 font-mono-ide fs-10.5 text-[var(--sy-text-secondary)]"
                path={p}
                roots={roots()}
                chars={56}
              />
            )}
          </For>
        </div>
      </Show>
      <Show when={props.call.input}>
        {(inp) => (
          <div>
            <div class="mb-1 fs-10.5 uppercase tracking-wide text-[var(--sy-text-muted)]">Input</div>
            <pre
              class="max-h-56 overflow-auto rounded-[var(--sy-radius-md)] bg-[var(--sy-surface-well)] p-2.5 font-mono-ide fs-11 leading-relaxed text-[var(--sy-text-code)] whitespace-pre-wrap break-words"
              data-testid="tool-raw-input"
            >
              {prettyJson(inp())}
            </pre>
          </div>
        )}
      </Show>
      <Show when={props.call.output}>
        <div>
          <div class="mb-1 fs-10.5 uppercase tracking-wide text-[var(--sy-text-muted)]">Output</div>
          <pre class="max-h-72 overflow-auto rounded-[var(--sy-radius-md)] bg-[var(--sy-surface-well)] p-2.5 font-mono-ide fs-11 leading-relaxed text-[var(--sy-text-code)] whitespace-pre-wrap break-words">
            {rawOutput()}
          </pre>
        </div>
      </Show>
      <Show
        when={
          !props.call.input &&
          !props.call.output &&
          !props.call.paths?.length &&
          !props.call.images?.length
        }
      >
        <div class="fs-11.5 text-[var(--sy-text-muted)]">No details reported.</div>
      </Show>
    </>
  );

  return (
    <div
      class={['block min-w-0', props.class]}
      data-testid="tool-call-card"
    >
      <div
        class={[
          'rounded-[var(--sy-radius-lg)] fs-12',
          props.nested
            ? 'bg-[var(--sy-surface-card)] border border-[var(--sy-hairline)]'
            : 'bg-[var(--sy-surface-1)]',
        ]}
        data-tool-status={props.call.status}
        data-tool-shape={view().shape}
      >
        <DisclosureButton
          class="sy-hit flex w-full items-center gap-2.5 rounded-[var(--sy-radius-lg)] px-3 py-2 text-left hover:bg-[var(--sy-raised)] transition-colors"
          expanded={expanded()}
          aria-controls={bodyId}
          onClick={() => setExpanded((v) => !v)}
        >
          <span class={['shrink-0', toolToneClass(tone()) ?? 'text-[var(--sy-text-secondary)]']}>
            <Icon name={icon()} size={16} />
          </span>
          <Show
            when={header().path}
            fallback={
              <Tooltip text={headerFullText()} wrap whenTruncated triggerClass="flex-1 min-w-0">
                <span class="flex-1 min-w-0 truncate text-[var(--sy-text)]" data-testid="tool-title">
                  {header().text}
                  <Show when={header().strong}>
                    {(s) => <b class="font-semibold">{s()}</b>}
                  </Show>
                  <Show when={header().code}>
                    {(c) => (
                      <code class="font-mono-ide fs-11.5 text-[var(--sy-text-secondary)]">
                        {c()}
                      </code>
                    )}
                  </Show>
                </span>
              </Tooltip>
            }
          >
            {(hp) => (
              <span
                class="flex-1 min-w-0 flex items-baseline gap-1.5 text-[var(--sy-text)]"
                data-testid="tool-title"
              >
                <span class="shrink-0">{header().text} </span>
                <PathChip
                  class="flex-1 font-mono-ide fs-11.5 text-[var(--sy-text-secondary)]"
                  path={hp()}
                  roots={roots()}
                />
              </span>
            )}
          </Show>
          <Show when={badge()}>
            {(b) => (
              <Switch>
                <Match when={b().kind === 'diff' ? (b() as Extract<ToolBadge, { kind: 'diff' }>) : undefined}>
                  {(d) => (
                    <span
                      class="shrink-0 inline-flex items-center gap-1 font-mono-ide fs-10.5 tabular-nums"
                      data-testid="tool-badge"
                    >
                      <span class="text-[var(--sy-green)]">+{d().add}</span>
                      <span class="text-[var(--sy-red)]">−{d().del}</span>
                    </span>
                  )}
                </Match>
                <Match when={b().kind === 'exit' ? (b() as Extract<ToolBadge, { kind: 'exit' }>) : undefined}>
                  {(e) => (
                    <span
                      class={[
                        'shrink-0 rounded px-1.5 py-0.5 font-mono-ide fs-10.5 tabular-nums',
                        e().failed
                          ? 'bg-[var(--sy-red-soft)] text-[var(--sy-danger-fg)]'
                          : 'bg-[var(--sy-amber-soft)] text-[var(--sy-amber-fg)]',
                      ]}
                      data-testid="tool-badge"
                    >
                      exit {e().code}
                    </span>
                  )}
                </Match>
                <Match when={b().kind === 'text' ? (b() as Extract<ToolBadge, { kind: 'text' }>) : undefined}>
                  {(t) => (
                    <span class="shrink-0 font-mono-ide fs-10.5 text-[var(--sy-text-muted)]" data-testid="tool-badge">
                      {t().text}
                    </span>
                  )}
                </Match>
              </Switch>
            )}
          </Show>
          <ActivityStamp
            at={startedAt()}
            endedAt={endedAt()}
            durationMs={durationMs()}
            showTime={showTimestamps()}
            showDuration={true}
          />
          <Show when={props.call.title && props.call.name}>
            <span class="hidden sm:inline font-mono-ide fs-10.5 text-[var(--sy-text-muted)] shrink-0">
              {props.call.name}
            </span>
          </Show>
          <span class="shrink-0 inline-flex items-center" aria-label={statusLabel()} role="img">
            <Switch
              fallback={
                <span class="h-2 w-2 rounded-full border border-[var(--sy-text-muted)]" />
              }
            >
              <Match when={statusClass() === 'running'}>
                <span
                  class="sy-spinner text-[var(--sy-blue)]"
                  style={{ width: '11px', height: '11px' }}
                />
              </Match>
              <Match when={statusClass() === 'completed'}>
                <span class="text-[var(--sy-green)]">
                  <Icon name="check" size={16} />
                </span>
              </Match>
              <Match when={statusClass() === 'nonzero'}>{null}</Match>
              <Match when={statusClass() === 'failed'}>
                <span class="text-[var(--sy-red)]">
                  <Icon name="x-circle" size={16} />
                </span>
              </Match>
            </Switch>
          </span>
        </DisclosureButton>

        <Show when={props.call.images?.length && !raw()}>
          <div class={['px-3 pb-2.5', { 'pt-0.5': !expanded() }]}>
            <ChatImages images={props.call.images ?? []} />
          </div>
        </Show>

        <Show when={links().length > 0 && !raw()}>
          <div
            class={['flex flex-wrap items-center gap-1.5 px-3 pb-2.5', { 'pt-0.5': !expanded() }]}
            data-testid="tool-links"
          >
            <For each={links()} keyed={(l) => l.key}>
              {(link) => (
                <AgentLinkChip
                  link={link()}
                  source={host?.source()}
                  testId="tool-link"
                  class="max-w-full px-2.5"
                />
              )}
            </For>
          </div>
        </Show>

        <Collapse when={expanded()}>
          <div id={bodyId} class="px-3 pb-3 space-y-2">
            <Show when={!raw()} fallback={renderRawBody()}>
              <Switch fallback={renderRawBody()}>
                <Match
                  when={
                    view().shape === 'shell'
                      ? (view() as Extract<ToolView, { shape: 'shell' }>)
                      : undefined
                  }
                >
                  {(v) => (
                    <div
                      class="sy-term overflow-hidden rounded-[var(--sy-radius-md)] font-mono-ide fs-11 leading-relaxed"
                      data-testid="tool-shell"
                    >
                      <pre
                        class="max-h-40 overflow-auto px-2.5 pt-2 pb-1.5 whitespace-pre-wrap break-words text-[var(--sy-text)]"
                        data-testid="tool-command"
                      >
                        <span class="select-none text-[var(--sy-tool-shell)]">$ </span>
                        {v().command}
                      </pre>
                      <Show when={v().output}>
                        <pre
                          class="max-h-80 overflow-auto border-t border-white/5 px-2.5 py-2 whitespace-pre-wrap break-words"
                          data-testid="tool-output"
                        >
                          <Show
                            when={clipped()}
                            fallback={<AnsiSpansView text={v().output} />}
                          >
                            {(c) => (
                              <>
                                <AnsiSpansView text={c().head} />
                                {'\n'}
                                <button
                                  type="button"
                                  class="my-1 rounded bg-[var(--sy-raised)] px-2 py-0.5 fs-10.5 text-[var(--sy-text-secondary)] hover:bg-[var(--sy-raised-strong)] cursor-pointer sy-focusable"
                                  data-testid="tool-show-all"
                                  onClick={() => setShowAll(true)}
                                >
                                  Show {c().hidden} more lines
                                </button>
                                {'\n'}
                                <AnsiSpansView text={c().tail} />
                              </>
                            )}
                          </Show>
                        </pre>
                      </Show>
                      <Show when={v().exitCode !== null}>
                        <div
                          class={[
                            'border-t border-white/5 px-2.5 py-1 fs-10.5',
                            v().exitCode === 0
                              ? 'text-[var(--sy-text-muted)]'
                              : 'text-[var(--sy-amber-fg)]',
                          ]}
                          data-testid="tool-exit"
                        >
                          exit {v().exitCode}
                        </div>
                      </Show>
                    </div>
                  )}
                </Match>

                <Match
                  when={
                    view().shape === 'edit'
                      ? (view() as Extract<ToolView, { shape: 'edit' }>)
                      : undefined
                  }
                >
                  {(v) => (
                    <>
                      <For each={v().files} keyed={false}>
                        {(f) => (
                          <div
                            class="overflow-hidden rounded-[var(--sy-radius-md)] bg-[var(--sy-surface-well)]"
                            data-testid="tool-diff"
                          >
                            <div class="flex items-center gap-2 border-b border-[var(--sy-border-subtle)] px-2.5 py-1.5 fs-11">
                              <Show
                                when={f().path}
                                fallback={
                                  <span class="min-w-0 flex-1 truncate font-mono-ide text-[var(--sy-text-secondary)]">
                                    file
                                  </span>
                                }
                              >
                                {(fp) => (
                                  <button
                                    type="button"
                                    class="sy-open-file flex-1 font-mono-ide"
                                    data-testid="tool-open-file"
                                    aria-label={`Open ${fp()}`}
                                    onClick={() => openEdit(fp())}
                                  >
                                    <PathChip
                                      class="flex-1"
                                      path={filePathOf(fp())}
                                      roots={roots()}
                                    />
                                    <Icon name="eye" size={14} />
                                  </button>
                                )}
                              </Show>
                              <Show when={f().created}>
                                <span class="text-[var(--sy-text-muted)]">new file</span>
                              </Show>
                              <span class="font-mono-ide text-[var(--sy-green)]">
                                +{f().added}
                              </span>
                              <span class="font-mono-ide text-[var(--sy-red)]">
                                −{f().removed}
                              </span>
                            </div>
                            <div class="max-h-96 overflow-auto font-mono-ide fs-11 leading-[1.55]">
                              <For each={shownLines(f())} keyed={false}>
                                {(l) => (
                                  <Show
                                    when={l().op === '@'}
                                    fallback={
                                      <div
                                        class={[
                                          'flex whitespace-pre-wrap break-words text-[var(--sy-text)]',
                                          {
                                            'sy-diff-add': l().op === '+',
                                            'sy-diff-del': l().op === '-',
                                          },
                                        ]}
                                        data-op={l().op}
                                      >
                                        <span
                                          class="w-5 shrink-0 select-none text-center text-[var(--sy-text-muted)]"
                                          aria-hidden="true"
                                        >
                                          {l().op === ' ' ? '' : l().op === '-' ? '−' : '+'}
                                        </span>
                                        <span class="min-w-0 flex-1 pr-2.5">
                                          {l().text || ' '}
                                        </span>
                                      </div>
                                    }
                                  >
                                    <div class="px-2.5 py-0.5 text-[var(--sy-text-muted)] bg-[var(--sy-field-bg)]">
                                      {l().text || '⋯'}
                                    </div>
                                  </Show>
                                )}
                              </For>
                              <Show when={!showAll() && f().lines.length > DIFF_LINES_SHOWN}>
                                <button
                                  type="button"
                                  class="m-1.5 rounded bg-[var(--sy-raised)] px-2 py-0.5 fs-10.5 text-[var(--sy-text-secondary)] hover:bg-[var(--sy-raised-strong)] cursor-pointer sy-focusable"
                                  onClick={() => setShowAll(true)}
                                >
                                  Show {f().lines.length - DIFF_LINES_SHOWN} more lines
                                </button>
                              </Show>
                            </div>
                          </div>
                        )}
                      </For>
                      <Show when={v().output}>
                        <pre class="max-h-40 overflow-auto rounded-[var(--sy-radius-md)] bg-[var(--sy-surface-well)] p-2.5 font-mono-ide fs-11 leading-relaxed text-[var(--sy-text-code)] whitespace-pre-wrap break-words">
                          {stripTerminal(v().output)}
                        </pre>
                      </Show>
                    </>
                  )}
                </Match>

                <Match
                  when={
                    view().shape === 'read'
                      ? (view() as Extract<ToolView, { shape: 'read' }>)
                      : undefined
                  }
                >
                  {(v) => (
                    <>
                      <div class="flex flex-wrap items-baseline gap-2 fs-11" data-testid="tool-read">
                        <button
                          type="button"
                          class="sy-open-file min-w-0 flex-1 font-mono-ide"
                          data-testid="tool-open-file"
                          aria-label={`Open ${v().path}`}
                          onClick={() => openRead(v().path)}
                        >
                          <PathChip class="flex-1" path={v().path} roots={roots()} />
                          <Icon name="eye" size={14} />
                        </button>
                        <Show when={v().range}>
                          {(range) => <span class="text-[var(--sy-text-muted)]">{range()}</span>}
                        </Show>
                      </div>
                      <Show when={v().output}>
                        <pre class="max-h-72 overflow-auto rounded-[var(--sy-radius-md)] bg-[var(--sy-surface-well)] p-2.5 font-mono-ide fs-11 leading-relaxed text-[var(--sy-text-code)] whitespace-pre">
                          {stripTerminal(v().output)}
                        </pre>
                      </Show>
                    </>
                  )}
                </Match>

                <Match
                  when={
                    view().shape === 'search'
                      ? (view() as Extract<ToolView, { shape: 'search' }>)
                      : undefined
                  }
                >
                  {(v) => (
                    <>
                      <div
                        class="flex flex-wrap items-baseline gap-2 fs-11"
                        data-testid="tool-search"
                      >
                        <code class="md-inline-code font-mono-ide">
                          {v().pattern}
                        </code>
                        <Show when={v().path}>
                          {(sp) => (
                            <span class="min-w-0 text-[var(--sy-text-muted)]">
                              in{' '}
                              <PathChip
                                inline
                                class="font-mono-ide"
                                path={sp()}
                                roots={roots()}
                                chars={60}
                              />
                            </span>
                          )}
                        </Show>
                        <Show when={hits() !== null}>
                          <span class="text-[var(--sy-text-muted)]">
                            {hits()} {hits() === 1 ? 'result' : 'results'}
                          </span>
                        </Show>
                      </div>
                      <Show when={v().output}>
                        <pre class="max-h-72 overflow-auto rounded-[var(--sy-radius-md)] bg-[var(--sy-surface-well)] p-2.5 font-mono-ide fs-11 leading-relaxed text-[var(--sy-text-code)] whitespace-pre-wrap break-words">
                          {stripTerminal(v().output)}
                        </pre>
                      </Show>
                    </>
                  )}
                </Match>

                <Match
                  when={
                    view().shape === 'fetch'
                      ? (view() as Extract<ToolView, { shape: 'fetch' }>)
                      : undefined
                  }
                >
                  {(v) => (
                    <>
                      <div class="space-y-1 fs-11.5" data-testid="tool-fetch">
                        <Show when={v().url}>
                          {(u) => (
                            <Show
                              when={safeHttpUrl(u())}
                              fallback={<span class="break-all font-mono-ide">{u()}</span>}
                            >
                              <a
                                href={u()}
                                target="_blank"
                                rel="noopener noreferrer"
                                class="break-all text-[var(--sy-blue)] underline hover:opacity-80"
                              >
                                {u()}
                              </a>
                            </Show>
                          )}
                        </Show>
                        <Show when={v().query}>
                          {(q) => <div class="text-[var(--sy-text-secondary)]">“{q()}”</div>}
                        </Show>
                      </div>
                      <Show when={v().output}>
                        <div class="max-h-80 overflow-auto rounded-[var(--sy-radius-md)] bg-[var(--sy-surface-card)] p-2.5">
                          <MarkdownView
                            content={v().output}
                            roots={roots()}
                            onOpenFile={openMarkdownFile}
                          />
                        </div>
                      </Show>
                    </>
                  )}
                </Match>

                <Match
                  when={
                    view().shape === 'agent'
                      ? (view() as Extract<ToolView, { shape: 'agent' }>)
                      : undefined
                  }
                >
                  {(v) => (
                    <div class="space-y-2" data-testid="tool-agent">
                      <Show when={v().agentType}>
                        {(at) => (
                          <div class="fs-10.5 uppercase tracking-wide text-[var(--sy-text-muted)]">
                            {at()}
                          </div>
                        )}
                      </Show>
                      <Show when={v().prompt}>
                        <div>
                          <div class="mb-1 fs-10.5 uppercase tracking-wide text-[var(--sy-text-muted)]">
                            Prompt
                          </div>
                          <div class="max-h-56 overflow-auto rounded-[var(--sy-radius-md)] border-l-2 border-[var(--sy-hairline)] pl-3 text-[var(--sy-text-secondary)]">
                            <MarkdownView
                              content={v().prompt}
                              roots={roots()}
                              onOpenFile={openMarkdownFile}
                            />
                          </div>
                        </div>
                      </Show>
                      <Show when={childItems().length > 0}>{renderNestedSteps()}</Show>
                      <Show when={v().output}>
                        <div>
                          <div class="mb-1 fs-10.5 uppercase tracking-wide text-[var(--sy-text-muted)]">
                            Result
                          </div>
                          <div class="max-h-96 overflow-auto">
                            <MarkdownView
                              content={v().output}
                              roots={roots()}
                              onOpenFile={openMarkdownFile}
                            />
                          </div>
                        </div>
                      </Show>
                      <Show when={!v().prompt && !v().output && childItems().length === 0}>
                        <div class="fs-11.5 text-[var(--sy-text-muted)]">No details reported.</div>
                      </Show>
                    </div>
                  )}
                </Match>

                <Match
                  when={
                    view().shape === 'websearch'
                      ? (view() as Extract<ToolView, { shape: 'websearch' }>)
                      : undefined
                  }
                >
                  {(v) => (
                    <div class="space-y-2 fs-11.5" data-testid="tool-websearch">
                      <Show when={v().query}>
                        {(q) => <div class="text-[var(--sy-text-secondary)]">“{q()}”</div>}
                      </Show>
                      <ul class="space-y-1" data-testid="tool-sources">
                        <For each={v().sources} keyed={(s) => s.url}>
                          {(s) => (
                            <li class="min-w-0">
                              <Show
                                when={safeHttpUrl(s().url)}
                                fallback={
                                  <span
                                    class="block truncate font-mono-ide"
                                    title={s().url}
                                  >
                                    {s().title}
                                  </span>
                                }
                              >
                                <a
                                  href={s().url}
                                  target="_blank"
                                  rel="noopener noreferrer"
                                  class="block truncate text-[var(--sy-blue)] underline hover:opacity-80"
                                  title={s().url}
                                >
                                  {s().title}
                                </a>
                              </Show>
                            </li>
                          )}
                        </For>
                      </ul>
                      <Show when={v().output}>
                        <div class="max-h-80 overflow-auto rounded-[var(--sy-radius-md)] bg-[var(--sy-surface-card)] p-2.5">
                          <MarkdownView
                            content={v().output}
                            roots={roots()}
                            onOpenFile={openMarkdownFile}
                          />
                        </div>
                      </Show>
                    </div>
                  )}
                </Match>

                <Match
                  when={
                    view().shape === 'markdown'
                      ? (view() as Extract<ToolView, { shape: 'markdown' }>)
                      : undefined
                  }
                >
                  {(v) => (
                    <div
                      class="max-h-96 overflow-auto rounded-[var(--sy-radius-md)] bg-[var(--sy-surface-card)] p-2.5"
                      data-testid="tool-markdown"
                    >
                      <MarkdownView
                        content={v().output}
                        roots={roots()}
                        onOpenFile={openMarkdownFile}
                      />
                    </div>
                  )}
                </Match>

                <Match
                  when={
                    view().shape === 'skill'
                      ? (view() as Extract<ToolView, { shape: 'skill' }>)
                      : undefined
                  }
                >
                  {(v) => (
                    <div class="space-y-2" data-testid="tool-skill">
                      <Show when={v().args}>
                        <pre class="max-h-40 overflow-auto rounded-[var(--sy-radius-md)] bg-[var(--sy-surface-well)] p-2.5 font-mono-ide fs-11 leading-relaxed text-[var(--sy-text-code)] whitespace-pre-wrap break-words">
                          {v().args}
                        </pre>
                      </Show>
                      <Show when={v().output}>
                        <div class="fs-11.5 text-[var(--sy-text-secondary)] break-words">
                          {stripTerminal(v().output)}
                        </div>
                      </Show>
                    </div>
                  )}
                </Match>
              </Switch>

              <Show when={view().shape !== 'agent' && childItems().length > 0}>
                {renderNestedSteps()}
              </Show>
            </Show>

            <Show when={view().shape !== 'generic'}>
              <div class="flex justify-end">
                <button
                  type="button"
                  class="rounded px-1.5 py-0.5 fs-10.5 text-[var(--sy-text-muted)] hover:bg-[var(--sy-raised)] hover:text-[var(--sy-text-secondary)] cursor-pointer sy-focusable"
                  data-testid="tool-raw"
                  aria-pressed={raw() ? 'true' : 'false'}
                  onClick={() => setRaw((v) => !v)}
                >
                  {raw() ? 'Formatted' : 'Raw'}
                </button>
              </div>
            </Show>
          </div>
        </Collapse>
      </div>
    </div>
  );
}

export default ToolCallCard;
