import { Lexer, type Token, type Tokens } from 'marked';
import { For, Match, Show, Switch, createEffect, createMemo, createSignal, onSettled } from 'solid-js';
import {
  type ChunkState,
  type ChunkTokenizer,
  type HighlightToken,
  chunkTokenizer,
  normalizeShikiLang,
} from '../components/ui/shiki-highlight';
import { useApp } from '../core/app-context';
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
 * `file://…`) and path-like inline code spans (`web/src/App.tsx:42`) become tinted file
 * chips that invoke `onOpenFile`. A code span holding a bare file name (`App.tsx`) keeps
 * the name as `file` and is a chip only once the name resolves (resolveBareName).
 */
export type MdInline =
  | { kind: 'text'; text: string }
  | { kind: 'code'; text: string; file?: { path: string; line?: number } }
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

/** Extensions accepted on paths with a directory separator (`src/app.go`, `docs/a.md`). */
const KNOWN_PATH_EXTS = new Set([
  'ts', 'mts', 'cts', 'tsx', 'js', 'mjs', 'cjs', 'jsx',
  'json', 'jsonc', 'json5', 'jsonl', 'ndjson', 'webmanifest',
  'go', 'mod', 'sum', 'work',
  'py', 'pyi', 'ipynb',
  'rs', 'lock',
  'java', 'kt', 'kts', 'scala', 'sc', 'groovy', 'gradle', 'sbt',
  'swift', 'c', 'h', 'cc', 'cpp', 'cxx', 'hpp', 'hh', 'm', 'mm', 'cs', 'csproj', 'sln',
  'rb', 'gemspec', 'rake', 'php', 'lua', 'pl', 'pm', 'r', 'dart', 'ex', 'exs',
  'clj', 'cljs', 'edn', 'hs', 'zig', 'nix', 'nim', 'erl', 'hrl', 'ml', 'mli', 'fs', 'fsx',
  'sh', 'bash', 'zsh', 'fish', 'ps1', 'psm1', 'bat', 'cmd',
  'sql', 'prisma', 'graphql', 'gql', 'proto',
  'yaml', 'yml', 'toml', 'ini', 'cfg', 'conf', 'properties', 'env',
  'md', 'markdown', 'mdx', 'rst', 'adoc', 'txt', 'csv', 'tsv', 'log',
  'html', 'htm', 'xhtml', 'vue', 'svelte', 'astro', 'xml', 'svg', 'plist', 'xsd',
  'css', 'scss', 'sass', 'less',
  'tf', 'tfvars', 'hcl', 'cmake', 'dockerfile', 'bzl', 'bazel',
  'diff', 'patch', 'tmpl', 'tpl', 'hbs', 'ejs', 'pug', 'j2',
  'png', 'jpg', 'jpeg', 'gif', 'webp', 'ico', 'pdf', 'wasm', 'map',
  'pem', 'crt', 'pub', 'service', 'socket', 'timer',
]);

/** Extensions that collide with common code member names (`console.log`, `arr.map`, `mu.lock`). */
const AMBIGUOUS_BARE_EXTS = new Set([
  'log', 'map', 'lock', 'sum', 'mod', 'work', 'env', 'pub', 'service', 'socket', 'timer',
]);

/** Multi-char unambiguous developer extensions accepted even for bare filenames (`MarkdownView.tsx`). */
const BARE_FILE_EXTS = new Set(
  [...KNOWN_PATH_EXTS].filter((ext) => ext.length >= 2 && !AMBIGUOUS_BARE_EXTS.has(ext)),
);

/** Extensionless or dotfile names recognized as files in inline backticks. */
const KNOWN_FILENAMES = new Set([
  'makefile', 'gnumakefile', 'justfile', 'dockerfile', 'containerfile',
  'cmakelists.txt', 'procfile', 'gemfile', 'rakefile', 'podfile', 'vagrantfile',
  'brewfile', 'taskfile', 'caddyfile', 'tiltfile', 'jenkinsfile', 'codeowners',
  'license', 'readme', 'changelog',
  'go.mod', 'go.sum', 'go.work', 'cargo.lock', 'uv.lock', 'bun.lock', 'flake.lock',
  '.gitignore', '.gitattributes', '.gitmodules', '.editorconfig', '.env', '.npmrc',
  '.yarnrc', '.nvmrc', '.bashrc', '.zshrc', '.profile', '.bash_profile',
  '.prettierrc', '.eslintrc', '.babelrc', '.dockerignore', '.golangci.toml',
]);

