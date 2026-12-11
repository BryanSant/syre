import { fireEvent, render, screen } from '@solidjs/testing-library';
import { flush } from 'solid-js';
import { describe, expect, it } from 'vitest';
import type { BoardPulse } from '../../../core/models/agent-chat.models';
import type { SyreNoteItem } from '../../../core/state/chat-transcript';
import { SyreNoteBlock } from './SyreNoteBlock';
import { pulseHeadline, pulseTone, syreNoteHeadline } from './pulse-summary';

function samplePulse(overrides: Partial<BoardPulse> = {}): BoardPulse {
  return {
    autopilot_state: 'off',
    time: '18:48',
    fleet_up: 10,
    fleet_total: 10,
    ready: 0,
    dispatchable: 0,
    running: 0,
    awaiting_decision: 0,
    review: 0,
    triggers: [
      { kind: 'exec_finished', summary: 'x-1 on bocabox-1 → canceled after 45s' },
      { kind: 'exec_finished', summary: 'x-2 on bocabox-2 → timed_out after 2s' },
    ],
    ...overrides,
  };
}

describe('SyreNoteBlock', () => {
  it('renders a pulse collapsed by default and expands structured fields on click', () => {
    const note: SyreNoteItem = {
      type: 'syre_note',
      key: 'syre:1',
      turnId: 't-pulse',
      at: '2026-12-10T18:48:00Z',
      text: '[SYRE PULSE | autopilot off | 18:48]\nFleet: 10/10 up',
      pulse: samplePulse({
        fleet_notable: ['mini-mac throttled max=1 until 19:00'],
        ready: 4,
        dispatchable: 2,
        running: 1,
        review: 1,
      }),
    };

    render(() => <SyreNoteBlock note={note} />);

    const toggle = screen.getByTestId('chat-pulse-toggle');
    expect(toggle).toHaveAttribute('aria-expanded', 'false');
    expect(toggle.textContent).toContain('Pulse');
    expect(toggle.textContent).toContain('2 exec finished');
    expect(toggle.textContent).toContain('18:48');
    expect(screen.queryByTestId('chat-pulse-details')).toBeNull();

    fireEvent.click(toggle);
    flush();

    expect(toggle).toHaveAttribute('aria-expanded', 'true');
    const details = screen.getByTestId('chat-pulse-details');
    expect(details.textContent).toContain('Autopilot off');
    expect(details.textContent).toContain('10/10');
    expect(details.textContent).toContain('mini-mac throttled max=1 until 19:00');
    expect(details.textContent).toContain('4 ready (2 dispatchable)');
    expect(details.textContent).toContain('x-1 on bocabox-1 → canceled after 45s');
    expect(details.textContent).toContain('x-2 on bocabox-2 → timed_out after 2s');
  });

  it('renders a plain Syre fleet note collapsed by default and reveals full text on click', () => {
    const note: SyreNoteItem = {
      type: 'syre_note',
      key: 'syre:2',
      turnId: 't-note',
      at: '2026-12-10T18:50:00Z',
      text: '[Syre] Since your last turn:\n- 18:50 User paused bocabox-1\n- 18:51 User held deploy',
    };

    render(() => <SyreNoteBlock note={note} />);

    const toggle = screen.getByTestId('chat-syre-note-toggle');
    expect(toggle).toHaveAttribute('aria-expanded', 'false');
    expect(toggle.textContent).toContain('Syre');
    expect(toggle.textContent).toContain('2 fleet updates');
    expect(screen.queryByTestId('chat-syre-note-details')).toBeNull();

    fireEvent.click(toggle);
    flush();

    expect(toggle).toHaveAttribute('aria-expanded', 'true');
    const details = screen.getByTestId('chat-syre-note-details');
    expect(details.textContent).toContain('User paused bocabox-1');
    expect(details.textContent).toContain('User held deploy');
  });

  it('computes concise headlines and warn tone for failure/decision triggers', () => {
    expect(pulseTone(samplePulse())).toBe('neutral');
    expect(
      pulseTone(samplePulse({ triggers: [{ kind: 'failed', issue_sid: 'SYR-F1', category: 'verify' }] })),
    ).toBe('warn');
    expect(
      pulseHeadline(samplePulse({ triggers: [{ kind: 'review', issue_sid: 'SYR-7QK3M' }] })),
    ).toBe('SYR-7QK3M → review');
    expect(
      pulseHeadline(
        samplePulse({
          triggers: [
            { kind: 'review', issue_sid: 'SYR-1' },
            { kind: 'failed', issue_sid: 'SYR-2', category: 'timeout' },
          ],
        }),
      ),
    ).toBe('SYR-1 → review (+1 more)');
    expect(syreNoteHeadline('[Syre] Syre is updating bocabox-1.')).toBe('Syre is updating bocabox-1.');
  });
});
