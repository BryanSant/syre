import { describe, expect, it } from 'vitest';
import { codeFileTarget, fileTarget, parseInline, resolveKnownPath } from './MarkdownView';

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

  it('resolves bare filenames against known conversation paths and root files', () => {
    const known = ['/repo/web/src/shared/MarkdownView.tsx', '/repo/internal/worker/chat/acp.go'];
    expect(resolveKnownPath('MarkdownView.tsx', true, known)).toEqual({
      path: '/repo/web/src/shared/MarkdownView.tsx',
      openable: true,
    });
    expect(resolveKnownPath('web/src/shared/MarkdownView.tsx', false, known)).toEqual({
      path: '/repo/web/src/shared/MarkdownView.tsx',
      openable: true,
    });
    expect(resolveKnownPath('Makefile', true, [])).toEqual({
      path: 'Makefile',
      openable: true,
    });
    expect(resolveKnownPath('Other.tsx', true, known)).toEqual({
      path: 'Other.tsx',
      openable: false,
    });
  });

});
