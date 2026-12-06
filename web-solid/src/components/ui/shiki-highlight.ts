import { createHighlighterCore, type HighlighterCore, type LanguageRegistration } from 'shiki/core';
import { createJavaScriptRegexEngine } from 'shiki/engine/javascript';

export type SupportedLang = 'ts' | 'tsx' | 'go' | 'json' | 'bash' | 'markdown' | 'css' | 'text';

const LANG_LOADERS: Record<Exclude<SupportedLang, 'text'>, () => Promise<{ default: LanguageRegistration[] }>> = {
  ts: () => import('@shikijs/langs/typescript'),
  tsx: () => import('@shikijs/langs/tsx'),
  go: () => import('@shikijs/langs/go'),
  json: () => import('@shikijs/langs/json'),
  bash: () => import('@shikijs/langs/bash'),
  markdown: () => import('@shikijs/langs/markdown'),
  css: () => import('@shikijs/langs/css'),
};

let highlighterPromise: Promise<HighlighterCore> | null = null;
const loadedLangs = new Set<string>();

async function getHighlighter(): Promise<HighlighterCore> {
  highlighterPromise ??= (async () => {
    const [darkTheme, lightTheme] = await Promise.all([
      import('@shikijs/themes/github-dark-default'),
      import('@shikijs/themes/github-light-default'),
    ]);
    return createHighlighterCore({
      themes: [darkTheme.default, lightTheme.default],
      langs: [],
      // Pure JS regex engine — zero Oniguruma WASM binary in the bundle.
      engine: createJavaScriptRegexEngine(),
    });
  })();
  return highlighterPromise;
}

export interface HighlightToken {
  content: string;
  color?: string;
}

/**
 * Lazy-highlights source code into token lines (no innerHTML injection required).
 * Each language grammar is code-split and fetched on first use.
 */
export async function highlightCodeLines(
  code: string,
  lang: SupportedLang,
  theme: 'dark' | 'light' = 'dark',
): Promise<HighlightToken[][]> {
  if (lang === 'text') {
    return code.split('\n').map((line) => [{ content: line }]);
  }
  const hl = await getHighlighter();
  if (!loadedLangs.has(lang)) {
    const mod = await LANG_LOADERS[lang]();
    await hl.loadLanguage(mod.default);
    loadedLangs.add(lang);
  }
  const res = hl.codeToTokens(code, {
    lang: lang === 'ts' ? 'typescript' : lang,
    theme: theme === 'dark' ? 'github-dark-default' : 'github-light-default',
  });
  return res.tokens.map((line) => line.map((t) => ({ content: t.content, color: t.color })));
}
