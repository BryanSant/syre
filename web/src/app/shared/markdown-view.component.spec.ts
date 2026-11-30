import { TestBed } from '@angular/core/testing';
import { afterEach, describe, expect, it } from 'vitest';
import { MarkdownViewComponent, MdInline, parseInline, parseMarkdown } from './markdown-view.component';

function flat(nodes: MdInline[]): MdInline[] {
  return nodes.flatMap((n) => ('children' in n ? [n, ...flat(n.children)] : [n]));
}

function plain(nodes: MdInline[]): string {
  return nodes.map((n) => ('children' in n ? plain(n.children) : n.kind === 'br' ? '\n' : n.text)).join('');
}

const HOSTILE = [
  '[click](javascript:alert(1))',
  '[click](JaVaScRiPt:alert(1))',
  '[click]( javascript:alert(1))',
  '[click](data:text/html;base64,PHNjcmlwdD5hbGVydCgxKTwvc2NyaXB0Pg==)',
  '[click](vbscript:msgbox(1))',
  '[click](//evil.example/x)',
  '[click](file:///etc/passwd)',
  '[x](https://ok.example)(javascript:alert(1))',
  '<a href="javascript:alert(1)">raw html</a>',
  '<img src=x onerror=alert(1)>',
  '[click](https://ok.example" onmouseover="alert(1))',
];

describe('markdown tokenizer', () => {
  afterEach(() => TestBed.resetTestingModule());

  it('only ever produces http(s) link hrefs', () => {
    for (const src of HOSTILE) {
      for (const tok of flat(parseInline(src))) {
        if (tok.kind === 'link') {
          expect(tok.href, src).toMatch(/^https?:\/\/[^\s"'<>]+$/);
        }
      }
    }
  });

  it('keeps javascript:/data: links as plain text', () => {
    const toks = parseInline('[click](javascript:alert(1))');
    expect(toks.every((t) => t.kind === 'text')).toBe(true);
    expect(plain(toks)).toBe('[click](javascript:alert(1))');
  });

  it('tokenizes ordinary inline markup', () => {
    expect(parseInline('a `b` **c** *d* ~~x~~ [e](https://x.example/p) &amp; \\*')).toEqual([
      { kind: 'text', text: 'a ' },
      { kind: 'code', text: 'b' },
      { kind: 'text', text: ' ' },
      { kind: 'strong', children: [{ kind: 'text', text: 'c' }] },
      { kind: 'text', text: ' ' },
      { kind: 'em', children: [{ kind: 'text', text: 'd' }] },
      { kind: 'text', text: ' ' },
      { kind: 'del', children: [{ kind: 'text', text: 'x' }] },
      { kind: 'text', text: ' ' },
      { kind: 'link', href: 'https://x.example/p', children: [{ kind: 'text', text: 'e' }] },
      { kind: 'text', text: ' & *' },
    ]);
  });

  it('parses block structure', () => {
    const kinds = parseMarkdown('# H\n\n1. one\n2. two\n\n---\n\npara\nline').map((b) => b.kind);
    expect(kinds).toEqual(['heading', 'list', 'hr', 'p']);
  });

  it('keeps nested lists, task items and blockquotes', () => {
    const [list, quote] = parseMarkdown('- [x] done\n- [ ] todo\n  - child\n\n> quoted **bold**');
    expect(list.kind).toBe('list');
    if (list.kind !== 'list') return;
    expect(list.items.map((i) => [i.task, i.checked])).toEqual([[true, true], [true, false]]);
    expect(list.items[1].blocks.map((b) => b.kind)).toEqual(['text', 'list']);
    expect(quote.kind).toBe('quote');
  });

  it('drops the leading space relayed text carries', () => {
    const [p] = parseMarkdown(' Clean merge; all tests pass.');
    expect(p.kind === 'p' && p.inlines).toEqual([{ kind: 'text', text: 'Clean merge; all tests pass.' }]);
  });

  it('renders a GFM table, as Claude wrote it, as a real table', () => {
    const src = [
      'Where every agent stands now:',
      '',
      ' | Agent | Background shells | Sub-agents |',
      '|---|---|---|',
      '| Claude | ✓ observed + managed, with output on expand | ✓ with steps on expand |',
      '| Cursor | ✓ observed (end read from its terminal file); managed via the routing fix | ✓ (running/done) |',
      '| Grok | process tree only (SYR-KN6ZV, Monday) | — |',
    ].join('\n');
    const blocks = parseMarkdown(src);
    expect(blocks.map((b) => b.kind)).toEqual(['p', 'table']);
    const table = blocks[1];
    if (table.kind !== 'table') return;
    expect(table.header.map(plain)).toEqual(['Agent', 'Background shells', 'Sub-agents']);
    expect(table.rows.map((r) => plain(r[0]))).toEqual(['Claude', 'Cursor', 'Grok']);
    expect(plain(table.rows[2][2])).toBe('—');

    const fixture = TestBed.createComponent(MarkdownViewComponent);
    fixture.componentRef.setInput('content', src + '\n\n|L|C|R|\n|:-|:-:|-:|\n|`a`|**b**|c|');
    fixture.detectChanges();
    const root = fixture.nativeElement as HTMLElement;
    const tables = root.querySelectorAll('table');
    expect(tables.length).toBe(2);
    expect(tables[0].querySelectorAll('thead th').length).toBe(3);
    expect(tables[0].querySelectorAll('tbody tr').length).toBe(3);
    expect(root.textContent).not.toContain('|---');
    const cells = tables[1].querySelectorAll('tbody td');
    expect(cells[0].querySelector('code')?.textContent).toBe('a');
    expect(cells[1].querySelector('strong')?.textContent).toBe('b');
    expect(cells[1].classList).toContain('text-center');
    expect(cells[2].classList).toContain('text-right');
  });

  it('renders hostile input with no javascript: hrefs and no injected elements', () => {
    const fixture = TestBed.createComponent(MarkdownViewComponent);
    fixture.componentRef.setInput(
      'content',
      HOSTILE.join('\n\n') + '\n\n- [ok](https://ok.example)',
    );
    fixture.detectChanges();
    const root = fixture.nativeElement as HTMLElement;
    const anchors = Array.from(root.querySelectorAll('a'));
    expect(anchors.length).toBeGreaterThan(0);
    for (const a of anchors) {
      expect(a.getAttribute('href') ?? '').toMatch(/^https?:\/\//);
      expect(a.getAttribute('rel')).toContain('noopener');
      expect(a.getAttributeNames().some((n) => n.startsWith('on'))).toBe(false);
    }
    expect(root.querySelector('img, script, iframe')).toBeNull();
    // Raw HTML in the source is shown as text, never parsed into attributes.
    expect(
      root.querySelector('[href^="javascript" i], [src], [onerror], [onmouseover]'),
    ).toBeNull();
    expect(root.textContent).toContain('<a href="javascript:alert(1)">raw html</a>');
  });
});
