import { fireEvent, render, screen } from '@solidjs/testing-library';
import { createRoot, createSignal, flush } from 'solid-js';
import { afterEach, describe, expect, it } from 'vitest';
import type { ActivityNode } from '../../../core/models/activity.models';
import { SubagentTabStrip, subagentTabId } from './SubagentTabStrip';
import { createSubagentTabs, focusAfterClose, visibleTabIds } from './subagent-tabs';

const node = (id: string, title: string, state: ActivityNode['state'] = 'working'): ActivityNode => ({
  id,
  kind: 'subagent',
  title,
  state,
});

describe('sub-agent tabs', () => {
  it('shows the focused sub-agent even before its tab was opened, once', () => {
    expect(visibleTabIds(['a'], 'b')).toEqual(['a', 'b']);
    expect(visibleTabIds(['a', 'b'], 'b')).toEqual(['a', 'b']);
    expect(visibleTabIds(['a'], null)).toEqual(['a']);
  });

  it('closing the tab on show moves to the last tab left, else to Main', () => {
    expect(focusAfterClose(['a', 'b', 'c'], 'c', 'c')).toBe('b');
    expect(focusAfterClose(['a', 'b', 'c'], 'a', 'a')).toBe('c');
    expect(focusAfterClose(['a'], 'a', 'a')).toBeNull();
    // Closing another tab leaves the view alone.
    expect(focusAfterClose(['a', 'b'], 'a', 'b')).toBe('b');
    expect(focusAfterClose(['a', 'b'], 'a', null)).toBeNull();
  });

  it('opens a tab per focused sub-agent, per session, and keeps a finished one\'s title', () => {
    const [parent, setParent] = createSignal('chat-1');
    const [nodes, setNodes] = createSignal<ActivityNode[]>([node('a', 'Survey'), node('b', 'Docs')]);
    const [focused, setFocused] = createSignal<Record<string, string | null>>({});
    const focusedTo: (string | null)[] = [];
    const { tabs, dispose } = createRoot((dispose) => ({
      dispose,
      tabs: createSubagentTabs({
        parentId: parent,
        nodes,
        focusedId: () => focused()[parent()] ?? null,
        focus: (id) => {
          focusedTo.push(id);
          setFocused((m) => ({ ...m, 'chat-1': id }));
        },
      }),
    }));
    const shown = () => tabs.tabs().map((t) => `${t.id}:${t.job?.title ?? '-'}`);
    flush();
    expect(shown()).toEqual([]);

    setFocused({ 'chat-1': 'a' });
    flush();
    setFocused({ 'chat-1': 'b' });
    flush();
    expect(shown()).toEqual(['a:Survey', 'b:Docs']);
    expect(tabs.focusedJob()?.title).toBe('Docs');

    // A sub-agent that left the tree keeps the title it last had.
    setNodes([node('b', 'Docs')]);
    flush();
    expect(shown()).toEqual(['a:Survey', 'b:Docs']);

    // Another session has its own tabs; coming back restores these.
    setParent('chat-2');
    flush();
    expect(shown()).toEqual([]);
    setParent('chat-1');
    flush();
    expect(shown()).toEqual(['a:Survey', 'b:Docs']);

    // Closing the tab on show moves to the one before it, then to Main.
    tabs.close('b');
    flush();
    expect(focusedTo).toEqual(['a']);
    expect(shown()).toEqual(['a:Survey']);
    tabs.close('a');
    flush();
    expect(focusedTo).toEqual(['a', null]);
    expect(shown()).toEqual([]);
    dispose();
  });
});

describe('SubagentTabStrip', () => {
  afterEach(() => {
    document.body.replaceChildren();
  });

  function renderStrip(initial: string | null = 'b') {
    const [active, setActive] = createSignal<string | null>(initial);
    const [ids, setIds] = createSignal(['a', 'b']);
    const closed: string[] = [];
    const view = render(() => (
      <SubagentTabStrip
        tabs={ids().map((id) => ({ id, job: node(id, id === 'a' ? 'Survey' : 'Docs', id === 'a' ? 'done' : 'thinking') }))}
        activeId={active()}
        panelId="panel"
        onSelect={setActive}
        onClose={(id) => {
          closed.push(id);
          setIds((l) => l.filter((x) => x !== id));
          if (active() === id) setActive(null);
        }}
      />
    ));
    return { ...view, active, closed };
  }

  it('is a tab list of Main and the sub-agents, with the close buttons beside it', () => {
    const { unmount } = renderStrip();
    const list = screen.getByRole('tablist', { name: 'Session and sub-agent transcripts' });
    const tabs = screen.getAllByRole('tab');
    expect(tabs.map((t) => t.textContent)).toEqual(['Main', 'Survey(finished)', 'Docs(thinking)']);
    // The tablist owns only tabs (axe aria-required-children): Main by nesting, the rest by aria-owns.
    expect(list.querySelectorAll('button:not([role="tab"])')).toHaveLength(0);
    expect(list.getAttribute('aria-owns')).toBe(`${subagentTabId('panel', 'a')} ${subagentTabId('panel', 'b')}`);
    // Roving focus: only the selected tab is in the tab order, and every tab names its panel.
    expect(tabs.map((t) => t.getAttribute('tabindex'))).toEqual(['-1', '-1', '0']);
    expect(tabs.map((t) => t.getAttribute('aria-selected'))).toEqual(['false', 'false', 'true']);
    expect(tabs.every((t) => t.getAttribute('aria-controls') === 'panel')).toBe(true);
    for (const close of screen.getAllByRole('button', { name: /^Close / })) {
      expect(close.getAttribute('tabindex')).toBe('-1');
    }
    unmount();
  });

  it('moves and chooses with the arrow keys, Home and End', () => {
    const { active, unmount } = renderStrip();
    const docs = screen.getByRole('tab', { name: /Docs/ });
    docs.focus();
    fireEvent.keyDown(docs, { key: 'ArrowRight' });
    flush();
    expect(active()).toBeNull();
    expect(document.activeElement).toBe(screen.getByRole('tab', { name: 'Main' }));
    fireEvent.keyDown(document.activeElement!, { key: 'End' });
    flush();
    expect(active()).toBe('b');
    fireEvent.keyDown(document.activeElement!, { key: 'ArrowLeft' });
    flush();
    expect(active()).toBe('a');
    unmount();
  });

  it('closes the sub-agent tab in focus with Delete, never Main', async () => {
    const { active, closed, unmount } = renderStrip();
    const main = screen.getByRole('tab', { name: 'Main' });
    main.focus();
    fireEvent.keyDown(main, { key: 'Delete' });
    expect(closed).toEqual([]);

    const docs = screen.getByRole('tab', { name: /Docs/ });
    docs.focus();
    fireEvent.keyDown(docs, { key: 'Delete' });
    flush();
    await Promise.resolve();
    expect(closed).toEqual(['b']);
    expect(active()).toBeNull();
    expect(document.activeElement).toBe(screen.getByRole('tab', { name: 'Main' }));

    fireEvent.click(screen.getByRole('button', { name: 'Close Survey' }));
    flush();
    expect(closed).toEqual(['b', 'a']);
    expect(screen.queryByRole('tablist')).toBeNull();
    unmount();
  });
});
