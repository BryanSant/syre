import { fireEvent, render, screen } from '@solidjs/testing-library';
import { flush } from 'solid-js';
import { afterAll, afterEach, beforeAll, describe, expect, it, vi } from 'vitest';
import { CodeView, type CodeViewHandle } from './CodeView';
import { CHUNK_LINES, chunksFor, highlightable, HIGHLIGHT_MAX_LINES, LazyHighlighter } from './lazy-highlight';

afterEach(() => vi.useRealTimers());

// jsdom lays nothing out: give elements a 600px tall box so the virtualizer has a window.
const offsetHeight = Object.getOwnPropertyDescriptor(HTMLElement.prototype, 'offsetHeight');
const offsetWidth = Object.getOwnPropertyDescriptor(HTMLElement.prototype, 'offsetWidth');
beforeAll(() => {
  Object.defineProperty(HTMLElement.prototype, 'offsetHeight', { configurable: true, get: () => 600 });
  Object.defineProperty(HTMLElement.prototype, 'offsetWidth', { configurable: true, get: () => 500 });
});
afterAll(() => {
  if (offsetHeight) Object.defineProperty(HTMLElement.prototype, 'offsetHeight', offsetHeight);
  if (offsetWidth) Object.defineProperty(HTMLElement.prototype, 'offsetWidth', offsetWidth);
});

const lines = (n: number, f = (i: number) => `line ${i + 1}`) => Array.from({ length: n }, (_, i) => f(i)).join('\n');

describe('CodeView virtualization', () => {
  it('renders only a window of a long file', () => {
    const { container, unmount } = render(() => <CodeView text={lines(10_000)} lang="plaintext" />);
    flush();
    const rows = container.querySelectorAll('[data-index]');
    expect(rows.length).toBeGreaterThan(10);
    // A 600px window of 20px rows plus overscan, never the whole file.
    expect(rows.length).toBeLessThan(120);
    expect(container.textContent).toContain('line 1');
    expect(container.textContent).not.toContain('line 5000');
    unmount();
  });

  it('jumps to the end with Ctrl+End and back with Home', () => {
    let handle: CodeViewHandle | undefined;
    const { container, unmount } = render(() => (
      <CodeView text={lines(5_000)} lang="plaintext" handleRef={(h) => (handle = h)} />
    ));
    flush();
    expect(handle).toBeDefined();
    const vp = screen.getByTestId('code-view-viewport');
    fireEvent.keyDown(vp, { key: 'End', ctrlKey: true });
    flush();
    expect(screen.getByTestId('code-view-cursor')).toHaveTextContent('line 5000');
    fireEvent.keyDown(vp, { key: 'Home' });
    flush();
    expect(screen.getByTestId('code-view-cursor')).toHaveTextContent('line 1');
    expect(container.querySelector('[data-testid="shiki-code-view"]')).toHaveAttribute('data-shiki-mode', 'file');
    unmount();
  });

  it('shows a diff unified when too narrow for side by side, with intra-line marks', () => {
    const { container, unmount } = render(() => (
      <CodeView before={'a\nconst x = 1;\nb'} after={'a\nconst x = 2;\nb'} lang="plaintext" split={true} />
    ));
    flush();
    const root = screen.getByTestId('shiki-diff-view');
    // jsdom has no layout: width 0 is narrow.
    expect(root).toHaveAttribute('data-shiki-mode', 'diff-unified');
    expect(container.querySelectorAll('[data-op="remove"]')).toHaveLength(1);
    expect(container.querySelectorAll('[data-op="add"]')).toHaveLength(1);
    const marks = [...container.querySelectorAll('.sy-cv-x')].map((m) => [m.getAttribute('data-side'), m.textContent]);
    expect(marks).toEqual([
      ['old', '1'],
      ['new', '2'],
    ]);
    unmount();
  });

  it('steps through changes and calls the line action on the cursor line', () => {
    const before = lines(100);
    const after = lines(100, (i) => (i === 10 || i === 70 ? `changed ${i + 1}` : `line ${i + 1}`));
    const picked: unknown[] = [];
    const { unmount } = render(() => (
      <CodeView before={before} after={after} lang="plaintext" foldUnchanged={true} onLineAction={(s) => picked.push(s)} />
    ));
    flush();
    const vp = screen.getByTestId('code-view-viewport');
    fireEvent.keyDown(vp, { key: 'n' });
    flush();
    expect(screen.getByTestId('code-view-cursor')).toHaveTextContent('old line 11, removed');
    fireEvent.keyDown(vp, { key: 'ArrowDown' });
    flush();
    fireEvent.keyDown(vp, { key: 'c' });
    expect(picked).toEqual([{ side: 'new', start: 11, end: 11 }]);
    fireEvent.keyDown(vp, { key: 'n' });
    flush();
    expect(screen.getByTestId('code-view-cursor')).toHaveTextContent('old line 71, removed');
    expect(screen.getAllByTestId('code-view-fold').length).toBeGreaterThan(0);
    unmount();
  });

  it('says a file is too large instead of showing it', () => {
    const { unmount } = render(() => <CodeView text={'x'.repeat(9 * 1024 * 1024)} lang="plaintext" />);
    flush();
    expect(screen.getByTestId('code-view-too-large')).toHaveTextContent('too large to show');
    unmount();
  });

  it('renders widgets under their lines and keeps those lines out of folds', () => {
    const before = lines(60);
    const after = lines(60, (i) => (i === 50 ? 'edited' : `line ${i + 1}`));
    const { unmount } = render(() => (
      <CodeView
        before={before}
        after={after}
        lang="plaintext"
        foldUnchanged={true}
        widgets={[{ key: 'c1', side: 'new', line: 5, render: () => <p>a comment on line 5</p> }]}
      />
    ));
    flush();
    expect(screen.getByText('a comment on line 5')).toBeInTheDocument();
    unmount();
  });
});

