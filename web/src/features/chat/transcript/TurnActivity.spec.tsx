import { fireEvent, render, screen } from '@solidjs/testing-library';
import { flush } from 'solid-js';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { AppContext, createAppContainer, type AppContainer } from '../../../core/app-context';
import type { TurnBlock } from '../../../core/state/chat-turns';
import { TurnActivity } from './TurnActivity';
import { TurnTraceDrawer } from './TurnTraceDrawer';

function sampleTurn(overrides: Partial<TurnBlock> = {}): TurnBlock {
  const startedAt = new Date(Date.now() - 10_000).toISOString();
  return {
    key: 'turn-1',
    turnId: 't-1',
    work: [
      {
        type: 'tool',
        key: 'tool-1',
        turnId: 't-1',
        at: startedAt,
        call: {
          id: 'tc-1',
          name: 'Bash',
          kind: 'execute',
          title: 'Run tests',
          status: 'running',
        },
      },
    ],
    after: [],
    toolCount: 1,
    foldable: 1,
    foldByDefault: false,
    done: false,
    answerStarted: false,
    startedAt,
    endedAt: '',
    ...overrides,
  };
}

describe('TurnActivity & TurnTraceDrawer disclosure controls', () => {
  let app: AppContainer;

  beforeEach(() => {
    localStorage.clear();
    app = createAppContainer({ hostWindow: null });
  });

  afterEach(() => {
    vi.restoreAllMocks();
    localStorage.clear();
  });

  it('collapses Live preview to Compact via upper-left chevron and toggles trace via upper-right list icon', () => {
    const onInspect = vi.fn();
    render(() => (
      <AppContext value={app}>
        <TurnActivity turn={sampleTurn()} active={true} expanded={false} onInspect={onInspect} />
      </AppContext>
    ));

    const previewBtn = screen.getByTestId('activity-mode-toggle');
    const traceBtn = screen.getByTestId('turn-work-toggle');

    expect(previewBtn.getAttribute('aria-expanded')).toBe('true');
    expect(traceBtn.getAttribute('aria-pressed')).toBe('false');
    expect(screen.getByTestId('activity-preview')).toBeTruthy();

    fireEvent.click(previewBtn);
    flush();

    expect(app.chatActivityPref.mode()).toBe('compact');
    expect(previewBtn.getAttribute('aria-expanded')).toBe('false');

    fireEvent.click(traceBtn);
    expect(onInspect).toHaveBeenCalledTimes(1);
  });

  it('expands Live preview and notifies host when clicked while deduplicated by open trace drawer', () => {
    const onExpandPreview = vi.fn();
    render(() => (
      <AppContext value={app}>
        <TurnActivity
          turn={sampleTurn()}
          active={true}
          expanded={true}
          deduplicatePreview={true}
          onExpandPreview={onExpandPreview}
        />
      </AppContext>
    ));

    const previewBtn = screen.getByTestId('activity-mode-toggle');
    const traceBtn = screen.getByTestId('turn-work-toggle');

    expect(previewBtn.getAttribute('aria-expanded')).toBe('false');
    expect(traceBtn.getAttribute('aria-pressed')).toBe('true');

    fireEvent.click(previewBtn);
    flush();

    expect(app.chatActivityPref.mode()).toBe('preview');
    expect(onExpandPreview).toHaveBeenCalledTimes(1);
  });

  it('omits preview chevron on settled turns while keeping summary and list toggle wired to work trace', () => {
    const onInspect = vi.fn();
    render(() => (
      <AppContext value={app}>
        <TurnActivity
          turn={sampleTurn({ done: true, answerStarted: true })}
          active={false}
          expanded={false}
          onInspect={onInspect}
        />
      </AppContext>
    ));

    expect(screen.queryByTestId('activity-mode-toggle')).toBeNull();
    fireEvent.click(screen.getByTestId('turn-work-summary'));
    fireEvent.click(screen.getByTestId('turn-work-toggle'));
    expect(onInspect).toHaveBeenCalledTimes(2);
  });

  it('does not render Preview/Compact buttons in TurnTraceDrawer header', () => {
    render(() => (
      <AppContext value={app}>
        <TurnTraceDrawer turn={sampleTurn()} active={true} />
      </AppContext>
    ));

    expect(screen.queryByTestId('trace-drawer-mode-group')).toBeNull();
    expect(screen.queryByTestId('trace-mode-preview')).toBeNull();
    expect(screen.queryByTestId('trace-mode-compact')).toBeNull();
  });
});
