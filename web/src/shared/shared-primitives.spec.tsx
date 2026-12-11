import { fireEvent, render, screen, waitFor } from '@solidjs/testing-library';
import type { JSX } from '@solidjs/web';
import { createSignal, flush } from 'solid-js';
import { describe, expect, it, vi } from 'vitest';
import { AppContext, createAppContainer } from '../core/app-context';
import type { Worker } from '../core/models/syre.models';
import { ActivitySpinner, LoadAvatar } from './ActivitySpinner';
import { ChipTrigger } from './ChipTrigger';
import { DictateButton } from './DictateButton';
import { displayId } from './DisplayId';
import { PathChip } from './file-path/PathChip';
import { Icon } from './Icon';
import { IssueId } from './IssueId';
import { MarkdownView, fileTarget } from './MarkdownView';
import { ModalDialog } from './ModalDialog';
import { PeopleContext, PersonBadge } from './PersonBadge';
import { SegmentedRadio } from './SegmentedRadio';
import { Popover } from './Popover';
import { SessionTokenMeter } from './SessionTokenMeter';
import { ShareDial } from './ShareDial';
import { SpinnerLegend } from './SpinnerLegend';
import { Tooltip, setsDisplay } from './Tooltip';
import { UsageRing } from './UsageRing';

/** Renders ui inside an app container: MarkdownView takes its theme from the app's ThemeService. */
function renderInApp(ui: () => JSX.Element) {
  const app = createAppContainer({ hostWindow: null });
  const view = render(() => <AppContext value={app}>{ui()}</AppContext>);
  return {
    ...view,
    app,
    unmount: () => {
      view.unmount();
      app.dispose();
      localStorage.clear();
    },
  };
}

