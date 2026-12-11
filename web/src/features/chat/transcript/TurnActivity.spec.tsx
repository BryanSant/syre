import { fireEvent, render, screen, within } from '@solidjs/testing-library';
import { createSignal, flush } from 'solid-js';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { AppContext, createAppContainer, type AppContainer } from '../../../core/app-context';
import type { TranscriptItem } from '../../../core/state/chat-transcript';
import type { TurnBlock } from '../../../core/state/chat-turns';
import { TurnActivity } from './TurnActivity';
import { TurnTraceDrawer } from './TurnTraceDrawer';

const STARTED_AT = new Date(Date.now() - 10_000).toISOString();

function sampleTurn(overrides: Partial<TurnBlock> = {}): TurnBlock {
  return {
    key: 'turn-1',
    turnId: 't-1',
    notes: [],
    work: [
      {
        type: 'tool',
        key: 'tool-1',
        turnId: 't-1',
        at: STARTED_AT,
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
    startedAt: STARTED_AT,
    endedAt: '',
    ...overrides,
  };
}

function thought(key: string, text: string): TranscriptItem {
  return { type: 'thought', key, turnId: 't-1', at: STARTED_AT, text, streaming: false } as TranscriptItem;
}

describe('TurnActivity disclosure controls', () => {
  let app: AppContainer;

  beforeEach(() => {
    localStorage.clear();
    app = createAppContainer({ hostWindow: null });
  });

  afterEach(() => {
    vi.restoreAllMocks();
    localStorage.clear();
  });

  it('a live turn leads with a chevron that opens and shuts the preview it controls', () => {
    render(() => (
      <AppContext value={app}>
        <TurnActivity turn={sampleTurn()} active={true} expanded={false} />
      </AppContext>
    ));

    const toggle = screen.getByTestId('activity-mode-toggle');
    const chevron = within(toggle).getByTestId('disclosure-chevron');
    expect(toggle.tagName).toBe('BUTTON');
    expect(toggle.firstElementChild).toBe(chevron);
    expect(chevron).toHaveAttribute('aria-hidden', 'true');

    // Open: the region it names holds the preview, and the chevron points down.
    expect(toggle).toHaveAttribute('aria-expanded', 'true');
    expect(chevron).toHaveAttribute('data-open', 'true');
    const region = document.getElementById(toggle.getAttribute('aria-controls') ?? '');
    expect(region).not.toBeNull();
    expect(within(region!).getByTestId('activity-preview')).toBeTruthy();
    expect(within(region!).getAllByTestId('activity-preview-row')).toHaveLength(1);

    // Its name says what it toggles, with the step; the state is aria-expanded's alone.
    expect(toggle.getAttribute('aria-label')).toMatch(/^Live preview: /);
    expect(toggle.getAttribute('aria-label')).not.toMatch(/expand|collapse|show|hide/i);

    fireEvent.click(toggle);
    flush();
    expect(app.chatActivityPref.mode()).toBe('compact');
    expect(toggle).toHaveAttribute('aria-expanded', 'false');
    expect(chevron).not.toHaveAttribute('data-open');
    expect(screen.queryByTestId('activity-preview')).toBeNull();

    fireEvent.click(toggle);
    flush();
    expect(app.chatActivityPref.mode()).toBe('preview');
    expect(toggle).toHaveAttribute('aria-expanded', 'true');
    expect(screen.getByTestId('activity-preview')).toBeTruthy();
  });

  it('a poll that changes nothing keeps the chevron node and its state, so it does not turn again', () => {
    const [turn, setTurn] = createSignal(sampleTurn());
    render(() => (
      <AppContext value={app}>
        <TurnActivity turn={turn()} active={true} expanded={false} />
      </AppContext>
    ));
    const toggle = screen.getByTestId('activity-mode-toggle');
    const chevron = within(toggle).getByTestId('disclosure-chevron');

    setTurn(sampleTurn());
    flush();

    expect(screen.getByTestId('activity-mode-toggle')).toBe(toggle);
    expect(within(toggle).getByTestId('disclosure-chevron')).toBe(chevron);
    expect(chevron).toHaveAttribute('data-open', 'true');
  });

  it('the work-trace button keeps one name and reports the trace in aria-pressed', () => {
    const onInspect = vi.fn();
    const [expanded, setExpanded] = createSignal(false);
    render(() => (
      <AppContext value={app}>
        <TurnActivity turn={sampleTurn()} active={true} expanded={expanded()} onInspect={onInspect} />
      </AppContext>
    ));

    const trace = screen.getByRole('button', { name: 'Work trace' });
    expect(trace).toHaveAttribute('data-testid', 'turn-work-toggle');
    expect(trace).toHaveAttribute('aria-pressed', 'false');

    fireEvent.click(trace);
    expect(onInspect).toHaveBeenCalledTimes(1);

    setExpanded(true);
    flush();
    expect(screen.getByRole('button', { name: 'Work trace' })).toBe(trace);
    expect(trace).toHaveAttribute('aria-pressed', 'true');
  });

  it('with the trace drawer open, the chevron shows shut and opening it asks the host to close the drawer', () => {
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

    const toggle = screen.getByTestId('activity-mode-toggle');
    expect(toggle).toHaveAttribute('aria-expanded', 'false');
    expect(screen.queryByTestId('activity-preview')).toBeNull();
    expect(screen.getByTestId('turn-work-toggle')).toHaveAttribute('aria-pressed', 'true');

    fireEvent.click(toggle);
    flush();

    expect(app.chatActivityPref.mode()).toBe('preview');
    expect(onExpandPreview).toHaveBeenCalledTimes(1);
  });

  it('a settled turn has no chevron: its summary and list button both open the trace', () => {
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
    expect(screen.queryByTestId('disclosure-chevron')).toBeNull();
    const summary = screen.getByTestId('turn-work-summary');
    expect(summary).toHaveAttribute('aria-expanded', 'false');
    expect(summary.textContent).toMatch(/^Worked/);

    fireEvent.click(summary);
    fireEvent.click(screen.getByTestId('turn-work-toggle'));
    expect(onInspect).toHaveBeenCalledTimes(2);
  });
});

describe('TurnTraceDrawer', () => {
  let app: AppContainer;

  beforeEach(() => {
    localStorage.clear();
    app = createAppContainer({ hostWindow: null });
  });

  afterEach(() => {
    localStorage.clear();
  });

  it('has no Preview/Compact switch in its header', () => {
    render(() => (
      <AppContext value={app}>
        <TurnTraceDrawer turn={sampleTurn()} active={true} />
      </AppContext>
    ));

    expect(screen.queryByTestId('trace-drawer-mode-group')).toBeNull();
    expect(screen.queryByTestId('trace-mode-preview')).toBeNull();
    expect(screen.queryByTestId('trace-mode-compact')).toBeNull();
  });

  it("a thought opens and shuts behind the shared chevron", () => {
    const turn = sampleTurn({
      done: true,
      answerStarted: true,
      work: [thought('th-1', 'Consider the failing test first.')],
    });
    render(() => (
      <AppContext value={app}>
        <TurnTraceDrawer turn={turn} active={false} />
      </AppContext>
    ));

    const toggle = screen.getByRole('button', { name: 'Thought' });
    const chevron = within(toggle).getByTestId('disclosure-chevron');
    expect(toggle).toHaveAttribute('aria-expanded', 'false');
    expect(screen.queryByText('Consider the failing test first.')).toBeNull();

    fireEvent.click(toggle);
    flush();
    expect(toggle).toHaveAttribute('aria-expanded', 'true');
    expect(chevron).toHaveAttribute('data-open', 'true');
    expect(screen.getByText('Consider the failing test first.')).toBeTruthy();

    fireEvent.click(toggle);
    flush();
    expect(toggle).toHaveAttribute('aria-expanded', 'false');
    expect(screen.queryByText('Consider the failing test first.')).toBeNull();
  });
});