/** Bare filenames commonly located at the repository root and directly openable without a prefix. */
const ROOT_OPEN_FILENAMES = new Set([
  'makefile', 'gnumakefile', 'justfile', 'dockerfile', 'containerfile',
  'cmakelists.txt', 'package.json', 'tsconfig.json', 'go.mod', 'go.sum',
  'cargo.toml', 'cargo.lock', 'pyproject.toml', 'requirements.txt',
  'agents.md', 'claude.md', 'readme.md', 'changelog.md', 'license',
  '.gitignore', '.editorconfig', '.golangci.toml',
]);

const MIME_PREFIX = /^(?:text|application|image|audio|video|font|multipart|model|message)\//i;
const DISALLOWED_CODE_PATH_CHARS = /[\s()[\]{};=$<>'"|&!,*?`]/;

function splitLineSuffix(raw: string): { path: string; line?: number } {
  let h = raw;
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
  return line ? { path: h, line } : { path: h };
}

function isKnownFileBasename(base: string): boolean {
  const lower = base.toLowerCase();
  return (
    KNOWN_FILENAMES.has(lower) ||
    lower.startsWith('dockerfile.') ||
    lower.endsWith('.dockerfile') ||
    lower.startsWith('.env.')
  );
}

function extensionOf(base: string): string {
  const lower = base.toLowerCase();
  const dot = lower.lastIndexOf('.');
  if (dot <= 0 || dot === lower.length - 1) return '';
  return lower.slice(dot + 1);
}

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
  const { path, line } = splitLineSuffix(h);
  if (!path || path === '/' || path === '~/') return null;
  return line ? { path, line } : { path };
}

/**
 * Recognizes a local or repository file path written inside an inline code span (e.g.
 * `` `web/src/App.tsx:42` ``, `` `internal/worker/chat/acp.go` ``, `` `MarkdownView.tsx` ``).
 * Conservative to avoid false positives on HTTP routes (`/api/users`), MIME types, flags,
 * versions (`v1.2.3`), or JS/Go member access (`user.name`).
 */
export function codeFileTarget(raw: string): { path: string; line?: number; bare?: boolean } | null {
  const s = (raw || '').trim();
  if (!s || s.length > 240) return null;
  if (s.startsWith('-')) return null;

  // Explicit file:// URLs or absolute/home/Windows paths.
  const abs = fileTarget(s);
  if (abs) {
    if (/^file:\/\//i.test(s) || /^[A-Za-z]:[\\/]/.test(abs.path)) {
      return abs;
    }
    if (DISALLOWED_CODE_PATH_CHARS.test(s)) return null;
    if (abs.path.endsWith('/') || abs.path.endsWith('\\')) return null;
    const base = abs.path.split(/[\\/]/).pop() ?? '';
    const ext = extensionOf(base);
    if (abs.line !== undefined || isKnownFileBasename(base) || KNOWN_PATH_EXTS.has(ext)) {
      return abs;
    }
    return null;
  }

  if (s.includes('://') || DISALLOWED_CODE_PATH_CHARS.test(s) || MIME_PREFIX.test(s)) return null;

  const { path, line } = splitLineSuffix(s);
  if (!path || path === '.' || path === '..' || path.endsWith('/') || path.endsWith('\\')) {
    return null;
  }
  if (path.includes('//') || /^https?:[\\/]/i.test(path)) return null;

  const hasSep = path.includes('/') || path.includes('\\');
  const base = path.split(/[\\/]/).pop() ?? '';
  if (!base || base === '.' || base === '..') return null;
  const knownName = isKnownFileBasename(base);
  const ext = extensionOf(base);

  if (hasSep) {
    if (!knownName && !KNOWN_PATH_EXTS.has(ext)) return null;
    return line ? { path, line } : { path };
  }

  // Bare filename (no slash): require known filename or unambiguous extension.
  if (!/^[A-Za-z0-9._@-]+$/.test(base)) return null;
  const dotCount = (base.match(/\./g) ?? []).length;
  if (dotCount > 3) return null;
  const validBare =
    knownName || BARE_FILE_EXTS.has(ext) || (line !== undefined && KNOWN_PATH_EXTS.has(ext));
  if (!validBare) return null;
  return line ? { path, line, bare: true } : { path, bare: true };
}

