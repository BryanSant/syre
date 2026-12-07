import { createHighlighterCore, type HighlighterCore, type LanguageRegistration } from 'shiki/core';
import { createJavaScriptRegexEngine } from 'shiki/engine/javascript';

type GrammarLoader = () => Promise<{ default: LanguageRegistration[] }>;

/**
 * Curated on-demand Shiki grammar registry covering ~55 developer languages & config formats.
 * Every entry code-splits into its own Vite chunk and is fetched only when a file of that
 * language is opened. Unknown languages gracefully fall back to plaintext.
 */
const GRAMMAR_LOADERS: Record<string, GrammarLoader> = {
  astro: () => import('@shikijs/langs/astro'),
  bat: () => import('@shikijs/langs/bat'),
  c: () => import('@shikijs/langs/c'),
  clojure: () => import('@shikijs/langs/clojure'),
  cmake: () => import('@shikijs/langs/cmake'),
  cpp: () => import('@shikijs/langs/cpp'),
  csharp: () => import('@shikijs/langs/csharp'),
  css: () => import('@shikijs/langs/css'),
  dart: () => import('@shikijs/langs/dart'),
  diff: () => import('@shikijs/langs/diff'),
  dockerfile: () => import('@shikijs/langs/dockerfile'),
  elixir: () => import('@shikijs/langs/elixir'),
  go: () => import('@shikijs/langs/go'),
  graphql: () => import('@shikijs/langs/graphql'),
  groovy: () => import('@shikijs/langs/groovy'),
  haskell: () => import('@shikijs/langs/haskell'),
  hcl: () => import('@shikijs/langs/hcl'),
  html: () => import('@shikijs/langs/html'),
  ini: () => import('@shikijs/langs/ini'),
  java: () => import('@shikijs/langs/java'),
  javascript: () => import('@shikijs/langs/javascript'),
  json: () => import('@shikijs/langs/json'),
  jsonc: () => import('@shikijs/langs/jsonc'),
  jsx: () => import('@shikijs/langs/jsx'),
  kotlin: () => import('@shikijs/langs/kotlin'),
  less: () => import('@shikijs/langs/less'),
  lua: () => import('@shikijs/langs/lua'),
  makefile: () => import('@shikijs/langs/makefile'),
  markdown: () => import('@shikijs/langs/markdown'),
  mdx: () => import('@shikijs/langs/mdx'),
  nginx: () => import('@shikijs/langs/nginx'),
  nix: () => import('@shikijs/langs/nix'),
  'objective-c': () => import('@shikijs/langs/objective-c'),
  perl: () => import('@shikijs/langs/perl'),
  php: () => import('@shikijs/langs/php'),
  powershell: () => import('@shikijs/langs/powershell'),
  prisma: () => import('@shikijs/langs/prisma'),
  proto: () => import('@shikijs/langs/proto'),
  python: () => import('@shikijs/langs/python'),
  r: () => import('@shikijs/langs/r'),
  ruby: () => import('@shikijs/langs/ruby'),
  rust: () => import('@shikijs/langs/rust'),
  scala: () => import('@shikijs/langs/scala'),
  scss: () => import('@shikijs/langs/scss'),
  shellscript: () => import('@shikijs/langs/shellscript'),
  sql: () => import('@shikijs/langs/sql'),
  svelte: () => import('@shikijs/langs/svelte'),
  swift: () => import('@shikijs/langs/swift'),
  terraform: () => import('@shikijs/langs/terraform'),
  toml: () => import('@shikijs/langs/toml'),
  tsx: () => import('@shikijs/langs/tsx'),
  typescript: () => import('@shikijs/langs/typescript'),
  vue: () => import('@shikijs/langs/vue'),
  xml: () => import('@shikijs/langs/xml'),
  yaml: () => import('@shikijs/langs/yaml'),
  zig: () => import('@shikijs/langs/zig'),
};

/** Common Markdown fenced-code aliases → canonical grammar keys. */
const ALIASES: Record<string, string> = {
  ts: 'typescript',
  js: 'javascript',
  py: 'python',
  rb: 'ruby',
  rs: 'rust',
  kt: 'kotlin',
  cs: 'csharp',
  sh: 'shellscript',
  bash: 'shellscript',
  zsh: 'shellscript',
  shell: 'shellscript',
  yml: 'yaml',
  md: 'markdown',
  protobuf: 'proto',
  tf: 'terraform',
  ps1: 'powershell',
  pwsh: 'powershell',
  objc: 'objective-c',
  'c++': 'cpp',
  cc: 'cpp',
  cxx: 'cpp',
  docker: 'dockerfile',
  make: 'makefile',
  patch: 'diff',
  text: 'plaintext',
  txt: 'plaintext',
};

