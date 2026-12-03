import { NgTemplateOutlet } from '@angular/common';
import { Component, DestroyRef, computed, effect, inject, input, signal, untracked } from '@angular/core';
import { Lexer, type Token, type Tokens } from 'marked';
import { cleanProse } from '../core/state/agent-text';
import { IconComponent } from './icon.component';
import { nextStreamLength } from './motion/stream-reveal';
import { PathRootsStore } from '../core/state/path-roots.store';
import { PathComponent } from './file-path/path.component';
import { FileViewerService } from './file-viewer/file-viewer.service';
import { TRANSCRIPT_HOST } from './file-viewer/transcript-source';

/**
 * Agent markdown is parsed by marked's GFM lexer and mapped to the small tree below,
 * which Angular templates render. No HTML string is ever built or injected: raw HTML in
 * the source is shown as text, and only http(s) links become anchors. Links to local
 * files (`[x](/abs/path)`, `file://…`) become file chips (SYR-A55D7) that open the file
 * viewer when the markdown sits in a transcript.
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

@Component({
  selector: 'app-markdown-view',
  standalone: true,
  imports: [IconComponent, NgTemplateOutlet, PathComponent],
  styles: `
    :host { display: block; min-width: 0; }
    .md-blocks > * + * { margin-top: 0.625rem; }
    .md-li > .md-blocks > * + * { margin-top: 0.25rem; }
    .md-file {
      display: inline-flex; align-items: center; gap: 4px; max-width: 100%; vertical-align: bottom;
      border: 0; border-radius: 6px; padding: 0 6px; margin: 0 1px;
      background: var(--sy-raised); color: var(--sy-text); font-size: 0.9em; line-height: 1.6;
    }
    button.md-file { cursor: pointer; }
    button.md-file:hover { background: var(--sy-raised-strong); color: var(--sy-text); }
    button.md-file:focus-visible { outline: none; background-color: var(--sy-focus-bg); }
    @keyframes md-stream-in {
      from {
        opacity: 0;
        transform: translateY(2px);
      }
      to {
        opacity: 1;
        transform: translateY(0);
      }
    }
    .sy-md-streaming .sy-md-block-enter {
      animation: md-stream-in 150ms var(--sy-ease-out) both;
    }
    @media (prefers-reduced-motion: reduce) {
      .sy-md-streaming .sy-md-block-enter {
        animation: none !important;
      }
    }
  `,
  template: `
    <ng-template #inline let-nodes>
      @for (n of nodes; track $index) {
        @switch (n.kind) {
          @case ('code') { <code class="font-mono-ide rounded bg-[var(--sy-raised)] px-1.5 py-0.5 text-[var(--sy-text)] text-[0.9em] break-words">{{ n.text }}</code> }
          @case ('strong') { <strong class="font-semibold text-[var(--sy-text)]"><ng-container *ngTemplateOutlet="inline; context: { $implicit: n.children }" /></strong> }
          @case ('em') { <em class="italic"><ng-container *ngTemplateOutlet="inline; context: { $implicit: n.children }" /></em> }
          @case ('del') { <del class="text-[var(--sy-text-secondary)]"><ng-container *ngTemplateOutlet="inline; context: { $implicit: n.children }" /></del> }
          @case ('link') { <a [href]="n.href" target="_blank" rel="noopener noreferrer" class="text-[var(--sy-blue)] underline hover:opacity-80 break-words"><ng-container *ngTemplateOutlet="inline; context: { $implicit: n.children }" /></a> }
          @case ('file') {
            @if (canOpen()) {
              <button type="button" class="md-file font-mono-ide" data-testid="md-file" [attr.aria-label]="'Open ' + n.path" (click)="openFile(n.path, n.line)"><app-icon name="file" [size]="14" /><sy-path class="inline" [path]="n.path" [roots]="roots()" [chars]="48" />@if (n.line) {<span class="text-[var(--sy-text-muted)]">:{{ n.line }}</span>}</button>
            } @else {
              <span class="md-file font-mono-ide" data-testid="md-file"><app-icon name="file" [size]="14" /><sy-path class="inline" [path]="n.path" [roots]="roots()" [chars]="48" />@if (n.line) {<span class="text-[var(--sy-text-muted)]">:{{ n.line }}</span>}</span>
            }
          }
          @case ('br') { <br /> }
          @default {<ng-container>{{ n.text }}</ng-container>}
        }
      }
    </ng-template>

    <ng-template #blockList let-blocks>
      <div class="md-blocks">
        @for (block of blocks; track block.id) {
          @switch (block.kind) {
            @case ('heading') {
              @switch (block.level) {
                @case (1) { <h1 class="fs-16 font-semibold text-[var(--sy-text)] pt-1" animate.enter="sy-md-block-enter"><ng-container *ngTemplateOutlet="inline; context: { $implicit: block.inlines }" /></h1> }
                @case (2) { <h2 class="fs-14.5 font-semibold text-[var(--sy-text)] pt-1" animate.enter="sy-md-block-enter"><ng-container *ngTemplateOutlet="inline; context: { $implicit: block.inlines }" /></h2> }
                @case (3) { <h3 class="fs-13.5 font-semibold text-[var(--sy-text)] pt-0.5" animate.enter="sy-md-block-enter"><ng-container *ngTemplateOutlet="inline; context: { $implicit: block.inlines }" /></h3> }
                @default { <h4 class="font-semibold text-[var(--sy-text)]" animate.enter="sy-md-block-enter"><ng-container *ngTemplateOutlet="inline; context: { $implicit: block.inlines }" /></h4> }
              }
            }
            @case ('hr') {
              <hr class="border-[var(--sy-border)] my-1" animate.enter="sy-md-block-enter" />
            }
            @case ('code') {
              <div class="rounded-lg border border-[var(--sy-border)] bg-[var(--sy-surface-well)] overflow-hidden" animate.enter="sy-md-block-enter">
                <div class="flex items-center justify-between px-3 py-1.5 border-b border-[var(--sy-hairline)] bg-[var(--sy-raised)] fs-10.5 text-[var(--sy-text-muted)]">
                  <span class="font-mono-ide">{{ block.lang || 'code' }}</span>
                  <button
                    type="button"
                    (click)="copyCode(block.id, block.raw)"
                    [attr.aria-label]="'Copy ' + (block.lang || 'code') + ' block'"
                    class="inline-flex items-center gap-1 rounded px-1.5 py-0.5 hover:bg-[var(--sy-raised-strong)] text-[var(--sy-text-secondary)] hover:text-[var(--sy-text)] transition cursor-pointer"
                  >
                    <app-icon name="copy" [size]="14" />
                    <span>{{ copiedBlockId() === block.id ? 'Copied' : 'Copy' }}</span>
                  </button>
                </div>
                <pre class="overflow-x-auto p-3 font-mono-ide fs-11.5 text-[var(--sy-text)] leading-relaxed"><code>{{ block.raw }}</code></pre>
              </div>
            }
            @case ('quote') {
              <blockquote class="border-l-2 border-[var(--sy-border)] pl-3 text-[var(--sy-text-secondary)]">
                <ng-container *ngTemplateOutlet="blockList; context: { $implicit: block.blocks }" />
              </blockquote>
            }
            @case ('list') {
              @if (block.ordered) {
                <ol class="list-decimal pl-5 space-y-1" [attr.start]="block.start === 1 ? null : block.start">
                  @for (item of block.items; track $index) {
                    <li class="md-li"><ng-container *ngTemplateOutlet="listItem; context: { $implicit: item }" /></li>
                  }
                </ol>
              } @else {
                <ul class="list-disc pl-5 space-y-1">
                  @for (item of block.items; track $index) {
                    <li class="md-li" [class.list-none]="item.task" [class.-ml-5]="item.task"><ng-container *ngTemplateOutlet="listItem; context: { $implicit: item }" /></li>
                  }
                </ul>
              }
            }
            @case ('table') {
              <div class="max-w-full overflow-x-auto rounded-lg border border-[var(--sy-border)]" data-testid="md-table">
                <table class="min-w-full border-collapse fs-12.5 leading-snug">
                  <thead class="bg-[var(--sy-raised)]">
                    <tr>
                      @for (cell of block.header; track $index) {
                        <th class="px-3 py-1.5 font-semibold text-[var(--sy-text)] border-b border-[var(--sy-hairline)] align-bottom" [class]="alignClass(block.align[$index])">
                          <ng-container *ngTemplateOutlet="inline; context: { $implicit: cell }" />
                        </th>
                      }
                    </tr>
                  </thead>
                  <tbody>
                    @for (row of block.rows; track $index) {
                      <tr class="border-t border-[var(--sy-hairline)] first:border-t-0">
                        @for (cell of row; track $index) {
                          <td class="px-3 py-1.5 align-top" [class]="alignClass(block.align[$index])">
                            <ng-container *ngTemplateOutlet="inline; context: { $implicit: cell }" />
                          </td>
                        }
                      </tr>
                    }
                  </tbody>
                </table>
              </div>
            }
            @case ('text') {
              <div class="break-words" animate.enter="sy-md-block-enter"><ng-container *ngTemplateOutlet="inline; context: { $implicit: block.inlines }" /></div>
            }
            @default {
              <p class="break-words" animate.enter="sy-md-block-enter"><ng-container *ngTemplateOutlet="inline; context: { $implicit: block.inlines }" /></p>
            }
          }
        }
      </div>
    </ng-template>

    <ng-template #listItem let-item>
      @if (item.task) {
        <div class="flex items-start gap-2">
          <input type="checkbox" disabled [checked]="item.checked" class="mt-[0.3em] shrink-0 accent-[var(--sy-blue)]" [attr.aria-label]="item.checked ? 'Done' : 'Not done'" />
          <div class="min-w-0 flex-1"><ng-container *ngTemplateOutlet="blockList; context: { $implicit: item.blocks }" /></div>
        </div>
      } @else {
        <ng-container *ngTemplateOutlet="blockList; context: { $implicit: item.blocks }" />
      }
    </ng-template>

    <div class="fs-13 text-[var(--sy-text)] leading-relaxed break-words" [class.sy-md-streaming]="streaming()">
      <ng-container *ngTemplateOutlet="blockList; context: { $implicit: blocks() }" />
    </div>
  `,
})
export class MarkdownViewComponent {
  private readonly host = inject(TRANSCRIPT_HOST, { optional: true });
  private readonly rootsStore = inject(PathRootsStore);
  private readonly viewer = inject(FileViewerService);
  private readonly destroyRef = inject(DestroyRef);
  readonly content = input<string>('');
  /** When true, newly appended token bursts reveal smoothly via rAF instead of jumping. */
  readonly streaming = input<boolean>(false);
  /** File chips open the viewer only inside a transcript (its session has the file). */
  readonly canOpen = computed(() => !!this.host?.source());
  readonly roots = computed(() => this.rootsStore.peek(this.host?.source()));

  openFile(path: string, line?: number): void {
    this.viewer.open({ source: this.host?.source() ?? null, path, mode: 'file', line });
  }
  readonly copiedBlockId = signal<number | null>(null);

  private readonly revealedLen = signal<number | null>(null);
  private lastTarget = '';
  private rafId: number | null = null;

  readonly displayedContent = computed(() => {
    const full = this.content() || '';
    if (!this.streaming()) return full;
    const len = this.revealedLen();
    return len === null || len >= full.length ? full : full.slice(0, len);
  });

  readonly blocks = computed<MarkdownBlock[]>(() => parseMarkdown(this.displayedContent()));

  constructor() {
    effect(() => {
      const full = this.content() || '';
      const active = this.streaming();
      const reduced =
        typeof window !== 'undefined' &&
        typeof window.matchMedia === 'function' &&
        window.matchMedia('(prefers-reduced-motion: reduce)').matches;

      if (!active || reduced || !full.startsWith(this.lastTarget) || this.lastTarget.length === 0) {
        this.cancelReveal();
        this.lastTarget = full;
        untracked(() => this.revealedLen.set(full.length));
        return;
      }

      this.lastTarget = full;
      const cur = untracked(() => this.revealedLen() ?? full.length);
      if (cur < full.length && this.rafId === null) {
        this.scheduleReveal();
      }
    });

    this.destroyRef.onDestroy(() => this.cancelReveal());
  }

  private scheduleReveal(): void {
    if (typeof requestAnimationFrame !== 'function') {
      this.revealedLen.set(this.lastTarget.length);
      return;
    }
    this.rafId = requestAnimationFrame(() => {
      this.rafId = null;
      const full = this.lastTarget;
      const cur = this.revealedLen() ?? full.length;
      const next = nextStreamLength(full, cur);
      this.revealedLen.set(next);
      if (next < full.length && this.streaming()) {
        this.scheduleReveal();
      }
    });
  }

  private cancelReveal(): void {
    if (this.rafId !== null) {
      cancelAnimationFrame(this.rafId);
      this.rafId = null;
    }
  }

  alignClass(a: MdAlign): string {
    return a === 'center' ? 'text-center' : a === 'right' ? 'text-right' : 'text-left';
  }

  async copyCode(blockId: number, raw: string): Promise<void> {
    try {
      await navigator.clipboard.writeText(raw);
      this.copiedBlockId.set(blockId);
      setTimeout(() => {
        if (this.copiedBlockId() === blockId) {
          this.copiedBlockId.set(null);
        }
      }, 1600);
    } catch {
      // ignore
    }
  }
}

