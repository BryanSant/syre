import { describe, expect, it } from 'vitest';
import { PathRoots, fitPath, fitPathChars, fullText, pathParts } from './path-display';

const MAC: PathRoots = {
  home: '/Users/bsant',
  cwd: '/Users/bsant/src/oss/syre',
  roots: [{ path: '/Users/bsant/src/oss/syre', name: 'syre' }],
};

const len = (s: string) => s.length;

describe('pathParts: the base a path is shown from', () => {
  it('shows a path inside the repo from the repo name', () => {
    const p = pathParts('/Users/bsant/src/oss/syre/foo.txt', MAC);
    expect(fullText(p)).toBe('syre/foo.txt');
    expect(p.absolute).toBe('/Users/bsant/src/oss/syre/foo.txt');
  });

  it('names a checkout by its repo, whatever its folder is called', () => {
    const roots: PathRoots = {
      home: '/Users/bsant',
      roots: [{ path: '/Users/bsant/src/.syre/checkouts/t7qk3m/syre', name: 'syre' }],
    };
    expect(fullText(pathParts('/Users/bsant/src/.syre/checkouts/t7qk3m/syre/web/a.ts', roots))).toBe(
      'syre/web/a.ts',
    );
  });

  it('uses the deepest repo when roots nest', () => {
    const roots: PathRoots = {
      home: '/h',
      roots: [
        { path: '/h/src', name: 'src' },
        { path: '/h/src/lib', name: 'lib' },
      ],
    };
    expect(fullText(pathParts('/h/src/lib/x.go', roots))).toBe('lib/x.go');
  });

  it('shows a path outside the repo but in home from ~', () => {
    expect(fullText(pathParts('/Users/bsant/src/oss/information.md', MAC))).toBe(
      '~/src/oss/information.md',
    );
  });

  it('shows a path outside home as absolute', () => {
    const p = pathParts('/private/var/tmp/x/desktop-14.png', MAC);
    expect(p.first).toBe('/private');
    expect(fullText(p)).toBe('/private/var/tmp/x/desktop-14.png');
  });

  it('matches by segment: a sibling whose name starts with the repo name is not in it', () => {
    expect(fullText(pathParts('/Users/bsant/src/oss/syre2/a.ts', MAC))).toBe(
      '~/src/oss/syre2/a.ts',
    );
  });

  it('resolves a relative path against the cwd', () => {
    expect(fullText(pathParts('web/src/main.ts', MAC))).toBe('syre/web/src/main.ts');
    expect(pathParts('./web/../go.mod', MAC).absolute).toBe('/Users/bsant/src/oss/syre/go.mod');
  });

  it('expands ~/ from the home', () => {
    const p = pathParts('~/notes/todo.md', MAC);
    expect(p.absolute).toBe('/Users/bsant/notes/todo.md');
    expect(fullText(p)).toBe('~/notes/todo.md');
  });

  it('keeps a relative path as given when nothing resolves it', () => {
    const p = pathParts('src/a.ts', null);
    expect(fullText(p)).toBe('src/a.ts');
    expect(p.name).toBe('a.ts');
  });

  it('handles Windows paths case-insensitively with backslashes', () => {
    const roots: PathRoots = {
      home: 'C:\\Users\\bsant',
      roots: [{ path: 'C:\\Users\\bsant\\src\\syre', name: 'syre' }],
    };
    expect(fullText(pathParts('c:\\users\\BSANT\\src\\syre\\web\\a.ts', roots))).toBe(
      'syre\\web\\a.ts',
    );
    expect(fullText(pathParts('C:/Users/bsant/Desktop/n.txt', roots))).toBe('~\\Desktop\\n.txt');
    const abs = pathParts('D:\\data\\logs\\x.log', roots);
    expect(abs.first).toBe('D:\\data');
    expect(fullText(abs)).toBe('D:\\data\\logs\\x.log');
  });

  it('shows the repo root itself by its name', () => {
    expect(fullText(pathParts('/Users/bsant/src/oss/syre', MAC))).toBe('syre');
  });
});

describe('fitPath: the file name survives', () => {
  const deep = pathParts(
    '/Users/bsant/src/oss/syre/web/src/app/features/chat/transcript/chat-transcript.component.ts',
    MAC,
  );

  it('is the full text when it fits', () => {
    expect(fitPathChars(deep, 200)).toBe(
      'syre/web/src/app/features/chat/transcript/chat-transcript.component.ts',
    );
  });

  it('drops directories from the middle, keeping those nearest the name', () => {
    expect(fitPathChars(deep, 51)).toBe('syre/…/chat/transcript/chat-transcript.component.ts');
    expect(fitPathChars(deep, 46)).toBe('syre/…/transcript/chat-transcript.component.ts');
    expect(fitPathChars(deep, 37)).toBe('syre/…/chat-transcript.component.ts');
  });

  it('keeps the first absolute directory', () => {
    const p = pathParts(
      '/private/var/tmp/claude-502/-Users-bsant-src-oss-syre/c6635126-dca3-482f-996d-3eb16e1c2e6a/scratchpad/shots/desktop-14.png',
      MAC,
    );
    expect(fitPathChars(p, 26)).toBe('/private/…/desktop-14.png');
    expect(fitPathChars(p, 42)).toBe('/private/…/scratchpad/shots/desktop-14.png');
    expect(fitPathChars(p, 41)).toBe('/private/…/shots/desktop-14.png');
  });

  it('shortens the name in its middle, keeping the extension, only when first/…/name does not fit', () => {
    const s = fitPathChars(deep, 24);
    expect(s.startsWith('syre/…/')).toBe(true);
    expect(s.endsWith('.ts')).toBe(true);
    expect(s.length).toBeLessThanOrEqual(24);
    expect(s).toMatch(/^syre\/…\/chat-.*….*\.ts$/);
  });

  it('keeps at least one character of the stem', () => {
    expect(fitPathChars(deep, 3)).toBe('syre/…/c….ts');
  });

  it('with no directories shortens the name after the first segment', () => {
    const p = pathParts('/Users/bsant/src/oss/syre/a-very-long-file-name.json', MAC);
    expect(fitPathChars(p, 31)).toBe('syre/a-very-long-file-name.json');
    const s = fitPathChars(p, 20);
    expect(s.startsWith('syre/')).toBe(true);
    expect(s.endsWith('.json')).toBe(true);
    expect(s.length).toBeLessThanOrEqual(20);
  });

  it('measures by the given function (proportional widths)', () => {
    const wide = (s: string) => [...s].reduce((n, c) => n + (c === 'm' || c === 'w' ? 2 : 1), 0);
    const p = pathParts('/Users/bsant/src/oss/syre/mmm/www/file.ts', MAC);
    expect(fitPath(p, wide, 21)).toBe('syre/…/www/file.ts');
    expect(fitPath(p, len, 21)).toBe('syre/mmm/www/file.ts');
  });

  it('leaves the text whole when the width is unknown', () => {
    expect(fitPath(deep, len, 0)).toBe(fullText(deep));
  });
});
