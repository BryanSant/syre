import { describe, expect, it } from 'vitest';
import type { ChunkTokenizer } from '../components/ui/shiki-highlight';
import {
  codeFileTarget,
  exceedsHighlightCap,
  extendHighlight,
  fileTarget,
  parseInline,
  resolveBareName,
  resolveKnownPath,
} from './MarkdownView';

describe('file links (SYR-A55D7)', () => {

  it('reads local paths and file:// URLs, with a line when given', () => {
    expect(fileTarget('/Users/b/src/a.ts')).toEqual({ path: '/Users/b/src/a.ts' });
    expect(fileTarget('file:///Users/b/My%20Notes/n.md')).toEqual({ path: '/Users/b/My Notes/n.md' });
    expect(fileTarget('file:///C:/work/x.go')).toEqual({ path: 'C:/work/x.go' });
    expect(fileTarget('/a/b.go#L12-L20')).toEqual({ path: '/a/b.go', line: 12 });
    expect(fileTarget('/a/b.go:7:3')).toEqual({ path: '/a/b.go', line: 7 });
    expect(fileTarget('~/notes.md')).toEqual({ path: '~/notes.md' });
    expect(fileTarget('C:\\src\\a.cs')).toEqual({ path: 'C:\\src\\a.cs' });
  });

  it('is not a file for web, relative, protocol-relative or script targets', () => {
    for (const h of ['https://x.example', '//evil.example/x', 'javascript:alert(1)', 'docs/a.md', 'mailto:a@b', '/', '']) {
      expect(fileTarget(h), h).toBeNull();
    }
  });

  it('turns [name](/abs/path) into a file chip, not an anchor', () => {
    const toks = parseInline('see [tool-view.ts](/Users/b/src/syre/web/tool-view.ts#L5)');
    expect(toks).toEqual([
      { kind: 'text', text: 'see ' },
      { kind: 'file', path: '/Users/b/src/syre/web/tool-view.ts', line: 5 },
    ]);
  });

  it('recognizes repo-relative and bare developer file paths in inline code spans', () => {
    expect(codeFileTarget('web/src/shared/MarkdownView.tsx')).toEqual({
      path: 'web/src/shared/MarkdownView.tsx',
    });
    expect(codeFileTarget('internal/worker/chat/acp.go:42')).toEqual({
      path: 'internal/worker/chat/acp.go',
      line: 42,
    });
    expect(codeFileTarget('src\\app.ts:10:4')).toEqual({ path: 'src\\app.ts', line: 10 });
    expect(codeFileTarget('/Users/b/src/app.go#L12')).toEqual({
      path: '/Users/b/src/app.go',
      line: 12,
    });
    expect(codeFileTarget('MarkdownView.tsx')).toEqual({ path: 'MarkdownView.tsx', bare: true });
    expect(codeFileTarget('styles.css:20')).toEqual({ path: 'styles.css', line: 20, bare: true });
    expect(codeFileTarget('main.c:10')).toEqual({ path: 'main.c', line: 10, bare: true });
    expect(codeFileTarget('Makefile')).toEqual({ path: 'Makefile', bare: true });
    expect(codeFileTarget('Dockerfile')).toEqual({ path: 'Dockerfile', bare: true });
  });

  it('rejects routes, MIME types, flags, versions, and member accesses in inline code spans', () => {
    const nonFiles = [
      '',
      '/api/users',
      '/v1/chat/stream',
      'application/json',
      'text/html',
      '--max-warnings',
      '-o/tmp/out.txt',
      'v1.2.3',
      '127.0.0.1',
      'user.name',
      'console.log',
      'arr.map',
      'mu.lock',
      'a.c',
      'https://example.com/a.ts',
      'src/*.ts',
      'foo(bar.ts)',
      'x=a.go',
      'web/src/shared/',
    ];
    for (const sample of nonFiles) {
      expect(codeFileTarget(sample), sample).toBeNull();
    }
  });

  it('promotes backtick file paths while keeping regular inline code as code', () => {
    const toks = parseInline('Check `web/src/App.tsx:12` and pass `--strict` or `user.name`.');
    expect(toks).toEqual([
      { kind: 'text', text: 'Check ' },
      { kind: 'file', path: 'web/src/App.tsx', line: 12 },
      { kind: 'text', text: ' and pass ' },
      { kind: 'code', text: '--strict' },
      { kind: 'text', text: ' or ' },
      { kind: 'code', text: 'user.name' },
      { kind: 'text', text: '.' },
    ]);
  });

  it('resolves paths and bare file names against known conversation paths and root files', () => {
    const known = ['/repo/web/src/shared/MarkdownView.tsx', '/repo/internal/worker/chat/acp.go'];
    expect(resolveKnownPath('web/src/shared/MarkdownView.tsx', known)).toBe('/repo/web/src/shared/MarkdownView.tsx');
    expect(resolveKnownPath('web/src/Other.tsx', known)).toBe('web/src/Other.tsx');
    expect(resolveBareName('MarkdownView.tsx', known)).toBe('/repo/web/src/shared/MarkdownView.tsx');
    expect(resolveBareName('markdownview.tsx', known)).toBe('/repo/web/src/shared/MarkdownView.tsx');
    expect(resolveBareName('Makefile', [])).toBe('Makefile');
    expect(resolveBareName('Other.tsx', known)).toBeNull();
  });

  it('keeps a bare name as inline code unless it resolves: Node.js is not a file', () => {
    const known = ['/repo/web/src/App.js', '/repo/web/src/shared/MarkdownView.tsx'];
    for (const name of ['Node.js', 'Vue.js', 'Next.js', 'Express.js', 'Other.tsx']) {
      expect(parseInline(`\`${name}\``), name).toEqual([
        { kind: 'code', text: name, file: { path: name } },
      ]);
      expect(resolveBareName(name, known), name).toBeNull();
      expect(resolveBareName(name, []), name).toBeNull();
    }
    // A bare name the conversation's tools touched, or a root file, is a file.
    expect(resolveBareName('App.js', known)).toBe('/repo/web/src/App.js');
    expect(parseInline('`MarkdownView.tsx:12`')).toEqual([
      { kind: 'code', text: 'MarkdownView.tsx:12', file: { path: 'MarkdownView.tsx', line: 12 } },
    ]);
    expect(resolveBareName('package.json', [])).toBe('package.json');
    // A path with a directory is a file pill as it stands.
    expect(parseInline('`src/Node.js`')).toEqual([{ kind: 'file', path: 'src/Node.js' }]);
  });

});

