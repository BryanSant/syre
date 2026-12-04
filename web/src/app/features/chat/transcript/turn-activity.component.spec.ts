import { Component, signal } from '@angular/core';
import { TestBed } from '@angular/core/testing';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import {
  ACTIVITY_DISPLAY_STORAGE_KEY,
  ChatActivityPreferenceService,
} from '../../../core/services/chat-activity-preference.service';
import { applyEvents, emptyTranscript } from '../../../core/state/chat-transcript';
import { TurnBlock, groupTurns } from '../../../core/state/chat-turns';
import { FIXTURE_CHAT_ID, ev, resetSeq } from '../../../../testing/agent-chat.fixtures';
import { ELAPSED_SHOW_AFTER_S, LABEL_DWELL_MS, TurnActivityComponent } from './turn-activity.component';

function buildTurn(events: ReturnType<typeof ev>[]): TurnBlock {
  const items = applyEvents(emptyTranscript(FIXTURE_CHAT_ID), events).items;
  return groupTurns(items)[0];
}

@Component({
  standalone: true,
  imports: [TurnActivityComponent],
  template: `
    <sy-turn-activity
      [turn]="turn()"
      [active]="active()"
      [subtitle]="subtitle()"
      [isThinking]="isThinking()"
      [expanded]="expanded()"
      [deduplicatePreview]="deduplicate()"
      (inspect)="inspected.set(inspected() + 1)"
    />
  `,
})
class HostComponent {
  readonly turn = signal<TurnBlock>(
    buildTurn([
      ev('user_message', { turn_id: 't1', text: 'Check repo' }),
      ev('tool_call', {
        turn_id: 't1',
        tool_call: {
          id: 'c1',
          name: 'Read',
          kind: 'read',
          status: 'running',
          input: JSON.stringify({ file_path: '/repo/Makefile' }),
        },
      }),
    ]),
  );
  readonly active = signal(true);
  readonly subtitle = signal('');
  readonly isThinking = signal(false);
  readonly expanded = signal(false);
  readonly deduplicate = signal(false);
  readonly inspected = signal(0);
}

