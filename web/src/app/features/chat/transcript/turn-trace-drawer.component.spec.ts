import { Component, signal } from '@angular/core';
import { TestBed } from '@angular/core/testing';
import { afterEach, beforeEach, describe, expect, it } from 'vitest';
import {
  ACTIVITY_DISPLAY_STORAGE_KEY,
  ChatActivityPreferenceService,
  TRACE_PINNED_STORAGE_KEY,
} from '../../../core/services/chat-activity-preference.service';
import { applyEvents, emptyTranscript } from '../../../core/state/chat-transcript';
import { TurnBlock, groupTurns } from '../../../core/state/chat-turns';
import { FIXTURE_CHAT_ID, ev, resetSeq } from '../../../../testing/agent-chat.fixtures';
import { TurnTraceDrawerComponent } from './turn-trace-drawer.component';

function buildTurn(events: ReturnType<typeof ev>[]): TurnBlock {
  return groupTurns(applyEvents(emptyTranscript(FIXTURE_CHAT_ID), events).items)[0];
}

@Component({
  standalone: true,
  imports: [TurnTraceDrawerComponent],
  template: `
    <sy-turn-trace-drawer
      [turn]="turn()"
      [active]="active()"
      [overlay]="overlay()"
      (close)="closed.set(closed() + 1)"
    />
  `,
})
class DrawerHostComponent {
  readonly turn = signal<TurnBlock>(
    buildTurn([
      ev('user_message', { turn_id: 't1', text: 'Inspect files' }),
      ev('thought_delta', { turn_id: 't1', text: 'Checking package.json' }),
      ev('tool_call', {
        turn_id: 't1',
        tool_call: {
          id: 'c1',
          name: 'Read',
          kind: 'read',
          status: 'completed',
          input: JSON.stringify({ file_path: '/repo/package.json' }),
          output: '{"name":"syre-web"}',
        },
      }),
      ev('message', { turn_id: 't1', message_id: 'm1', text: 'Looks good.' }),
      ev('turn_end', { turn_id: 't1', stop_reason: 'end_turn' }),
    ]),
  );
  readonly active = signal(false);
  readonly overlay = signal(false);
  readonly closed = signal(0);
}

describe('TurnTraceDrawerComponent', () => {
  beforeEach(() => {
    resetSeq();
    localStorage.removeItem(ACTIVITY_DISPLAY_STORAGE_KEY);
    localStorage.removeItem(TRACE_PINNED_STORAGE_KEY);
    TestBed.resetTestingModule();
  });

  afterEach(() => {
    localStorage.removeItem(ACTIVITY_DISPLAY_STORAGE_KEY);
    localStorage.removeItem(TRACE_PINNED_STORAGE_KEY);
  });

  it('renders chronological work items, switches activity mode, toggles pin, and closes on click/Escape', () => {
    const fixture = TestBed.createComponent(DrawerHostComponent);
    const host = fixture.componentInstance;
    const prefs = TestBed.inject(ChatActivityPreferenceService);
    fixture.detectChanges();
    const el = fixture.nativeElement as HTMLElement;

    expect(el.querySelector('[data-testid="trace-drawer"]')).toBeTruthy();
    expect(el.querySelectorAll('sy-tool-call-card')).toHaveLength(1);
    expect(el.querySelector('[data-testid="trace-drawer-summary"]')?.textContent).toContain('Read 1 file');

    // Mode toggle inside drawer
    (el.querySelector('[data-testid="trace-mode-compact"]') as HTMLButtonElement).click();
    fixture.detectChanges();
    expect(prefs.mode()).toBe('compact');

    (el.querySelector('[data-testid="trace-mode-preview"]') as HTMLButtonElement).click();
    fixture.detectChanges();
    expect(prefs.mode()).toBe('preview');

    // Pin toggle (docked desktop mode)
    const pinBtn = el.querySelector('[data-testid="trace-drawer-pin"]') as HTMLButtonElement;
    expect(pinBtn.getAttribute('aria-pressed')).toBe('false');
    pinBtn.click();
    fixture.detectChanges();
    expect(prefs.tracePinned()).toBe(true);
    expect(pinBtn.getAttribute('aria-pressed')).toBe('true');

    // Close button & Escape
    (el.querySelector('[data-testid="trace-drawer-close"]') as HTMLButtonElement).click();
    expect(host.closed()).toBe(1);

    el.querySelector('sy-turn-trace-drawer')!.dispatchEvent(new KeyboardEvent('keydown', { key: 'Escape' }));
    expect(host.closed()).toBe(2);
  });

  it('hides Pin button in overlay (narrow viewport) mode', () => {
    const fixture = TestBed.createComponent(DrawerHostComponent);
    fixture.componentInstance.overlay.set(true);
    fixture.detectChanges();
    const el = fixture.nativeElement as HTMLElement;
    expect(el.querySelector('[data-testid="trace-drawer-pin"]')).toBeNull();
  });
});