describe('code block highlighting', () => {
  /** A tokenizer that records each chunk and counts lines into its state. */
  function recordingTokenizer() {
    const chunks: Array<{ code: string; state: unknown }> = [];
    const tokenize: ChunkTokenizer = (code, from) => {
      chunks.push({ code, state: from.state });
      const lines = code.split('\n').map((l) => [{ content: l, color: '#fff' }]);
      return { lines, state: ((from.state as number | undefined) ?? 0) + lines.length };
    };
    return { chunks, tokenize };
  }

  it('tokenizes only the lines a streaming block adds, from the grammar state before them', () => {
    const { chunks, tokenize } = recordingTokenizer();
    const nl = '\n';
    const a = extendHighlight(null, ['const a = `x', 'y`;'].join(nl), tokenize);
    const b = extendHighlight(a, ['const a = `x', 'y`;', 'const b = 2;'].join(nl), tokenize);
    const c = extendHighlight(b, ['const a = `x', 'y`;', 'const b = 2;', 'const c = 3;', 'd()'].join(nl), tokenize);
    expect(chunks).toEqual([
      { code: ['const a = `x', 'y`;'].join(nl), state: undefined },
      { code: 'const b = 2;', state: 2 },
      { code: ['const c = 3;', 'd()'].join(nl), state: 3 },
    ]);
    expect(c.lines.map((l) => l[0].content)).toEqual(['const a = `x', 'y`;', 'const b = 2;', 'const c = 3;', 'd()']);
    expect(c.lines[0]).toBe(a.lines[0]);

    // Same text: nothing to do. Text that doesn't continue the lines: tokenized afresh.
    expect(extendHighlight(c, c.text, tokenize)).toBe(c);
    const d = extendHighlight(c, 'other', tokenize);
    expect(chunks[chunks.length - 1]).toEqual({ code: 'other', state: undefined });
    expect(d.lines).toHaveLength(1);
    // A last line that grew (not a new line after it) is tokenized afresh too.
    extendHighlight(c, c.text + 'x', tokenize);
    expect(chunks[chunks.length - 1].state).toBeUndefined();
  });

  it('caps highlighting at 1,500 lines or 120,000 characters', () => {
    const nl = '\n';
    expect(exceedsHighlightCap('x')).toBe(false);
    expect(exceedsHighlightCap(Array(1500).fill('x').join(nl))).toBe(false);
    expect(exceedsHighlightCap(Array(1501).fill('x').join(nl))).toBe(true);
    expect(exceedsHighlightCap('x'.repeat(120_000))).toBe(false);
    expect(exceedsHighlightCap('x'.repeat(120_001))).toBe(true);
  });
});