describe('TurnActivityComponent', () => {
  beforeEach(() => {
    resetSeq();
    localStorage.removeItem(ACTIVITY_DISPLAY_STORAGE_KEY);
    TestBed.resetTestingModule();
  });

  afterEach(() => {
    vi.useRealTimers();
    localStorage.removeItem(ACTIVITY_DISPLAY_STORAGE_KEY);
  });

  function setup() {
    const fixture = TestBed.createComponent(HostComponent);
    const host = fixture.componentInstance;
    const prefs = TestBed.inject(ChatActivityPreferenceService);
    fixture.detectChanges();
    const el = fixture.nativeElement as HTMLElement;
    return { fixture, host, prefs, el };
  }

  it('renders capped live preview in preview mode and collapses immediately when answer starts', () => {
    const { fixture, host, el } = setup();
    expect(el.querySelector('[data-testid="activity-active-label"]')?.textContent?.trim()).toBe('Reading Makefile');
    const shell = el.querySelector('[data-testid="activity-preview-shell"]')!;
    expect(shell.classList.contains('sy-activity-collapse-open')).toBe(true);
    expect(el.querySelectorAll('[data-testid="activity-preview-row"]')).toHaveLength(1);

    // Once answer tokens begin streaming (before turn_end), active flips false & answerStarted flips true:
    host.turn.set(
      buildTurn([
        ev('user_message', { turn_id: 't1', text: 'Check repo', at: '2026-01-01T00:00:00Z' }),
        ev('tool_call', {
          turn_id: 't1',
          tool_call: {
            id: 'c1',
            name: 'Read',
            kind: 'read',
            status: 'completed',
            input: JSON.stringify({ file_path: '/repo/Makefile' }),
          },
        }),
        ev('message_delta', { turn_id: 't1', message_id: 'm1', text: 'Here is what I found…', at: '2026-01-01T00:00:05Z' }),
      ]),
    );
    host.active.set(false);
    fixture.detectChanges();

    expect(shell.classList.contains('sy-activity-collapse-open')).toBe(false);
    expect(el.querySelector('[data-testid="activity-summary"]')?.textContent).toContain('Read 1 file');
  });

  it('renders only a constant 1-line bar in compact mode (and when deduplicated by open drawer)', () => {
    const { fixture, host, prefs, el } = setup();
    prefs.setMode('compact');
    fixture.detectChanges();
    expect(el.querySelector('[data-testid="activity-preview-shell"]')).toBeNull();
    expect(el.querySelector('[data-testid="activity-active-label"]')?.textContent?.trim()).toBe('Reading Makefile');

    // Back to preview, but drawer is open -> auto-deduplicated to compact
    prefs.setMode('preview');
    host.deduplicate.set(true);
    fixture.detectChanges();
    expect(el.querySelector('[data-testid="activity-preview-shell"]')).toBeNull();
  });

  it('throttles rapid active label swaps with a minimum dwell window', () => {
    vi.useFakeTimers();
    vi.setSystemTime(new Date('2026-01-01T00:00:00.000Z'));
    const { fixture, host, el } = setup();
    expect(el.querySelector('[data-testid="activity-active-label"]')?.textContent?.trim()).toBe('Reading Makefile');

    // Rapid second tool 50ms later should wait for dwell window instead of strobing immediately
    vi.advanceTimersByTime(50);
    host.turn.set(
      buildTurn([
        ev('user_message', { turn_id: 't1', text: 'Check repo' }),
        ev('tool_call', {
          turn_id: 't1',
          tool_call: { id: 'c1', name: 'Read', kind: 'read', status: 'completed', input: JSON.stringify({ file_path: '/repo/Makefile' }) },
        }),
        ev('tool_call', {
          turn_id: 't1',
          tool_call: { id: 'c2', name: 'Grep', kind: 'search', status: 'running', input: JSON.stringify({ pattern: 'Worked' }) },
        }),
      ]),
    );
    fixture.detectChanges();
    expect(el.querySelector('[data-testid="activity-active-label"]')?.textContent?.trim()).toBe('Reading Makefile');

    vi.advanceTimersByTime(LABEL_DWELL_MS);
    fixture.detectChanges();
    expect(el.querySelector('[data-testid="activity-active-label"]')?.textContent?.trim()).toBe('Searching “Worked”');
  });

  it('shows elapsed seconds only after reaching the threshold', () => {
    vi.useFakeTimers();
    const start = new Date('2026-01-01T00:00:00.000Z');
    vi.setSystemTime(start);
    const { fixture, host, el } = setup();
    host.turn.set(
      buildTurn([
        ev('user_message', { turn_id: 't1', text: 'Check repo', at: start.toISOString() }),
        ev('tool_call', {
          turn_id: 't1',
          tool_call: { id: 'c1', name: 'Bash', kind: 'execute', status: 'running', input: JSON.stringify({ command: 'npm test' }) },
        }),
      ]),
    );
    fixture.detectChanges();
    expect(el.querySelector('[data-testid="activity-elapsed"]')).toBeNull();

    vi.advanceTimersByTime((ELAPSED_SHOW_AFTER_S + 1) * 1000);
    fixture.detectChanges();
    expect(el.querySelector('[data-testid="activity-elapsed"]')?.textContent).toContain(`${ELAPSED_SHOW_AFTER_S + 1}s`);
  });

  it('emits inspect on header click and toggles mode in context', () => {
    const { fixture, host, prefs, el } = setup();
    (el.querySelector('[data-testid="turn-work-toggle"]') as HTMLButtonElement).click();
    expect(host.inspected()).toBe(1);

    const modeBtn = el.querySelector('[data-testid="activity-mode-toggle"]') as HTMLButtonElement;
    modeBtn.click();
    fixture.detectChanges();
    expect(prefs.mode()).toBe('compact');
  });
});
