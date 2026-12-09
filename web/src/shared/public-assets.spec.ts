import { describe, expect, it } from 'vitest';

const publicAssetModules = import.meta.glob('/public/**/*');
const sourceModules = import.meta.glob<string>(
  [
    '/src/**/*.{ts,tsx}',
    '!/src/**/*.spec.{ts,tsx}',
    '/index.html',
    '/public/manifest.webmanifest',
  ],
  { query: '?raw', import: 'default', eager: true },
);

describe('public asset paths', () => {
  const publicAssets = new Set(
    Object.keys(publicAssetModules).map((p) => p.replace(/^\/public\//, '')),
  );

  it('discovers public assets and source files', () => {
    expect(publicAssets.has('logo.svg')).toBe(true);
    expect(publicAssets.has('crown.svg')).toBe(true);
    expect(Object.keys(sourceModules).length).toBeGreaterThan(0);
  });

  it('references every public asset with a leading slash so nested SPA routes never break', () => {
    const violations: string[] = [];
    const quotedString = /(['"`])((?:\.\/)?[^'"`\r\n]+)\1/g;

    for (const [filePath, text] of Object.entries(sourceModules)) {
      const lines = text.split(/\r?\n/);
      for (let i = 0; i < lines.length; i++) {
        const line = lines[i];
        quotedString.lastIndex = 0;
        let match: RegExpExecArray | null;
        while ((match = quotedString.exec(line)) !== null) {
          const val = match[2];
          if (val.startsWith('/')) continue;
          const normalized = val.startsWith('./') ? val.slice(2) : val;
          if (publicAssets.has(normalized)) {
            violations.push(`${filePath}:${i + 1}: "${val}" should be "/${normalized}"`);
          }
        }
      }
    }

    expect(violations).toEqual([]);
  });

  it('uses root-relative or absolute URLs for all static <img src="..."> attributes', () => {
    const violations: string[] = [];
    const staticImgSrc = /<img\b[^>]*\bsrc=(['"])([^'"]+)\1/g;

    for (const [filePath, text] of Object.entries(sourceModules)) {
      if (!/\.(tsx|html)$/.test(filePath)) continue;
      staticImgSrc.lastIndex = 0;
      let match: RegExpExecArray | null;
      while ((match = staticImgSrc.exec(text)) !== null) {
        const src = match[2];
        if (!/^(\/|https?:\/\/|data:)/.test(src)) {
          violations.push(`${filePath}: <img src="${src}"> must start with "/"`);
        }
      }
    }

    expect(violations).toEqual([]);
  });
});