export type SupportedLang = keyof typeof GRAMMAR_LOADERS | 'plaintext' | (string & {});

export function normalizeShikiLang(raw: string | undefined): string {
  const key = (raw ?? '').trim().toLowerCase();
  if (!key) return 'plaintext';
  const mapped = ALIASES[key] ?? key;
  return mapped in GRAMMAR_LOADERS ? mapped : 'plaintext';
}

export const REGISTERED_SHIKI_LANGS = Object.keys(GRAMMAR_LOADERS);

let highlighterPromise: Promise<HighlighterCore> | null = null;
const loadedLangs = new Set<string>();
const inflightLangs = new Map<string, Promise<void>>();

async function getHighlighter(): Promise<HighlighterCore> {
  highlighterPromise ??= (async () => {
    const [darkTheme, lightTheme] = await Promise.all([
      import('@shikijs/themes/github-dark-default'),
      import('@shikijs/themes/github-light-default'),
    ]);
    return createHighlighterCore({
      themes: [darkTheme.default, lightTheme.default],
      langs: [],
      // Pure JS regex engine (forgiving mode handles rare Oniguruma extensions without WASM).
      engine: createJavaScriptRegexEngine({ forgiving: true }),
    });
  })();
  return highlighterPromise;
}

async function ensureLang(hl: HighlighterCore, lang: string): Promise<void> {
  if (loadedLangs.has(lang)) return;
  let pending = inflightLangs.get(lang);
  if (!pending) {
    const loader = GRAMMAR_LOADERS[lang];
    if (!loader) return;
    pending = loader().then(async (mod) => {
      await hl.loadLanguage(mod.default);
      loadedLangs.add(lang);
    }).finally(() => {
      inflightLangs.delete(lang);
    });
    inflightLangs.set(lang, pending);
  }
  await pending;
}

export interface HighlightToken {
  content: string;
  color?: string;
}

/** The grammar's state at the end of a chunk: the next chunk continues from it. */
export type ChunkState = unknown;

/**
 * Tokenizes one chunk of lines, continuing from the previous chunk's state, else guessing
 * it from `context` (the lines just above the chunk). The code view tokenizes only the
 * chunks it shows.
 */
export type ChunkTokenizer = (
  code: string,
  from: { state?: ChunkState; context?: string },
) => { lines: HighlightToken[][]; state: ChunkState };

/** Longest line Shiki tokenizes; longer ones stay plain. */
const TOKENIZE_MAX_LINE = 2000;

/** A chunk tokenizer for lang, or null for plain text (or a grammar that failed to load). */
export async function chunkTokenizer(lang: SupportedLang, theme: 'dark' | 'light'): Promise<ChunkTokenizer | null> {
  const canonical = normalizeShikiLang(lang);
  if (canonical === 'plaintext') return null;
  try {
    const hl = await getHighlighter();
    await ensureLang(hl, canonical);
    if (!loadedLangs.has(canonical)) return null;
    const themeName = theme === 'dark' ? 'github-dark-default' : 'github-light-default';
    return (code, from) => {
      const res = hl.codeToTokens(code, {
        lang: canonical,
        theme: themeName,
        tokenizeMaxLineLength: TOKENIZE_MAX_LINE,
        ...(from.state ? { grammarState: from.state as never } : from.context ? { grammarContextCode: from.context } : {}),
      });
      return {
        lines: res.tokens.map((line) => line.map((t) => ({ content: t.content, color: t.color }))),
        state: res.grammarState,
      };
    };
  } catch {
    return null;
  }
}

/**
 * Lazy-highlights source code into token lines (zero innerHTML injection).
 * Each language grammar is code-split and fetched on first use.
 */
export async function highlightCodeLines(
  code: string,
  lang: SupportedLang,
  theme: 'dark' | 'light' = 'dark',
): Promise<HighlightToken[][]> {
  const canonical = normalizeShikiLang(lang);
  if (canonical === 'plaintext') {
    return code.split('\n').map((line) => [{ content: line }]);
  }
  try {
    const hl = await getHighlighter();
    await ensureLang(hl, canonical);
    const res = hl.codeToTokens(code, {
      lang: canonical,
      theme: theme === 'dark' ? 'github-dark-default' : 'github-light-default',
    });
    return res.tokens.map((line) => line.map((t) => ({ content: t.content, color: t.color })));
  } catch {
    return code.split('\n').map((line) => [{ content: line }]);
  }
}
