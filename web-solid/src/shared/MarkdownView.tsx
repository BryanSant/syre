import { Lexer, type Token, type Tokens } from 'marked';
import { For, Match, Show, Switch, createEffect, createMemo, createSignal, onSettled } from 'solid-js';
import { cleanProse } from '../core/state/agent-text';
import { PathChip } from './file-path/PathChip';
import type { PathRoots } from './file-path/path-display';
import { Icon } from './Icon';
import { nextStreamLength } from './motion/stream-reveal';
import './MarkdownView.css';

/**
 * Agent markdown is parsed by marked's GFM lexer and mapped to this small AST,
 * rendered purely with Solid JSX — zero `innerHTML`. Raw HTML in source is shown as
 * text, and only http(s) links become anchors. Links to local files (`[x](/abs/path)`,
 * `file://…`) become file chips that invoke `onOpenFile` when provided.
 */
export type MdInline =
  | { kind: 'text'; text: string }
  | { kind: 'code'; text: string }
  | { kind: 'br' }
  | { kind: 'strong' | 'em' | 'del'; children: MdInline[] }
  | { kind: 'link'; href: string; children: MdInline[] }
  | { kind: 'file'; path: string; line?: number };

export type MdAlign = 'left' | 'center' | 'right' | null;

export interface MdListItem {
  task: boolean;
  checked: boolean;
  blocks: MarkdownBlock[];
}

export type MarkdownBlock =
  | { id: number; kind: 'heading'; level: number; inlines: MdInline[] }
  | { id: number; kind: 'p'; inlines: MdInline[] }
  /** Inline content of a tight list item: rendered without paragraph spacing. */
  | { id: number; kind: 'text'; inlines: MdInline[] }
  | { id: number; kind: 'code'; lang: string; raw: string }
  | { id: number; kind: 'hr' }
  | { id: number; kind: 'quote'; blocks: MarkdownBlock[] }
  | { id: number; kind: 'list'; ordered: boolean; start: number; items: MdListItem[] }
  | { id: number; kind: 'table'; align: MdAlign[]; header: MdInline[][]; rows: MdInline[][][] };

