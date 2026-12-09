import { describe, expect, it } from 'vitest';

const publicAssetModules = import.meta.glob('/public/**/*');
const sourceModules = import.meta.glob<string>(
  [
    '/src/**/*.{ts,tsx,css}',
    '!/src/**/*.spec.{ts,tsx}',
    '/index.html',
    '/public/manifest.webmanifest',
    '/public/**/*.js',
  ],
  { query: '?raw', import: 'default', eager: true },
);

const publicAssets = Object.keys(publicAssetModules).map((p) => p.replace(/^\/public\//, ''));

/** A character that continues a file name or URL path. */
const NAME_CHAR = /[\w.\-~%]/;
const PATH_CHAR = /[\w.\-~%/:@]/;

/**
 * Every place text names one of the assets as a relative path (`logo.svg`, `./logo.svg`,
 * `logo.svg?v=2`, `url(logo.svg)`, in any quotes, a template string or none) or as a
 * protocol-relative one (`//logo.svg`): each would resolve against the page's route, or
 * another host, instead of the hub's root. `/logo.svg`, and a longer name that merely
 * contains an asset's (`mylogo.svg`, `img/logo.svg`), are fine.
 */
function relativeAssetRefs(text: string, assets: readonly string[]): { at: number; ref: string }[] {
  const out: { at: number; ref: string }[] = [];
  for (const asset of assets) {
    for (let i = text.indexOf(asset); i >= 0; i = text.indexOf(asset, i + 1)) {
      const after = text[i + asset.length] ?? '';
      if (NAME_CHAR.test(after)) continue;
      const b1 = text[i - 1] ?? '';
      const b2 = text[i - 2] ?? '';
      const b3 = text[i - 3] ?? '';
      if (b1 === '/') {
        // "/logo.svg" is root-relative unless the slash is part of a longer path or
        // another slash makes it protocol-relative ("//logo.svg").
        if (b2 === '/' && !PATH_CHAR.test(b3)) out.push({ at: i - 2, ref: `//${asset}` });
        else if (b2 === '.' && !PATH_CHAR.test(b3)) out.push({ at: i - 2, ref: `./${asset}` });
        continue;
      }
      if (NAME_CHAR.test(b1)) continue;
      out.push({ at: i, ref: asset });
    }
  }
  return out;
}

/**
 * Scans from start, past quotes and JSX braces (`onLoad={() => x}`), to the first `>` at
 * brace depth 0 (the end of a tag) or, with closeBrace, to the `}` that closes depth 1.
 */
function scanEnd(text: string, start: number, closeBrace = false): number {
  let depth = 0;
  let quote = '';
  for (let i = start; i < text.length; i++) {
    const c = text[i];
    if (quote) {
      if (c === quote && text[i - 1] !== '\\') quote = '';
    } else if (c === '"' || c === "'" || c === '`') quote = c;
    else if (c === '{') depth++;
    else if (c === '}') {
      depth--;
      if (closeBrace && depth === 0) return i;
    } else if (c === '>' && depth === 0 && !closeBrace) return i;
  }
  return text.length;
}

/** The string literals in a JS expression or attribute value. */
function stringLiterals(expr: string): string[] {
  return [...expr.matchAll(/(['"`])((?:\\.|(?!\1)[^\\])*)\1/g)].map((m) => m[2]);
}

/**
 * The URLs every `<img>` tag's src can take that are not root-relative or absolute: a
 * quoted src, or any string literal in a `src={…}` expression that looks like a path.
 */
function relativeImgSrcs(text: string): string[] {
  const out: string[] = [];
  for (const m of text.matchAll(/<img\b/g)) {
    const tag = text.slice(m.index, scanEnd(text, m.index));
    const src = /\bsrc=(?:(['"])([^'"]*)\1|\{)/.exec(tag);
    if (!src) continue;
    let values: string[];
    if (src[1]) values = [src[2]];
    else {
      const open = src.index + src[0].length - 1;
      values = stringLiterals(tag.slice(open, scanEnd(tag, open, true)));
    }
    for (const v of values) {
      if (/^(\/(?!\/)|https?:\/\/|data:|blob:)/.test(v)) continue;
      if (/^[\w./-]+\.\w+(?:[?#]\S*)?$/.test(v)) out.push(v);
    }
  }
  return out;
}

describe('public asset path scanners', () => {
  const assets = ['logo.svg', 'agents/claude.svg'];

  it('finds relative references in any quoting, with a query, in CSS and past an earlier apostrophe', () => {
    const refs = (t: string) => relativeAssetRefs(t, assets).map((r) => r.ref);
    expect(refs(`const it's = "logo.svg";`)).toEqual(['logo.svg']);
    expect(refs('const u = `logo.svg?v=2`;')).toEqual(['logo.svg']);
    expect(refs('background: url(logo.svg);')).toEqual(['logo.svg']);
    expect(refs("src='./logo.svg'")).toEqual(['./logo.svg']);
    expect(refs("src='//logo.svg'")).toEqual(['//logo.svg']);
    expect(refs("icon: 'agents/claude.svg'")).toEqual(['agents/claude.svg']);
    expect(refs("src='/logo.svg' src='/agents/claude.svg' 'https://x.dev/logo.svg' 'mylogo.svg' 'img/logo.svg' 'logo.svgz'")).toEqual([]);
  });

  it('reads an <img> src past arrow functions, and in a src={…} expression', () => {
    expect(relativeImgSrcs('<img onLoad={() => setOk(true)} src="logo.png" />')).toEqual(['logo.png']);
    expect(relativeImgSrcs("<img src={dark() ? 'logo-dark.png' : '/logo.png'} />")).toEqual(['logo-dark.png']);
    expect(relativeImgSrcs('<img src="//cdn.example/x.png" />')).toEqual(['//cdn.example/x.png']);
    expect(relativeImgSrcs('<img src={url()} alt="a b" /> <img src="/logo.svg" /> <img src="data:image/png;base64,AA" />')).toEqual([]);
  });
});

describe('public asset paths', () => {
  it('discovers public assets and source files', () => {
    expect(publicAssets).toContain('logo.svg');
    expect(publicAssets).toContain('crown.svg');
    expect(Object.keys(sourceModules).length).toBeGreaterThan(0);
  });

  it('references every public asset from the root so nested SPA routes never break', () => {
    const violations: string[] = [];
    for (const [filePath, text] of Object.entries(sourceModules)) {
      for (const { at, ref } of relativeAssetRefs(text, publicAssets)) {
        const line = text.slice(0, at).split('\n').length;
        violations.push(`${filePath}:${line}: "${ref}" should be "/${ref.replace(/^\.?\/+/, '')}"`);
      }
    }
    expect(violations).toEqual([]);
  });

  it('gives every <img> a root-relative or absolute src', () => {
    const violations: string[] = [];
    for (const [filePath, text] of Object.entries(sourceModules)) {
      if (!/\.(tsx|html)$/.test(filePath)) continue;
      for (const src of relativeImgSrcs(text)) violations.push(`${filePath}: <img src="${src}"> must start with "/"`);
    }
    expect(violations).toEqual([]);
  });
});
