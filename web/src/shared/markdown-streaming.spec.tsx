import { render } from '@solidjs/testing-library';
import { createSignal, flush } from 'solid-js';
import { Lexer } from 'marked';
import { describe, expect, it, vi } from 'vitest';
import { AppContext, createAppContainer } from '../core/app-context';
import { MarkdownView, parseMarkdown, shareStructure, streamingMarkdownParser } from './MarkdownView';

function mount(initial: string) {
  const app = createAppContainer({ hostWindow: null });
  const [content, setContent] = createSignal(initial);
  const view = render(() => (
    <AppContext value={app}>
      <MarkdownView content={content()} />
    </AppContext>
  ));
  return {
    root: view.container,
    set: (s: string) => {
      setContent(s);
      flush();
    },
    unmount: () => {
      view.unmount();
      app.dispose();
      localStorage.clear();
    },
  };
}

/** Every node under root, in document order. */
function allNodes(root: Node): Node[] {
  const out: Node[] = [];
  const walker = document.createTreeWalker(root, NodeFilter.SHOW_ALL);
  for (let n = walker.nextNode(); n; n = walker.nextNode()) out.push(n);
  return out;
}

const HEAD = [
  'First paragraph with **bold**, `code` and a [link](https://example.com).',
  '',
  '- one with *em*',
  '- two',
  '  - nested',
  '',
  '```ts',
  'const a = 1;',
  '```',
  '',
  '| a | b |',
  '| - | - |',
  '| 1 | 2 |',
  '',
  '',
].join('\n');

describe('MarkdownView streaming reconcile', () => {
  it('keeps the DOM of every unchanged block while the last paragraph grows', () => {
    const v = mount(HEAD + 'Tail starts');
    const md = v.root.querySelector('.md-blocks')!;
    const first = md.querySelector('p')!;
    const strong = first.querySelector('strong')!;
    const link = first.querySelector('a')!;
    const items = [...md.querySelectorAll('li')];
    const code = md.querySelector('[data-testid="md-code-block"]')!;
    const table = md.querySelector('[data-testid="md-table"]')!;
    const before = allNodes(first);

    const created: Node[] = [];
    const mo = new MutationObserver((records) => {
      for (const r of records) created.push(...r.addedNodes);
    });
    mo.observe(md, { childList: true, subtree: true });

    let text = HEAD + 'Tail starts';
    for (const tok of [' here', ' and', ' keeps', ' going', ' with `x` too.']) {
      text += tok;
      v.set(text);
    }
    mo.disconnect();

    expect(md.querySelector('p')).toBe(first);
    expect(first.querySelector('strong')).toBe(strong);
    expect(first.querySelector('a')).toBe(link);
    expect(allNodes(first)).toEqual(before);
    expect([...md.querySelectorAll('li')]).toEqual(items);
    expect(md.querySelector('[data-testid="md-code-block"]')).toBe(code);
    expect(md.querySelector('[data-testid="md-table"]')).toBe(table);

    const tail = [...md.querySelectorAll('p')].at(-1)!;
    expect(tail.textContent).toBe('Tail starts here and keeps going with x too.');
    // Only nodes inside the tail paragraph (or the paragraph itself) were added.
    for (const n of created) expect(n === tail || tail.contains(n) || !n.isConnected).toBe(true);
    v.unmount();
  });

  it('replaces only the block that changed in the middle', () => {
    const v = mount('Alpha para.\n\nBeta para.\n\nGamma para.');
    const [a, b, c] = [...v.root.querySelectorAll('p')];
    const aText = a.firstChild;
    v.set('Alpha para.\n\nBeta **changed**.\n\nGamma para.');
    const [a2, b2, c2] = [...v.root.querySelectorAll('p')];
    expect(a2).toBe(a);
    expect(a2.firstChild).toBe(aText);
    expect(c2).toBe(c);
    expect(b2.textContent).toBe('Beta changed.');
    expect(b2.querySelector('strong')).not.toBeNull();
    // Same paragraph element, new inline content.
    expect(b2).toBe(b);
    v.unmount();
  });

  it('updates a growing list item without remounting the earlier items', () => {
    const v = mount('- first\n- second\n- [ ] third');
    const [li1, li2] = [...v.root.querySelectorAll('li')];
    v.set('- first\n- second\n- [x] third done');
    const lis = [...v.root.querySelectorAll('li')];
    expect(lis[0]).toBe(li1);
    expect(lis[1]).toBe(li2);
    expect(lis[2].textContent).toContain('third done');
    expect(lis[2].querySelector<HTMLInputElement>('input[type="checkbox"]')!.checked).toBe(true);
    v.set('- first\n- second\n- [x] third done\n- fourth');
    expect(v.root.querySelectorAll('li')).toHaveLength(4);
    expect(v.root.querySelectorAll('li')[0]).toBe(li1);
    v.unmount();
  });
});

describe('shareStructure', () => {
  it('returns the previous parse when nothing changed, and shares unchanged parts', () => {
    const a = parseMarkdown('One **two**.\n\nThree.');
    const same = shareStructure(a, parseMarkdown('One **two**.\n\nThree.'));
    expect(same).toBe(a);
    const b = shareStructure(a, parseMarkdown('One **two**.\n\nThree and more.'));
    expect(b).not.toBe(a);
    expect(b[0]).toBe(a[0]);
    expect(b[1]).not.toBe(a[1]);
  });
});

describe('streamingMarkdownParser', () => {
  const DOC = [
    HEAD,
    'A paragraph that grows',
    'and becomes a setext heading',
    '===',
    '',
    '1. first',
    '2. second',
    '',
    '3. loose third',
    '',
    '> quoted',
    'lazy continuation',
    '',
    '```go',
    'func main() {}',
    '',
    '```',
    '',
    'text | col',
    '--- | ---',
    'a | b',
    '',
    '    indented code',
    '',
    '<div>html</div>',
    '',
    'Done with **bold** and 😀 at the end.',
  ].join('\n');

  it('parses every prefix of a streamed message exactly as a full parse does', () => {
    const parse = streamingMarkdownParser();
    for (let n = 0; n <= DOC.length; n += 3) {
      const prefix = DOC.slice(0, n);
      expect(parse(prefix), `prefix ${n}`).toEqual(parseMarkdown(prefix));
    }
    expect(parse(DOC)).toEqual(parseMarkdown(DOC));
  });

  it('re-lexes only from the last block as text is appended', () => {
    const parse = streamingMarkdownParser();
    parse(HEAD + 'tail');
    const lex = vi.spyOn(Lexer, 'lex');
    parse(HEAD + 'tail grows');
    expect(lex).toHaveBeenCalledTimes(1);
    expect(lex.mock.calls[0][0]).toBe('tail grows');
    lex.mockRestore();
  });

  it('parses in full when the text changed before the cut, or has reference definitions', () => {
    const parse = streamingMarkdownParser();
    parse(HEAD + 'tail');
    const edited = HEAD.replace('First', 'Edited') + 'tail';
    expect(parse(edited)).toEqual(parseMarkdown(edited));
    const refs = 'See [x][r] here.\n\nmore\n\n[r]: https://example.com';
    expect(parse(refs)).toEqual(parseMarkdown(refs));
  });
});