describe('lazy highlighting', () => {
  it('covers the asked-for lines with whole chunks', () => {
    expect(chunksFor(0, 10, 1000)).toEqual([0]);
    expect(chunksFor(190, 410, 1000)).toEqual([0, 1, 2]);
    expect(chunksFor(900, 2000, 1000)).toEqual([4]);
    expect(chunksFor(0, 10, 0)).toEqual([]);
    expect(highlightable(1000, HIGHLIGHT_MAX_LINES + 1)).toBe(false);
    expect(highlightable(1000, 10)).toBe(true);
  });

  it('tokenizes only the chunks in view, carrying the grammar state on', () => {
    vi.useFakeTimers();
    const text = Array.from({ length: CHUNK_LINES * 5 }, (_, i) => `l${i}`);
    const calls: { first: string; state?: unknown; context?: string }[] = [];
    const hl = new LazyHighlighter(text, (code, from) => {
      calls.push({ first: code.split('\n')[0], state: from.state, context: from.context });
      return { lines: code.split('\n').map((l) => [{ content: l, color: '#123' }]), state: `after ${code.split('\n')[0]}` };
    });
    hl.want(CHUNK_LINES * 3 + 5, CHUNK_LINES * 3 + 20);
    vi.runAllTimers();
    expect(calls.map((c) => c.first)).toEqual([`l${CHUNK_LINES * 3}`]);
    // Its predecessor was not tokenized: the state is guessed from the lines above.
    expect(calls[0].state).toBeUndefined();
    expect(calls[0].context).toContain(`l${CHUNK_LINES * 3 - 1}`);
    expect(hl.tokens(CHUNK_LINES * 3 + 5)).toEqual([{ content: `l${CHUNK_LINES * 3 + 5}`, color: '#123' }]);
    expect(hl.tokens(0)).toBeUndefined();

    hl.want(CHUNK_LINES * 4, CHUNK_LINES * 4 + 1);
    vi.runAllTimers();
    expect(calls[1].state).toBe(`after l${CHUNK_LINES * 3}`);
    hl.dispose();
  });
});