const SAFE_HREF = /^https?:\/\/[^\s"'<>]+$/i;

/**
 * A link target that names a local file: an absolute or home path, a Windows path, or a
 * file:// URL, with an optional line (`#L10`, `#L10-L20`, `:10`, `:10:5`). null otherwise.
 */
export function fileTarget(href: string): { path: string; line?: number } | null {
  let h = (href || '').trim();
  if (!h) return null;
  if (/^file:\/\//i.test(h)) {
    h = h.replace(/^file:\/\/(localhost)?/i, '');
    if (/^\/[A-Za-z]:[\\/]/.test(h)) h = h.slice(1);
    try {
      h = decodeURI(h);
    } catch {
      /* keep as is */
    }
  } else if (!/^(\/|~\/|[A-Za-z]:[\\/])/.test(h) || h.startsWith('//')) {
    return null;
  }
  let line: number | undefined;
  const frag = h.match(/#L(\d+)(?:-L?\d+)?$/i);
  if (frag) {
    line = Number(frag[1]);
    h = h.slice(0, frag.index);
  } else {
    const pos = h.match(/:(\d+)(?::\d+)?$/);
    if (pos && !/^[A-Za-z]:$/.test(h.slice(0, pos.index))) {
      line = Number(pos[1]);
      h = h.slice(0, pos.index);
    }
  }
  h = h.replace(/#.*$/, '');
  if (!h || h === '/' || h === '~/') return null;
  return line ? { path: h, line } : { path: h };
}

/** Parses agent markdown (GFM, single newlines as line breaks) into renderable blocks, after cleanProse. */
export function parseMarkdown(src: string): MarkdownBlock[] {
  let tokens: Token[];
  try {
    src = cleanProse(src);
    tokens = Lexer.lex(src, { gfm: true, breaks: true });
  } catch {
    return src.trim() ? [{ id: 1, kind: 'p', inlines: [{ kind: 'text', text: src }] }] : [];
  }
  const ids = { next: 1 };
  return mapBlocks(tokens, ids);
}

/** Parses one line of inline markdown. */
export function parseInline(src: string): MdInline[] {
  try {
    return mapInlines(Lexer.lexInline(src, { gfm: true, breaks: true }));
  } catch {
    return [{ kind: 'text', text: src }];
  }
}

function mapBlocks(tokens: Token[], ids: { next: number }): MarkdownBlock[] {
  const out: MarkdownBlock[] = [];
  for (const t of tokens) {
    const id = ids.next++;
    switch (t.type) {
      case 'space':
      case 'def':
      case 'checkbox':
        break;
      case 'heading':
        out.push({ id, kind: 'heading', level: (t as Tokens.Heading).depth, inlines: inlinesOf(t) });
        break;
      case 'paragraph':
        out.push({ id, kind: 'p', inlines: trimLeading(inlinesOf(t)) });
        break;
      case 'text':
        out.push({ id, kind: 'text', inlines: trimLeading(inlinesOf(t)) });
        break;
      case 'code': {
        const c = t as Tokens.Code;
        out.push({ id, kind: 'code', lang: (c.lang || '').split(/\s/)[0], raw: c.text });
        break;
      }
      case 'hr':
        out.push({ id, kind: 'hr' });
        break;
      case 'blockquote':
        out.push({ id, kind: 'quote', blocks: mapBlocks((t as Tokens.Blockquote).tokens, ids) });
        break;
      case 'list': {
        const l = t as Tokens.List;
        out.push({
          id,
          kind: 'list',
          ordered: l.ordered,
          start: typeof l.start === 'number' ? l.start : 1,
          items: l.items.map((it) => ({
            task: !!it.task,
            checked: !!it.checked,
            blocks: mapBlocks(it.tokens, ids),
          })),
        });
        break;
      }
      case 'table': {
        const tb = t as Tokens.Table;
        out.push({
          id,
          kind: 'table',
          align: tb.align.map((a) => a ?? null),
          header: tb.header.map((c) => trimLeading(mapInlines(c.tokens))),
          rows: tb.rows.map((r) => r.map((c) => trimLeading(mapInlines(c.tokens)))),
        });
        break;
      }
      default:
        // html blocks and anything unknown: show the source as text, never parse it.
        if ('raw' in t && typeof t.raw === 'string' && t.raw.trim()) {
          out.push({ id, kind: 'p', inlines: [{ kind: 'text', text: t.raw.trim() }] });
        }
    }
  }
  return out;
}

function inlinesOf(t: Token): MdInline[] {
  const nested = (t as { tokens?: Token[] }).tokens;
  return nested
    ? mapInlines(nested)
    : [{ kind: 'text', text: decodeEntities((t as { text?: string }).text ?? '') }];
}

function mapInlines(tokens: Token[]): MdInline[] {
  const out: MdInline[] = [];
  const pushText = (text: string) => {
    if (!text) return;
    const last = out[out.length - 1];
    if (last && last.kind === 'text') last.text += text;
    else out.push({ kind: 'text', text });
  };
  for (const t of tokens) {
    switch (t.type) {
      case 'text': {
        const nested = (t as Tokens.Text).tokens;
        if (nested?.length) out.push(...mapInlines(nested));
        else pushText(decodeEntities(t.text));
        break;
      }
      case 'escape':
        pushText(t.text);
        break;
      case 'codespan':
        out.push({ kind: 'code', text: t.text });
        break;
      case 'br':
        out.push({ kind: 'br' });
        break;
      case 'strong':
      case 'em':
      case 'del':
        out.push({ kind: t.type, children: mapInlines((t as Tokens.Strong).tokens) });
        break;
      case 'link': {
        const l = t as Tokens.Link;
        const file = SAFE_HREF.test(l.href) ? null : fileTarget(l.href);
        if (SAFE_HREF.test(l.href)) out.push({ kind: 'link', href: l.href, children: mapInlines(l.tokens) });
        else if (file) out.push({ kind: 'file', ...file });
        else pushText(l.raw);
        break;
      }
      case 'image': {
        // Images are shown as a link to the image, never loaded inline.
        const im = t as Tokens.Image;
        if (SAFE_HREF.test(im.href)) {
          out.push({ kind: 'link', href: im.href, children: [{ kind: 'text', text: im.text || im.href }] });
        } else {
          pushText(im.raw);
        }
        break;
      }
      default:
        // inline html and anything unknown: shown as its source text.
        pushText(t.raw);
    }
  }
  return out;
}

/** Drops whitespace before the first visible character of a block. */
function trimLeading(nodes: MdInline[]): MdInline[] {
  const first = nodes[0];
  if (first?.kind === 'text') {
    const text = first.text.replace(/^\s+/, '');
    return text ? [{ kind: 'text', text }, ...nodes.slice(1)] : nodes.slice(1);
  }
  return nodes;
}

const NAMED_ENTITIES: Record<string, string> = {
  amp: '&',
  lt: '<',
  gt: '>',
  quot: '"',
  apos: "'",
  nbsp: '\u00a0',
};

function decodeEntities(s: string): string {
  if (!s.includes('&')) return s;
  return s.replace(/&(#x[0-9a-f]+|#\d+|[a-z]+);/gi, (m, e: string) => {
    if (e[0] === '#') {
      const cp = e[1] === 'x' || e[1] === 'X' ? parseInt(e.slice(2), 16) : parseInt(e.slice(1), 10);
      return cp > 0 && cp <= 0x10ffff ? String.fromCodePoint(cp) : m;
    }
    return NAMED_ENTITIES[e.toLowerCase()] ?? m;
  });
}

function alignClass(a: MdAlign | undefined): string {
  return a === 'center' ? 'text-center' : a === 'right' ? 'text-right' : 'text-left';
}

interface RenderCtxProps {
  roots?: PathRoots | null;
  onOpenFile?: (path: string, line?: number) => void;
  copiedBlockId: number | null;
  onCopyCode: (blockId: number, raw: string) => void;
}

function InlineList(props: {
  nodes: readonly MdInline[];
  roots?: PathRoots | null;
  onOpenFile?: (path: string, line?: number) => void;
}) {
  return (
    <For each={props.nodes}>
      {(n) => (
        <Switch>
          <Match when={n.kind === 'code' ? n : undefined}>
            {(c) => (
              <code class="font-mono-ide rounded bg-[var(--sy-raised)] px-1.5 py-0.5 text-[var(--sy-text)] text-[0.9em] break-words">
                {c().text}
              </code>
            )}
          </Match>
          <Match when={n.kind === 'strong' ? n : undefined}>
            {(s) => (
              <strong class="font-semibold text-[var(--sy-text)]">
                <InlineList nodes={s().children} roots={props.roots} onOpenFile={props.onOpenFile} />
              </strong>
            )}
          </Match>
          <Match when={n.kind === 'em' ? n : undefined}>
            {(e) => (
              <em class="italic">
                <InlineList nodes={e().children} roots={props.roots} onOpenFile={props.onOpenFile} />
              </em>
            )}
          </Match>
          <Match when={n.kind === 'del' ? n : undefined}>
            {(d) => (
              <del class="text-[var(--sy-text-secondary)]">
                <InlineList nodes={d().children} roots={props.roots} onOpenFile={props.onOpenFile} />
              </del>
            )}
          </Match>
          <Match when={n.kind === 'link' ? n : undefined}>
            {(l) => (
              <a
                href={l().href}
                target="_blank"
                rel="noopener noreferrer"
                class="text-[var(--sy-blue)] underline hover:opacity-80 break-words"
              >
                <InlineList nodes={l().children} roots={props.roots} onOpenFile={props.onOpenFile} />
              </a>
            )}
          </Match>
          <Match when={n.kind === 'file' ? n : undefined}>
            {(f) => (
              <Show
                when={props.onOpenFile}
                fallback={
                  <span class="md-file font-mono-ide" data-testid="md-file">
                    <Icon name="file" size={14} />
                    <PathChip inline path={f().path} roots={props.roots} chars={48} />
                    <Show when={f().line}>
                      {(line) => <span class="text-[var(--sy-text-muted)]">:{line()}</span>}
                    </Show>
                  </span>
                }
              >
                <button
                  type="button"
                  class="md-file font-mono-ide"
                  data-testid="md-file"
                  aria-label={`Open ${f().path}`}
                  onClick={() => props.onOpenFile?.(f().path, f().line)}
                >
                  <Icon name="file" size={14} />
                  <PathChip inline path={f().path} roots={props.roots} chars={48} />
                  <Show when={f().line}>
                    {(line) => <span class="text-[var(--sy-text-muted)]">:{line()}</span>}
                  </Show>
                </button>
              </Show>
            )}
          </Match>
          <Match when={n.kind === 'br'}>
            <br />
          </Match>
          <Match when={n.kind === 'text' ? n : undefined}>{(t) => <>{t().text}</>}</Match>
        </Switch>
      )}
    </For>
  );
}

function ListItemView(props: RenderCtxProps & { item: MdListItem }) {
  return (
    <Show
      when={props.item.task}
      fallback={
        <BlockList
          blocks={props.item.blocks}
          roots={props.roots}
          onOpenFile={props.onOpenFile}
          copiedBlockId={props.copiedBlockId}
          onCopyCode={props.onCopyCode}
        />
      }
    >
      <div class="flex items-start gap-2">
        <input
          type="checkbox"
          disabled
          checked={props.item.checked}
          class="mt-[0.3em] shrink-0 accent-[var(--sy-blue)]"
          aria-label={props.item.checked ? 'Done' : 'Not done'}
        />
        <div class="min-w-0 flex-1">
          <BlockList
            blocks={props.item.blocks}
            roots={props.roots}
            onOpenFile={props.onOpenFile}
            copiedBlockId={props.copiedBlockId}
            onCopyCode={props.onCopyCode}
          />
        </div>
      </div>
    </Show>
  );
}

function BlockList(props: RenderCtxProps & { blocks: readonly MarkdownBlock[] }) {
  return (
    <div class="md-blocks">
      <For each={props.blocks} keyed={(b) => b.id}>
        {(block) => (
          <Switch>
            <Match when={block().kind === 'heading' ? (block() as Extract<MarkdownBlock, { kind: 'heading' }>) : undefined}>
              {(h) => (
                <Switch
                  fallback={
                    <h4 class="font-semibold text-[var(--sy-text)] sy-md-block-enter">
                      <InlineList nodes={h().inlines} roots={props.roots} onOpenFile={props.onOpenFile} />
                    </h4>
                  }
                >
                  <Match when={h().level === 1}>
                    <h1 class="fs-16 font-semibold text-[var(--sy-text)] pt-1 sy-md-block-enter">
                      <InlineList nodes={h().inlines} roots={props.roots} onOpenFile={props.onOpenFile} />
                    </h1>
                  </Match>
                  <Match when={h().level === 2}>
                    <h2 class="fs-14.5 font-semibold text-[var(--sy-text)] pt-1 sy-md-block-enter">
                      <InlineList nodes={h().inlines} roots={props.roots} onOpenFile={props.onOpenFile} />
                    </h2>
                  </Match>
                  <Match when={h().level === 3}>
                    <h3 class="fs-13.5 font-semibold text-[var(--sy-text)] pt-0.5 sy-md-block-enter">
                      <InlineList nodes={h().inlines} roots={props.roots} onOpenFile={props.onOpenFile} />
                    </h3>
                  </Match>
                </Switch>
              )}
            </Match>
            <Match when={block().kind === 'hr'}>
              <hr class="border-[var(--sy-border)] my-1 sy-md-block-enter" />
            </Match>
            <Match when={block().kind === 'code' ? (block() as Extract<MarkdownBlock, { kind: 'code' }>) : undefined}>
              {(c) => (
                <div class="rounded-lg border border-[var(--sy-border)] bg-[var(--sy-surface-well)] overflow-hidden sy-md-block-enter">
                  <div class="flex items-center justify-between px-3 py-1.5 border-b border-[var(--sy-hairline)] bg-[var(--sy-raised)] fs-10.5 text-[var(--sy-text-muted)]">
                    <span class="font-mono-ide">{c().lang || 'code'}</span>
                    <button
                      type="button"
                      onClick={() => props.onCopyCode(c().id, c().raw)}
                      aria-label={`Copy ${c().lang || 'code'} block`}
                      class="inline-flex items-center gap-1 rounded px-1.5 py-0.5 hover:bg-[var(--sy-raised-strong)] text-[var(--sy-text-secondary)] hover:text-[var(--sy-text)] transition cursor-pointer"
                    >
                      <Icon name="copy" size={14} />
                      <span>{props.copiedBlockId === c().id ? 'Copied' : 'Copy'}</span>
                    </button>
                  </div>
                  <pre class="overflow-x-auto p-3 font-mono-ide fs-11.5 text-[var(--sy-text)] leading-relaxed">
                    <code>{c().raw}</code>
                  </pre>
                </div>
              )}
            </Match>
            <Match when={block().kind === 'quote' ? (block() as Extract<MarkdownBlock, { kind: 'quote' }>) : undefined}>
              {(q) => (
                <blockquote class="border-l-2 border-[var(--sy-border)] pl-3 text-[var(--sy-text-secondary)]">
                  <BlockList
                    blocks={q().blocks}
                    roots={props.roots}
                    onOpenFile={props.onOpenFile}
                    copiedBlockId={props.copiedBlockId}
                    onCopyCode={props.onCopyCode}
                  />
                </blockquote>
              )}
            </Match>
            <Match when={block().kind === 'list' ? (block() as Extract<MarkdownBlock, { kind: 'list' }>) : undefined}>
              {(l) => (
                <Show
                  when={l().ordered}
                  fallback={
                    <ul class="list-disc pl-5 space-y-1">
                      <For each={l().items}>
                        {(item) => (
                          <li class={['md-li', { 'list-none -ml-5': item.task }]}>
                            <ListItemView
                              item={item}
                              roots={props.roots}
                              onOpenFile={props.onOpenFile}
                              copiedBlockId={props.copiedBlockId}
                              onCopyCode={props.onCopyCode}
                            />
                          </li>
                        )}
                      </For>
                    </ul>
                  }
                >
                  <ol
                    class="list-decimal pl-5 space-y-1"
                    start={l().start === 1 ? undefined : l().start}
                  >
                    <For each={l().items}>
                      {(item) => (
                        <li class="md-li">
                          <ListItemView
                            item={item}
                            roots={props.roots}
                            onOpenFile={props.onOpenFile}
                            copiedBlockId={props.copiedBlockId}
                            onCopyCode={props.onCopyCode}
                          />
                        </li>
                      )}
                    </For>
                  </ol>
                </Show>
              )}
            </Match>
            <Match when={block().kind === 'table' ? (block() as Extract<MarkdownBlock, { kind: 'table' }>) : undefined}>
              {(tb) => (
                <div
                  class="max-w-full overflow-x-auto rounded-lg border border-[var(--sy-border)]"
                  data-testid="md-table"
                >
                  <table class="min-w-full border-collapse fs-12.5 leading-snug">
                    <thead class="bg-[var(--sy-raised)]">
                      <tr>
                        <For each={tb().header}>
                          {(cell, idx) => (
                            <th
                              class={[
                                'px-3 py-1.5 font-semibold text-[var(--sy-text)] border-b border-[var(--sy-hairline)] align-bottom',
                                alignClass(tb().align[idx()]),
                              ]}
                            >
                              <InlineList nodes={cell} roots={props.roots} onOpenFile={props.onOpenFile} />
                            </th>
                          )}
                        </For>
                      </tr>
                    </thead>
                    <tbody>
                      <For each={tb().rows}>
                        {(row) => (
                          <tr class="border-t border-[var(--sy-hairline)] first:border-t-0">
                            <For each={row}>
                              {(cell, idx) => (
                                <td
                                  class={[
                                    'px-3 py-1.5 align-top',
                                    alignClass(tb().align[idx()]),
                                  ]}
                                >
                                  <InlineList nodes={cell} roots={props.roots} onOpenFile={props.onOpenFile} />
                                </td>
                              )}
                            </For>
                          </tr>
                        )}
                      </For>
                    </tbody>
                  </table>
                </div>
              )}
            </Match>
            <Match when={block().kind === 'text' ? (block() as Extract<MarkdownBlock, { kind: 'text' }>) : undefined}>
              {(t) => (
                <div class="break-words sy-md-block-enter">
                  <InlineList nodes={t().inlines} roots={props.roots} onOpenFile={props.onOpenFile} />
                </div>
              )}
            </Match>
            <Match when={block().kind === 'p' ? (block() as Extract<MarkdownBlock, { kind: 'p' }>) : undefined}>
              {(p) => (
                <p class="break-words sy-md-block-enter">
                  <InlineList nodes={p().inlines} roots={props.roots} onOpenFile={props.onOpenFile} />
                </p>
              )}
            </Match>
          </Switch>
        )}
      </For>
    </div>
  );
}

export interface MarkdownViewProps {
  content?: string;
  /** When true, newly appended token bursts reveal smoothly via rAF instead of jumping. */
  streaming?: boolean;
  /** Optional path roots for shortening local file chips. */
  roots?: PathRoots | null;
  /** Optional callback invoked when a local file chip is clicked. When omitted, file chips render statically. */
  onOpenFile?: (path: string, line?: number) => void;
  class?: string;
}

/**
 * Safe AST-based GFM markdown renderer (zero `innerHTML`) with smooth streaming reveal,
 * local file-chip links, and copyable code blocks.
 */
export function MarkdownView(props: MarkdownViewProps) {
  const [copiedBlockId, setCopiedBlockId] = createSignal<number | null>(null);
  const [revealedLen, setRevealedLen] = createSignal<number | null>(null);

  let lastTarget = '';
  let currentLen = 0;
  let isStreaming = false;
  let rafId: number | null = null;
  let copyTimer: ReturnType<typeof setTimeout> | null = null;

  const cancelReveal = () => {
    if (rafId !== null) {
      cancelAnimationFrame(rafId);
      rafId = null;
    }
  };

  const scheduleReveal = () => {
    if (typeof requestAnimationFrame !== 'function') {
      currentLen = lastTarget.length;
      setRevealedLen(currentLen);
      return;
    }
    rafId = requestAnimationFrame(() => {
      rafId = null;
      const next = nextStreamLength(lastTarget, currentLen);
      currentLen = next;
      setRevealedLen(next);
      if (next < lastTarget.length && isStreaming) {
        scheduleReveal();
      }
    });
  };

  createEffect(
    () => ({ full: props.content || '', active: !!props.streaming }),
    ({ full, active }) => {
      isStreaming = active;
      const reduced =
        typeof window !== 'undefined' &&
        typeof window.matchMedia === 'function' &&
        window.matchMedia('(prefers-reduced-motion: reduce)').matches;

      if (!active || reduced || !full.startsWith(lastTarget) || lastTarget.length === 0) {
        cancelReveal();
        lastTarget = full;
        currentLen = full.length;
        setRevealedLen(full.length);
        return;
      }

      lastTarget = full;
      if (currentLen < full.length && rafId === null) {
        scheduleReveal();
      }
    },
  );

  onSettled(() => () => {
    cancelReveal();
    if (copyTimer !== null) {
      clearTimeout(copyTimer);
      copyTimer = null;
    }
  });

  const displayedContent = createMemo(() => {
    const full = props.content || '';
    if (!props.streaming) return full;
    const len = revealedLen();
    return len === null || len >= full.length ? full : full.slice(0, len);
  });

  const blocks = createMemo<MarkdownBlock[]>(() => parseMarkdown(displayedContent()));

  const copyCode = async (blockId: number, raw: string) => {
    try {
      await navigator.clipboard.writeText(raw);
      setCopiedBlockId(blockId);
      if (copyTimer !== null) clearTimeout(copyTimer);
      copyTimer = setTimeout(() => {
        copyTimer = null;
        setCopiedBlockId((cur) => (cur === blockId ? null : cur));
      }, 1600);
    } catch {
      // ignore clipboard failures
    }
  };

  return (
    <div
      class={[
        'sy-md-root fs-13 text-[var(--sy-text)] leading-relaxed break-words',
        { 'sy-md-streaming': !!props.streaming },
        props.class,
      ]}
    >
      <BlockList
        blocks={blocks()}
        roots={props.roots}
        onOpenFile={props.onOpenFile}
        copiedBlockId={copiedBlockId()}
        onCopyCode={(id, raw) => void copyCode(id, raw)}
      />
    </div>
  );
}

export default MarkdownView;
