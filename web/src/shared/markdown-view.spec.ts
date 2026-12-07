import {  describe, expect, it } from 'vitest';
import {  fileTarget, parseInline } from './MarkdownView';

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

});