/** Parses agent markdown (GFM, single newlines as line breaks) into renderable blocks, after cleanProse. */
export function parseMarkdown(src: string): MarkdownBlock[] {
  let tokens: Token[];
  try {
    // Terminal escapes, CRLF and agent CLI wrappers never reach the lexer.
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
        if ('raw' in t && t.raw.trim()) out.push({ id, kind: 'p', inlines: [{ kind: 'text', text: t.raw.trim() }] });
    }
  }
  return out;
}

function inlinesOf(t: Token): MdInline[] {
  const nested = (t as { tokens?: Token[] }).tokens;
  return nested ? mapInlines(nested) : [{ kind: 'text', text: decodeEntities((t as { text?: string }).text ?? '') }];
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
        if (SAFE_HREF.test(im.href)) out.push({ kind: 'link', href: im.href, children: [{ kind: 'text', text: im.text || im.href }] });
        else pushText(im.raw);
        break;
      }
      default:
        // inline html and anything unknown: shown as its source text.
        pushText(t.raw);
    }
  }
  return out;
}

/** Drops whitespace before the first visible character of a block (relayed text often carries it). */
function trimLeading(nodes: MdInline[]): MdInline[] {
  const first = nodes[0];
  if (first?.kind === 'text') {
    const text = first.text.replace(/^\s+/, '');
    return text ? [{ kind: 'text', text }, ...nodes.slice(1)] : nodes.slice(1);
  }
  return nodes;
}

const NAMED_ENTITIES: Record<string, string> = { amp: '&', lt: '<', gt: '>', quot: '"', apos: "'", nbsp: ' ' };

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