describe('Shared UI primitives (Solid 2.0)', () => {
  it('renders Icon for built-in SVGs, filled bookmark, agent marks, and fallback', () => {
    const { container, unmount } = render(() => (
      <div>
        <Icon name="search" size={16} />
        <Icon name="bookmark" filled={true} />
        <Icon name="claude" />
        <Icon name="agy-c" size={20} />
        <Icon name="unknown-icon" />
      </div>
    ));
    expect(container.querySelectorAll('svg').length).toBe(4);
    expect(container.querySelector('img[src="/agents/antigravity-c.svg"]')).not.toBeNull();
    expect(container.querySelector('img')?.getAttribute('draggable')).toBe('false');
    unmount();
  });

  it('scales os-linux 20% larger than os-darwin and os-windows at the same size', () => {
    const { container, unmount } = render(() => (
      <div>
        <Icon name="os-darwin" size={14} />
        <Icon name="os-windows" size={14} />
        <Icon name="os-linux" size={14} />
      </div>
    ));
    const icons = [...container.querySelectorAll<HTMLElement>('[data-testid="icon"]')];
    const svgs = [...container.querySelectorAll<SVGSVGElement>('svg')];
    expect(icons.map((el) => el.style.getPropertyValue('--sy-icon'))).toEqual(['14', '14', '16.8']);
    expect(svgs.map((el) => el.getAttribute('width'))).toEqual(['14', '14', '16.8']);
    expect(svgs.map((el) => el.getAttribute('height'))).toEqual(['14', '14', '16.8']);
    unmount();
  });

  it('renders ModalDialog with title and updates open state', async () => {
    const [open, setOpen] = createSignal(true);
    const { unmount } = render(() => (
      <ModalDialog open={open()} onOpenChange={setOpen} title="Test Modal" testId="test-modal">
        <p>Modal body</p>
      </ModalDialog>
    ));
    expect(screen.getByTestId('test-modal')).toHaveTextContent('Test Modal');
    expect(screen.getByTestId('test-modal')).toHaveTextContent('Modal body');
    setOpen(false);
    flush();
    await waitFor(() => expect(screen.queryByTestId('test-modal')).toBeNull());
    unmount();
  });

  it('renders Popover and toggles content on click', () => {
    const { unmount } = render(() => (
      <Popover
        label="Actions"
        role="menu"
        trigger="Open Menu"
        triggerTestId="pop-trig"
        panelTestId="pop-panel"
      >
        <button type="button" role="menuitem">
          Item 1
        </button>
      </Popover>
    ));
    expect(screen.queryByTestId('pop-panel')).toBeNull();
    fireEvent.click(screen.getByTestId('pop-trig'));
    flush();
    expect(screen.getByTestId('pop-panel')).toHaveTextContent('Item 1');
    unmount();
  });

  it('Popover opens from its trigger on ArrowDown, as a panel that is a sheet on phones', () => {
    const { unmount } = render(() => (
      <Popover label="Actions" role="menu" trigger="Open Menu" triggerTestId="pop-trig" panelTestId="pop-panel">
        <button type="button" role="menuitem">
          Item 1
        </button>
      </Popover>
    ));
    fireEvent.keyDown(screen.getByTestId('pop-trig'), { key: 'ArrowDown' });
    flush();
    const panel = screen.getByTestId('pop-panel');
    expect(panel).toHaveClass('sy-popover-panel');
    expect(panel).toHaveClass('sy-menu');
    expect(document.activeElement).toHaveTextContent('Item 1');
    unmount();
  });

  it('renders Tooltip cleanly around buttons without nested buttons', () => {
    const { container, unmount } = render(() => (
      <div>
        <Tooltip text="Save changes">
          <button type="button">Save</button>
        </Tooltip>
        <Tooltip text="">
          <button type="button">No tip</button>
        </Tooltip>
      </div>
    ));
    expect(container.querySelectorAll('button button').length).toBe(0);
    expect(screen.getByRole('button', { name: 'Save' })).toBeInTheDocument();
    expect(screen.getByRole('button', { name: 'No tip' })).toBeInTheDocument();
    unmount();
  });

  it('Tooltip keeps its control when the text toggles and describes the control itself', () => {
    const [text, setText] = createSignal('Queued: stop the turn to cancel');
    const { unmount } = render(() => (
      <div>
        <Tooltip text={text()}>
          <button type="button">New chat</button>
        </Tooltip>
        <Tooltip text="Close">
          <button type="button" aria-label="Close">
            x
          </button>
        </Tooltip>
      </div>
    ));
    flush();
    const button = screen.getByRole('button', { name: 'New chat' });
    expect(button).toHaveAccessibleDescription('Queued: stop the turn to cancel');
    // A tooltip that only repeats the label describes nothing.
    expect(screen.getByRole('button', { name: 'Close' })).not.toHaveAttribute('aria-describedby');

    setText('');
    flush();
    expect(screen.getByRole('button', { name: 'New chat' })).toBe(button);
    expect(button).not.toHaveAttribute('aria-describedby');
    setText('Back again');
    flush();
    expect(screen.getByRole('button', { name: 'New chat' })).toBe(button);
    expect(button).toHaveAccessibleDescription('Back again');
    unmount();
  });

  it('Tooltip keeps its inline-flex trigger unless the trigger class sets a display', () => {
    expect(setsDisplay('block min-w-0')).toBe(true);
    expect(setsDisplay('flex flex-1 items-center gap-2 min-w-0')).toBe(true);
    // Names that only start like a display utility set none.
    expect(setsDisplay('flex-1 min-w-0')).toBe(false);
    expect(setsDisplay('flex-col overflow-hidden')).toBe(false);
    expect(setsDisplay('sm:block')).toBe(false);
    expect(setsDisplay(undefined)).toBe(false);

    const { container, unmount } = render(() => (
      <div>
        <Tooltip text="Grows" triggerClass="flex-1 min-w-0">
          <span>a</span>
        </Tooltip>
        <Tooltip text="Block" triggerClass="block min-w-0">
          <span>b</span>
        </Tooltip>
      </div>
    ));
    const [grows, block] = [...container.querySelectorAll<HTMLElement>('div > span')];
    expect(grows).toHaveClass('inline-flex', 'items-center', 'flex-1');
    expect(block).toHaveClass('block');
    expect(block).not.toHaveClass('inline-flex');
    unmount();
  });

  it('renders ActivitySpinner, LoadAvatar, and SpinnerLegend', () => {
    const { unmount } = render(() => (
      <div>
        <ActivitySpinner
          state="working"
          machines={[{ name: 'mini-pc', load: 0.45, cause: 'cpu', os: 'darwin' }]}
          detail={{ shells: 2, shellsBusy: 1, subs: ['thinking', 'working'] }}
        />
        <LoadAvatar machine={{ name: 'desk', load: 0.8, os: 'linux' }} osMark={true} />
        <SpinnerLegend />
      </div>
    ));
    expect(screen.getByTestId('spinner-shells')).toHaveTextContent('❯2');
    expect(screen.getByTestId('spinner-orbit')).toBeInTheDocument();
    expect(screen.getByTestId('spinner-legend')).toHaveTextContent('what the spinners mean');
    unmount();
  });

  it('supports fallbackIcon and tooltip={false} on LoadAvatar with osMark', () => {
    const { container, unmount } = render(() => (
      <div>
        <LoadAvatar
          machine={{ name: 'bsd-box', load: 0.3, os: 'freebsd' }}
          size={30}
          shape="round"
          osMark={true}
          fallbackIcon="monitor"
          tooltip={false}
        />
      </div>
    ));
    const avatar = container.querySelector('.sy-load-avatar');
    expect(avatar).toBeInTheDocument();
    expect(avatar).toHaveStyle({ width: '30px', height: '30px', 'border-radius': '50%' });
    expect(avatar?.querySelector('.sy-ha-os svg')).toBeInTheDocument();
    expect(avatar?.textContent).toBe('');
    expect(avatar?.querySelector('[data-kb-tooltip-trigger]')).toBeNull();
    unmount();
  });

  it('renders UsageRing, SessionTokenMeter, and ShareDial', async () => {
    const worker: Worker = {
      id: 'w-1',
      name: 'desk',
      os: 'linux',
      arch: 'amd64',
      status: 'online',
      agents: [],
      share: {
        share_pct: 50,
        effective_share_pct: 50,
        boost_when_away: false,
        boost_active: false,
        away_share_pct: 100,
        away_after_s: 300,
      },
    } as unknown as Worker;

    const { app, unmount } = renderInApp(() => (
      <div>
        <UsageRing percent={75} tone="warning" />
        <SessionTokenMeter totals={{ input: 1200, output: 300 }} />
        <ShareDial worker={worker} />
      </div>
    ));
    const patchSpy = vi.spyOn(app.api, 'patchWorkerShare').mockResolvedValue({} as Awaited<ReturnType<typeof app.api.patchWorkerShare>>);

    expect(screen.getByTestId('session-token-meter')).toHaveTextContent('1.2k in · 300 out');

    fireEvent.click(screen.getByTestId('share-dial-trigger'));
    flush();
    expect(screen.getByTestId('share-dial-popover')).toBeInTheDocument();
    fireEvent.click(screen.getByTestId('share-preset-generous'));
    expect(patchSpy).toHaveBeenCalledWith('w-1', { share_pct: 75 });
    unmount();
  });

  it('renders DisplayId, IssueId, ChipTrigger, PersonBadge, DictateButton, and PathChip', () => {
    const people = () => ({ bsant: { display_name: 'Bryan Sant' } });
    const { unmount } = render(() => (
      <PeopleContext value={people}>
        <div>
          <span>{displayId('t81wcj')}</span>
          <IssueId issue={{ sid: 'i7qk3m', slug: 'auth-retry' }} />
          <ChipTrigger tone="amber" data-testid="chip-btn">
            Full Access
          </ChipTrigger>
          <PersonBadge login="bsant" />
          <DictateButton base="hello" onText={() => {}} />
          <PathChip
            path="/Users/bryan/src/syre/web-solid/src/shared/Icon.tsx"
            roots={{ home: '/Users/bryan', roots: [{ path: '/Users/bryan/src/syre', name: 'syre' }] }}
            chars={28}
          />
        </div>
      </PeopleContext>
    ));

    expect(screen.getByText('T81WCJ')).toBeInTheDocument();
    expect(screen.getByText('I7QK3M-auth-retry')).toBeInTheDocument();
    expect(screen.getByTestId('chip-btn')).toHaveClass('sy-chip', 'sy-chip-amber');
    expect(screen.getByTestId('person')).toHaveTextContent('Bryan Sant');
    expect(screen.getByTestId('path-text')).toHaveTextContent('Icon.tsx');
    unmount();
  });

  it('renders MarkdownView safely with zero innerHTML, file chips, tables, and copy code', () => {
    const onOpenFile = vi.fn();
    const md = [
      '# Hello',
      '',
      'Raw <script>alert(1)</script> text and [open](/repo/src/app.ts#L42).',
      '',
      '| Col A | Col B |',
      '| --- | ---: |',
      '| 1 | 2 |',
      '',
      '```ts',
      'const x = 1;',
      '```',
    ].join('\n');

    expect(fileTarget('/repo/src/app.ts#L42')).toEqual({ path: '/repo/src/app.ts', line: 42 });

    const { container, unmount } = renderInApp(() => (
      <MarkdownView content={md} onOpenFile={onOpenFile} />
    ));

    expect(container.querySelector('script')).toBeNull();
    expect(screen.getByTestId('md-table')).toBeInTheDocument();
    const fileBtn = screen.getByTestId('md-file');
    expect(fileBtn.tagName).toBe('BUTTON');
    fireEvent.click(fileBtn);
    expect(onOpenFile).toHaveBeenCalledWith('/repo/src/app.ts', 42);
    unmount();
  });

  it('highlights fenced code blocks with Shiki, colors diff lines, and resolves backtick file pills', async () => {
    const onOpenFile = vi.fn();
    const md = [
      'Edited `App.tsx:9` and mentioned `Unrelated.tsx` and `Node.js` plus `--flag`.',
      '',
      '```ts',
      'export const answer: number = 42;',
      '```',
      '',
      '```diff',
      '-const oldVal = 1;',
      '+const newVal = 2;',
      '```',
    ].join('\n');

    const { app, container, unmount } = renderInApp(() => (
      <MarkdownView
        content={md}
        knownPaths={['/repo/src/App.tsx']}
        onOpenFile={onOpenFile}
      />
    ));

    // Only the bare name a tool touched is a file pill; the others stay inline code.
    const chips = screen.getAllByTestId('md-file');
    expect(chips).toHaveLength(1);
    expect(chips[0].tagName).toBe('BUTTON');
    fireEvent.click(chips[0]);
    expect(onOpenFile).toHaveBeenCalledWith('/repo/src/App.tsx', 9);

    const codes = [...container.querySelectorAll('.md-inline-code')].map((el) => el.textContent);
    expect(codes).toEqual(['Unrelated.tsx', 'Node.js', '--flag']);
    expect(container.querySelector('.md-diff-add')).toHaveTextContent('+const newVal = 2;');
    expect(container.querySelector('.md-diff-del')).toHaveTextContent('-const oldVal = 1;');

    await waitFor(() => {
      const coloredTokens = container.querySelectorAll('[data-lang="typescript"] span[style*="color"]');
      expect(coloredTokens.length).toBeGreaterThan(0);
    });

    // The block follows the app's theme: switching it re-highlights with the light palette.
    const colors = () =>
      [...container.querySelectorAll<HTMLElement>('[data-lang="typescript"] span[style*="color"]')]
        .map((el) => el.style.color)
        .join(',');
    const darkColors = colors();
    app.theme.setPreference('light');
    flush();
    await waitFor(() => {
      expect(colors()).not.toBe('');
      expect(colors()).not.toBe(darkColors);
    });
    unmount();
  });

  it('highlights a streaming code block line by line and leaves an oversized block plain', async () => {
    const fence = (lines: string[]) => ['```ts', ...lines].join('\n');
    const [content, setContent] = createSignal(fence(['const a = 1;', 'const b']));
    const big = ['```ts', ...Array.from({ length: 1600 }, (_, i) => `const v${i} = ${i};`), '```'].join('\n');
    const { container, unmount } = renderInApp(() => (
      <>
        <MarkdownView content={content()} streaming />
        <MarkdownView content={big} />
      </>
    ));
    const [streamed, oversized] = [...container.querySelectorAll('[data-testid="md-code-block"]')];
    const lineColored = (i: number) =>
      streamed.querySelectorAll('.md-code-line')[i]?.querySelector('span[style*="color"]') != null;

    // The completed line is highlighted; the line still arriving stays plain.
    await waitFor(() => expect(lineColored(0)).toBe(true));
    expect(lineColored(1)).toBe(false);

    setContent(fence(['const a = 1;', 'const b = 2;', 'const c']));
    flush();
    await waitFor(() => expect(lineColored(1)).toBe(true));
    expect(lineColored(2)).toBe(false);

    // Past the cap: one plain text run, never tokenized.
    await new Promise((r) => setTimeout(r, 50));
    expect(oversized.querySelectorAll('.md-code-line')).toHaveLength(1);
    expect(oversized.querySelector('span[style*="color"]')).toBeNull();
    expect(oversized.textContent).toContain('const v1599 = 1599;');
    unmount();
  });

  it('SegmentedRadio is a radio group with a roving tab stop and arrow keys that choose', () => {
    const [value, setValue] = createSignal<'a' | 'b' | 'c'>('b');
    const { unmount } = render(() => (
      <>
        <span id="seg-label">Pick</span>
        <SegmentedRadio
          options={[
            { value: 'a', label: 'A' },
            { value: 'b', label: 'B' },
            { value: 'c', label: 'C' },
          ]}
          value={value()}
          onChange={setValue}
          labelledBy="seg-label"
        />
      </>
    ));
    const group = screen.getByRole('radiogroup', { name: 'Pick' });
    const radios = screen.getAllByRole('radio');
    const tabStops = () => radios.map((r) => r.getAttribute('tabindex'));
    const checked = () => radios.find((r) => r.getAttribute('aria-checked') === 'true')?.textContent;
    expect(tabStops()).toEqual(['-1', '0', '-1']);
    expect(radios[1]).toHaveAttribute('aria-checked', 'true');

    radios[1].focus();
    fireEvent.keyDown(radios[1], { key: 'ArrowRight' });
    flush();
    expect(checked()).toBe('C');
    expect(document.activeElement).toBe(radios[2]);
    expect(tabStops()).toEqual(['-1', '-1', '0']);

    fireEvent.keyDown(radios[2], { key: 'ArrowDown' });
    flush();
    expect(checked()).toBe('A');
    expect(document.activeElement).toBe(radios[0]);

    fireEvent.keyDown(radios[0], { key: 'ArrowLeft' });
    flush();
    expect(checked()).toBe('C');
    fireEvent.keyDown(radios[2], { key: 'Home' });
    flush();
    expect(checked()).toBe('A');
    fireEvent.keyDown(radios[0], { key: 'End' });
    flush();
    expect(checked()).toBe('C');

    fireEvent.keyDown(group, { key: 'x' });
    flush();
    expect(checked()).toBe('C');
    unmount();
  });
});