/** Backslashes as slashes, without a leading `./`. */
function normalizeRef(path: string): string {
  return path.replace(/\\/g, '/').replace(/^\.\//, '');
}

/**
 * The file a relative path names: the known path (one the conversation's tools touched)
 * that ends with it, else the path as written. Absolute paths are kept as written.
 */
export function resolveKnownPath(path: string, knownPaths: readonly string[] | undefined): string {
  const norm = normalizeRef(path);
  if (!knownPaths?.length || /^(\/|~\/|[A-Za-z]:\/)/.test(norm)) return path;
  for (let i = knownPaths.length - 1; i >= 0; i--) {
    const kp = knownPaths[i].replace(/\\/g, '/');
    if (kp === norm || kp.endsWith('/' + norm)) return knownPaths[i];
  }
  return path;
}

/**
 * The file a bare file name (`App.tsx`, `Makefile`) names: the latest known path with that
 * base name (an exact match before one in another case), or the name itself for a file
 * that lives at a repository's root (`package.json`). null when it names neither: the name
 * stays inline code, since many are not files at all (`Node.js`, `Next.js`).
 */
export function resolveBareName(name: string, knownPaths: readonly string[] | undefined): string | null {
  const norm = normalizeRef(name);
  if (knownPaths?.length) {
    const lower = norm.toLowerCase();
    let ciMatch: string | null = null;
    for (let i = knownPaths.length - 1; i >= 0; i--) {
      const kp = knownPaths[i];
      const base = kp.split(/[\\/]/).pop() ?? '';
      if (base === norm) return kp;
      if (!ciMatch && base.toLowerCase() === lower) ciMatch = kp;
    }
    if (ciMatch) return ciMatch;
  }
  return ROOT_OPEN_FILENAMES.has(norm.toLowerCase()) ? name : null;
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

/**
 * A parser for one streaming message. Text is appended to the end, and appended text can
 * only change the last top-level block (a paragraph that grows, turns into a setext
 * heading or a table, a list or fence that continues), so each call re-lexes from the
 * start of the last block the previous call saw and keeps the blocks before it. That
 * makes a long answer cost O(appended) per frame instead of O(whole message). Anything
 * that breaks the premise (the text before the cut changed, a reference definition, which
 * reaches back to earlier links, or tokens whose source does not add up) parses in full.
 * The result equals parseMarkdown's.
 */
export function streamingMarkdownParser(): (src: string) => MarkdownBlock[] {
  let cache: { prefix: string; head: MarkdownBlock[]; nextId: number } | null = null;
  return (src) => {
    let text: string;
    try {
      text = cleanProse(src).replace(/\r\n?/g, '\n');
    } catch {
      cache = null;
      return parseMarkdown(src);
    }
    if (text.includes(']:')) {
      cache = null;
      return parseMarkdown(src);
    }
    const reuse = cache !== null && text.startsWith(cache.prefix) ? cache : null;
    const from = reuse ? reuse.prefix.length : 0;
    let tokens: Token[];
    try {
      tokens = Lexer.lex(text.slice(from), { gfm: true, breaks: true });
    } catch {
      cache = null;
      return parseMarkdown(src);
    }
    if (tokens.map((t) => t.raw).join('') !== text.slice(from)) {
      cache = null;
      return parseMarkdown(src);
    }
    let last = tokens.length - 1;
    while (last > 0 && tokens[last].type === 'space') last--;
    const settled = tokens.slice(0, Math.max(0, last));
    const ids = { next: reuse ? reuse.nextId : 1 };
    const head = (reuse ? reuse.head : []).concat(mapBlocks(settled, ids));
    cache = { prefix: text.slice(0, from + settled.reduce((n, t) => n + t.raw.length, 0)), head, nextId: ids.next };
    return head.concat(mapBlocks(tokens.slice(settled.length), ids));
  };
}

/**
 * next, with every part equal to the part of prev at the same place replaced by prev's
 * object (structural sharing), and prev itself when the two are equal throughout. A
 * re-parse of a streaming message then hands the renderer the same block, inline, list
 * item and table cell objects for everything that did not change, so identity-keyed lists
 * keep their DOM and only the changed tail renders again. Works on the plain JSON-shaped
 * AST parseMarkdown makes (arrays, plain objects, primitives).
 */
export function shareStructure<T>(prev: T | undefined, next: T): T {
  if (prev === undefined || Object.is(prev, next)) return prev === undefined ? next : prev;
  if (typeof prev !== 'object' || typeof next !== 'object' || prev === null || next === null) return next;
  if (Array.isArray(next)) {
    if (!Array.isArray(prev)) return next;
    let same = prev.length === next.length;
    const out = next.map((n: unknown, i: number) => {
      const s = i < prev.length ? shareStructure(prev[i] as unknown, n) : n;
      if (s !== prev[i]) same = false;
      return s;
    });
    return (same ? prev : out) as T;
  }
  if (Array.isArray(prev)) return next;
  const p = prev as Record<string, unknown>;
  const n = next as Record<string, unknown>;
  const keys = Object.keys(n);
  let same = keys.length === Object.keys(p).length;
  const out: Record<string, unknown> = {};
  for (const k of keys) {
    const s = k in p ? shareStructure(p[k], n[k]) : n[k];
    if (s !== p[k]) same = false;
    out[k] = s;
  }
  return (same ? prev : out) as T;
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
      case 'codespan': {
        const file = codeFileTarget(t.text);
        if (file?.bare) {
          const { path, line } = file;
          out.push({ kind: 'code', text: t.text, file: line ? { path, line } : { path } });
        } else if (file) out.push({ kind: 'file', ...file });
        else out.push({ kind: 'code', text: t.text });
        break;
      }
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

function diffLineClass(tokens: readonly HighlightToken[], isDiff: boolean): string | undefined {
  if (!isDiff) return undefined;
  const first = tokens[0]?.content ?? '';
  if (first.startsWith('+') && !first.startsWith('+++')) return 'md-diff-add';
  if (first.startsWith('-') && !first.startsWith('---')) return 'md-diff-del';
  if (first.startsWith('@@')) return 'md-diff-hunk';
  return undefined;
}

interface RenderCtxProps {
  roots?: PathRoots | null;
  knownPaths?: readonly string[];
  onOpenFile?: (path: string, line?: number) => void;
  streaming: boolean;
  theme: 'dark' | 'light';
  copiedBlockId: number | null;
  onCopyCode: (blockId: number, raw: string) => void;
}

/** A code block longer than either cap renders plain: it is never tokenized. */
const HIGHLIGHT_MAX_CHARS = 120_000;
const HIGHLIGHT_MAX_LINES = 1_500;

/** Whether a code block is past the highlight caps (HIGHLIGHT_MAX_CHARS, HIGHLIGHT_MAX_LINES). */
export function exceedsHighlightCap(raw: string): boolean {
  if (raw.length > HIGHLIGHT_MAX_CHARS) return true;
  let lines = 1;
  for (let i = raw.indexOf('\n'); i !== -1; i = raw.indexOf('\n', i + 1)) {
    if (++lines > HIGHLIGHT_MAX_LINES) return true;
  }
  return false;
}

/** The highlighted lines of a code block so far. */
export interface CodeHighlight {
  /** The text tokenized: whole lines joined by '\n'. */
  text: string;
  lines: HighlightToken[][];
  /** The grammar's state at the end of text, where the next line continues from. */
  state: ChunkState;
}

/**
 * Highlights text, reusing prev when text continues it with more lines: only the new lines
 * are tokenized, from the grammar's state where prev ended (a line can open a string or a
 * comment the next lines are inside). Any other text is tokenized from the start.
 */
export function extendHighlight(
  prev: CodeHighlight | null,
  text: string,
  tokenize: ChunkTokenizer,
): CodeHighlight {
  if (prev && prev.text === text) return prev;
  const continues =
    prev !== null &&
    prev.state !== undefined &&
    text.startsWith(prev.text) &&
    text.charCodeAt(prev.text.length) === 10;
  if (!continues) {
    const res = tokenize(text, {});
    return { text, lines: res.lines, state: res.state };
  }
  const res = tokenize(text.slice(prev.text.length + 1), { state: prev.state });
  return { text, lines: prev.lines.concat(res.lines), state: res.state };
}

function plainLines(text: string): HighlightToken[][] {
  return text.split('\n').map((line) => [{ content: line }]);
}

function CodeBlockView(props: {
  id: number;
  lang: string;
  raw: string;
  streaming: boolean;
  theme: 'dark' | 'light';
  copied: boolean;
  onCopy: () => void;
}) {
  // The block's object is new on every parse; equal text stops here.
  const raw = createMemo(() => props.raw);
  const canonicalLang = createMemo(() => normalizeShikiLang(props.lang));
  const isDiff = createMemo(() => canonicalLang() === 'diff');
  const tooLarge = createMemo(() => exceedsHighlightCap(raw()));

  // While streaming, only the completed lines are highlighted: the last one is still arriving.
  // This changes once per completed line, not per character.
  const target = createMemo(() => {
    const r = raw();
    if (!props.streaming) return r;
    const nl = r.lastIndexOf('\n');
    return nl > 0 ? r.slice(0, nl) : '';
  });

  type Highlighted = { lang: string; theme: 'dark' | 'light'; code: CodeHighlight };
  const [hl, setHl] = createSignal<Highlighted | null>(null);
  let shown: Highlighted | null = null;
  let tokenizer: { lang: string; theme: 'dark' | 'light'; tokenize: ChunkTokenizer } | null = null;

  createEffect(
    () => ({ text: target(), lang: canonicalLang(), theme: props.theme, off: tooLarge() }),
    ({ text, lang, theme, off }) => {
      if (off || lang === 'plaintext' || !text) {
        shown = null;
        setHl(null);
        return;
      }
      const highlight = (tokenize: ChunkTokenizer) => {
        const prev = shown && shown.lang === lang && shown.theme === theme ? shown.code : null;
        try {
          const code = extendHighlight(prev, text, tokenize);
          if (code === prev) return;
          shown = { lang, theme, code };
        } catch {
          shown = null;
        }
        setHl(shown);
      };
      if (tokenizer && tokenizer.lang === lang && tokenizer.theme === theme) {
        highlight(tokenizer.tokenize);
        return;
      }
      let cancelled = false;
      void chunkTokenizer(lang, theme).then((tokenize) => {
        if (cancelled || !tokenize) return;
        tokenizer = { lang, theme, tokenize };
        highlight(tokenize);
      });
      return () => {
        cancelled = true;
      };
    },
  );

  // The highlighted lines, then the rest of the block (the line still streaming) plain.
  const displayLines = createMemo<HighlightToken[][]>(() => {
    if (tooLarge()) return [];
    const r = raw();
    const h = hl();
    if (h && h.lang === canonicalLang() && h.theme === props.theme) {
      const done = h.code;
      if (done.text === r) return done.lines;
      if (r.startsWith(done.text) && r.charCodeAt(done.text.length) === 10) {
        return done.lines.concat(plainLines(r.slice(done.text.length + 1)));
      }
    }
    return plainLines(r);
  });

  return (
    <div class="md-code-block sy-md-block-enter" data-testid="md-code-block" data-lang={canonicalLang()}>
      <div class="flex items-center justify-between px-3 py-1.5 border-b border-[var(--sy-hairline)] bg-[var(--sy-raised)] fs-10.5 text-[var(--sy-text-muted)]">
        <span class={['font-mono-ide', { 'md-code-lang': !!props.lang }]}>
          {props.lang || 'code'}
        </span>
        <button
          type="button"
          onClick={() => props.onCopy()}
          aria-label={`Copy ${props.lang || 'code'} block`}
          class="inline-flex items-center gap-1 rounded px-1.5 py-0.5 hover:bg-[var(--sy-raised-strong)] text-[var(--sy-text-secondary)] hover:text-[var(--sy-text)] transition cursor-pointer"
        >
          <Icon name="copy" size={14} />
          <span>{props.copied ? 'Copied' : 'Copy'}</span>
        </button>
      </div>
      <pre class="md-code-pre font-mono-ide fs-11.5 text-[var(--sy-text)] leading-relaxed">
        <code>
          <Show when={!tooLarge()} fallback={<span class="md-code-line">{raw()}</span>}>
            <For each={displayLines()} keyed={false}>
              {(line) => (
                <span class={['md-code-line', diffLineClass(line(), isDiff())]}>
                  <For each={line()} keyed={false}>
                    {(tok) => (
                      <Show when={tok().color} fallback={<>{tok().content}</>}>
                        {(col) => <span style={{ color: col() }}>{tok().content}</span>}
                      </Show>
                    )}
                  </For>
                </span>
              )}
            </For>
          </Show>
        </code>
      </pre>
    </div>
  );
}

function FilePill(props: {
  path: string;
  line?: number;
  bare?: boolean;
  roots?: PathRoots | null;
  knownPaths?: readonly string[];
  onOpenFile?: (path: string, line?: number) => void;
}) {
  // A bare name reaches here only once it resolves (CodeSpan); it shows as written.
  const opens = createMemo(() =>
    props.bare
      ? (resolveBareName(props.path, props.knownPaths) ?? props.path)
      : resolveKnownPath(props.path, props.knownPaths),
  );
  const displayPath = createMemo(() => (props.bare ? props.path : opens()));

  return (
    <Show
      when={props.onOpenFile}
      fallback={
        <span class="md-file font-mono-ide" data-testid="md-file" title={opens()}>
          <span class="md-file-icon">
            <Icon name="file" size={13} />
          </span>
          <PathChip inline path={displayPath()} roots={props.roots} chars={48} />
          <Show when={props.line}>
            {(line) => <span class="md-file-line">:{line()}</span>}
          </Show>
        </span>
      }
    >
      <button
        type="button"
        class="md-file font-mono-ide"
        data-testid="md-file"
        aria-label={`Open ${opens()}`}
        onClick={() => props.onOpenFile?.(opens(), props.line)}
      >
        <span class="md-file-icon">
          <Icon name="file" size={13} />
        </span>
        <PathChip inline path={displayPath()} roots={props.roots} chars={48} />
        <Show when={props.line}>
          {(line) => <span class="md-file-line">:{line()}</span>}
        </Show>
      </button>
    </Show>
  );
}

/** Inline code; a bare file name in it is a file pill once the name resolves to a file. */
function CodeSpan(props: {
  text: string;
  file?: { path: string; line?: number };
  roots?: PathRoots | null;
  knownPaths?: readonly string[];
  onOpenFile?: (path: string, line?: number) => void;
}) {
  const file = createMemo(() => {
    const f = props.file;
    return f && resolveBareName(f.path, props.knownPaths) !== null ? f : undefined;
  });
  return (
    <Show when={file()} fallback={<code class="md-inline-code font-mono-ide">{props.text}</code>}>
      {(f) => (
        <FilePill
          path={f().path}
          line={f().line}
          bare
          roots={props.roots}
          knownPaths={props.knownPaths}
          onOpenFile={props.onOpenFile}
        />
      )}
    </Show>
  );
}

function InlineList(props: {
  nodes: readonly MdInline[];
  roots?: PathRoots | null;
  knownPaths?: readonly string[];
  onOpenFile?: (path: string, line?: number) => void;
}) {
  return (
    <For each={props.nodes}>
      {(n) => (
        <Switch>
          <Match when={n.kind === 'code' ? n : undefined}>
            {(c) => (
              <CodeSpan
                text={c().text}
                file={c().file}
                roots={props.roots}
                knownPaths={props.knownPaths}
                onOpenFile={props.onOpenFile}
              />
            )}
          </Match>
          <Match when={n.kind === 'strong' ? n : undefined}>
            {(s) => (
              <strong class="font-semibold text-[var(--sy-md-strong)]">
                <InlineList
                  nodes={s().children}
                  roots={props.roots}
                  knownPaths={props.knownPaths}
                  onOpenFile={props.onOpenFile}
                />
              </strong>
            )}
          </Match>
          <Match when={n.kind === 'em' ? n : undefined}>
            {(e) => (
              <em class="italic text-[var(--sy-text)]">
                <InlineList
                  nodes={e().children}
                  roots={props.roots}
                  knownPaths={props.knownPaths}
                  onOpenFile={props.onOpenFile}
                />
              </em>
            )}
          </Match>
          <Match when={n.kind === 'del' ? n : undefined}>
            {(d) => (
              <del class="text-[var(--sy-text-secondary)]">
                <InlineList
                  nodes={d().children}
                  roots={props.roots}
                  knownPaths={props.knownPaths}
                  onOpenFile={props.onOpenFile}
                />
              </del>
            )}
          </Match>
          <Match when={n.kind === 'link' ? n : undefined}>
            {(l) => (
              <a
                href={l().href}
                target="_blank"
                rel="noopener noreferrer"
                class="md-link"
              >
                <InlineList
                  nodes={l().children}
                  roots={props.roots}
                  knownPaths={props.knownPaths}
                  onOpenFile={props.onOpenFile}
                />
              </a>
            )}
          </Match>
          <Match when={n.kind === 'file' ? n : undefined}>
            {(f) => (
              <FilePill
                path={f().path}
                line={f().line}
                roots={props.roots}
                knownPaths={props.knownPaths}
                onOpenFile={props.onOpenFile}
              />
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
          knownPaths={props.knownPaths}
          onOpenFile={props.onOpenFile}
          streaming={props.streaming}
          theme={props.theme}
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
            knownPaths={props.knownPaths}
            onOpenFile={props.onOpenFile}
            streaming={props.streaming}
            theme={props.theme}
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
                    <h4 class="font-semibold text-[var(--sy-md-heading)] sy-md-block-enter">
                      <InlineList
                        nodes={h().inlines}
                        roots={props.roots}
                        knownPaths={props.knownPaths}
                        onOpenFile={props.onOpenFile}
                      />
                    </h4>
                  }
                >
                  <Match when={h().level === 1}>
                    <h1 class="fs-16 font-semibold text-[var(--sy-md-heading)] pt-1 pb-1 border-b border-[var(--sy-hairline)] sy-md-block-enter">
                      <InlineList
                        nodes={h().inlines}
                        roots={props.roots}
                        knownPaths={props.knownPaths}
                        onOpenFile={props.onOpenFile}
                      />
                    </h1>
                  </Match>
                  <Match when={h().level === 2}>
                    <h2 class="fs-14.5 font-semibold text-[var(--sy-md-heading)] pt-1.5 pb-0.5 border-b border-[var(--sy-border-subtle)] sy-md-block-enter">
                      <InlineList
                        nodes={h().inlines}
                        roots={props.roots}
                        knownPaths={props.knownPaths}
                        onOpenFile={props.onOpenFile}
                      />
                    </h2>
                  </Match>
                  <Match when={h().level === 3}>
                    <h3 class="fs-13.5 font-semibold text-[var(--sy-md-heading-accent)] pt-0.5 sy-md-block-enter">
                      <InlineList
                        nodes={h().inlines}
                        roots={props.roots}
                        knownPaths={props.knownPaths}
                        onOpenFile={props.onOpenFile}
                      />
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
                <CodeBlockView
                  id={c().id}
                  lang={c().lang}
                  raw={c().raw}
                  streaming={props.streaming}
                  theme={props.theme}
                  copied={props.copiedBlockId === c().id}
                  onCopy={() => props.onCopyCode(c().id, c().raw)}
                />
              )}
            </Match>
            <Match when={block().kind === 'quote' ? (block() as Extract<MarkdownBlock, { kind: 'quote' }>) : undefined}>
              {(q) => (
                <blockquote class="md-quote">
                  <BlockList
                    blocks={q().blocks}
                    roots={props.roots}
                    knownPaths={props.knownPaths}
                    onOpenFile={props.onOpenFile}
                    streaming={props.streaming}
                    theme={props.theme}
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
                    <ul class="md-ul list-disc pl-5 space-y-1">
                      <For each={l().items} keyed={false}>
                        {(item) => (
                          <li class={['md-li', { 'list-none -ml-5': item().task }]}>
                            <ListItemView
                              item={item()}
                              roots={props.roots}
                              knownPaths={props.knownPaths}
                              onOpenFile={props.onOpenFile}
                              streaming={props.streaming}
                              theme={props.theme}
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
                    class="md-ol list-decimal pl-5 space-y-1"
                    start={l().start === 1 ? undefined : l().start}
                  >
                    <For each={l().items} keyed={false}>
                      {(item) => (
                        <li class="md-li">
                          <ListItemView
                            item={item()}
                            roots={props.roots}
                            knownPaths={props.knownPaths}
                            onOpenFile={props.onOpenFile}
                            streaming={props.streaming}
                            theme={props.theme}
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
                                'px-3 py-1.5 font-semibold text-[var(--sy-md-heading)] border-b border-[var(--sy-hairline)] align-bottom',
                                alignClass(tb().align[idx()]),
                              ]}
                            >
                              <InlineList
                                nodes={cell}
                                roots={props.roots}
                                knownPaths={props.knownPaths}
                                onOpenFile={props.onOpenFile}
                              />
                            </th>
                          )}
                        </For>
                      </tr>
                    </thead>
                    <tbody>
                      <For each={tb().rows}>
                        {(row) => (
                          <tr class="border-t border-[var(--sy-hairline)] first:border-t-0 hover:bg-[var(--sy-field-bg)] transition-colors">
                            <For each={row}>
                              {(cell, idx) => (
                                <td
                                  class={[
                                    'px-3 py-1.5 align-top',
                                    alignClass(tb().align[idx()]),
                                  ]}
                                >
                                  <InlineList
                                    nodes={cell}
                                    roots={props.roots}
                                    knownPaths={props.knownPaths}
                                    onOpenFile={props.onOpenFile}
                                  />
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
                  <InlineList
                    nodes={t().inlines}
                    roots={props.roots}
                    knownPaths={props.knownPaths}
                    onOpenFile={props.onOpenFile}
                  />
                </div>
              )}
            </Match>
            <Match when={block().kind === 'p' ? (block() as Extract<MarkdownBlock, { kind: 'p' }>) : undefined}>
              {(p) => (
                <p class="break-words sy-md-block-enter">
                  <InlineList
                    nodes={p().inlines}
                    roots={props.roots}
                    knownPaths={props.knownPaths}
                    onOpenFile={props.onOpenFile}
                  />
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
  /** File paths touched in this conversation, used to resolve bare filenames (`App.tsx`) into clickable pills. */
  knownPaths?: readonly string[];
  /** Optional callback invoked when a local file chip is clicked. When omitted, file chips render statically. */
  onOpenFile?: (path: string, line?: number) => void;
  class?: string;
}

/**
 * Safe AST-based GFM markdown renderer (zero `innerHTML`) with smooth streaming reveal,
 * lazy Shiki syntax highlighting, interactive local file pills, and copyable code blocks.
 */
export function MarkdownView(props: MarkdownViewProps) {
  const app = useApp();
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

  // Each parse makes new objects; sharing them with the last parse keeps every unchanged
  // block, inline and list item the same object, so the lists below keep their DOM.
  const parseStreaming = streamingMarkdownParser();
  const blocks = createMemo<MarkdownBlock[]>((prev) =>
    shareStructure(prev, props.streaming ? parseStreaming(displayedContent()) : parseMarkdown(displayedContent())),
  );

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
        'sy-md-root fs-13 leading-relaxed break-words',
        { 'sy-md-streaming': !!props.streaming },
        props.class,
      ]}
    >
      <BlockList
        blocks={blocks()}
        roots={props.roots}
        knownPaths={props.knownPaths}
        onOpenFile={props.onOpenFile}
        streaming={!!props.streaming}
        theme={app.theme.resolved()}
        copiedBlockId={copiedBlockId()}
        onCopyCode={(id, raw) => void copyCode(id, raw)}
      />
    </div>
  );
}

export default MarkdownView;
