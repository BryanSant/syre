import { Component, signal } from '@angular/core';
import { TestBed } from '@angular/core/testing';
import { provideRouter } from '@angular/router';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { ApiClientService } from '../core/services/api-client.service';
import { MIN_MAIN_WIDTH, ModeUiStore, PANEL_WIDTHS_KEY, PanelSide, fitSidePanels } from './mode-ui.store';
import { PanelMetricsService } from './panel-metrics.service';
import { PaneSashComponent } from './pane-sash.component';

@Component({
  standalone: true,
  imports: [PaneSashComponent],
  template: `
    <sy-pane-sash
      [side]="side()"
      label="Live work"
      [width]="width()"
      [minWidth]="minWidth()"
      [maxWidth]="maxWidth()"
      (resize)="resized.push($event); width.set($event)"
      (resizeEnd)="ended = ended + 1"
      (reset)="resets = resets + 1"
    />
  `,
})
class SashHostComponent {
  readonly side = signal<PanelSide>('left');
  readonly width = signal(320);
  readonly minWidth = signal(220);
  readonly maxWidth = signal(500);
  readonly resized: number[] = [];
  ended = 0;
  resets = 0;
}

function pointerEvent(type: string, opts: Partial<PointerEventInit> = {}): PointerEvent {
  // jsdom may not provide PointerEvent; fall back to MouseEvent with pointerId/pointerType.
  if (typeof PointerEvent !== 'undefined') {
    return new PointerEvent(type, { bubbles: true, cancelable: true, pointerId: 1, pointerType: 'mouse', button: 0, ...opts });
  }
  const ev = new MouseEvent(type, { bubbles: true, cancelable: true, button: 0, ...opts }) as PointerEvent;
  Object.defineProperty(ev, 'pointerId', { value: opts.pointerId ?? 1 });
  Object.defineProperty(ev, 'pointerType', { value: opts.pointerType ?? 'mouse' });
  return ev;
}

describe('fitSidePanels', () => {
  it('keeps preferred widths when container has room for main pane', () => {
    const res = fitSidePanels(
      1400,
      { preferred: 400, min: 220, max: 560 },
      { preferred: 380, min: 240, max: 560 },
      MIN_MAIN_WIDTH,
    );
    expect(res).toEqual({ left: 400, right: 380 });
  });

  it('clamps a single pane so main pane keeps MIN_MAIN_WIDTH', () => {
    const res = fitSidePanels(900, null, { preferred: 700, min: 300, max: 720 }, 360);
    expect(res).toEqual({ left: 0, right: 540 });
  });

  it('scales down excess above minWidth when both panes would crowd main pane', () => {
    // Container 1000, main needs 360 => 640 total for side panes.
    // minSum = 220 + 240 = 460 => extraBudget = 180.
    // Preferred 520 (extra 300) and 440 (extra 200) => 60/40 split of 180 => 108 and 72.
    const res = fitSidePanels(
      1000,
      { preferred: 520, min: 220, max: 560 },
      { preferred: 440, min: 240, max: 560 },
      360,
    );
    expect(res.left).toBe(328);
    expect(res.right).toBe(312);
    expect(res.left + res.right).toBe(640);
  });

  it('never drops below minWidth', () => {
    const res = fitSidePanels(
      700,
      { preferred: 320, min: 220, max: 560 },
      { preferred: 320, min: 240, max: 560 },
      360,
    );
    expect(res).toEqual({ left: 220, right: 240 });
  });
});

describe('ModeUiStore panel widths', () => {
  beforeEach(() => {
    localStorage.removeItem(PANEL_WIDTHS_KEY);
    TestBed.configureTestingModule({
      providers: [
        provideRouter([]),
        { provide: ApiClientService, useValue: { get: vi.fn(), post: vi.fn(), setUnauthorizedHandler: vi.fn() } },
      ],
    });
  });

  afterEach(() => {
    TestBed.resetTestingModule();
    localStorage.removeItem(PANEL_WIDTHS_KEY);
  });

  it('defaults to computed panel bounds, clamps updates, persists across runs, and resets', () => {
    const ui = TestBed.inject(ModeUiStore);
    const metrics = TestBed.inject(PanelMetricsService);
    const liveW = metrics.liveWorkWidth();
    const needsYouMin = metrics.needsYouMinWidth();
    const needsYouDefault = Math.max(320, needsYouMin);

    expect(ui.panelWidth('command', 'left')).toBe(liveW);
    expect(ui.panelWidth('command', 'right')).toBe(needsYouDefault);
    expect(ui.panelWidth('work', 'right')).toBe(400);

    // Fixed-width Live work panel ignores resize attempts.
    ui.setPanelWidth('command', 'left', 480);
    expect(ui.panelWidth('command', 'left')).toBe(liveW);
    expect(localStorage.getItem(PANEL_WIDTHS_KEY)).toBeNull();

    // Drag updates in memory without writing until persistPanelWidths().
    ui.setPanelWidth('command', 'right', 420, false);
    expect(ui.panelWidth('command', 'right')).toBe(420);
    expect(localStorage.getItem(PANEL_WIDTHS_KEY)).toBeNull();

    ui.persistPanelWidths();
    expect(JSON.parse(localStorage.getItem(PANEL_WIDTHS_KEY)!)).toEqual({ 'command:right': 420 });

    // Clamps to computed min and max bounds.
    ui.setPanelWidth('command', 'right', 50);
    expect(ui.panelWidth('command', 'right')).toBe(needsYouMin);
    ui.setPanelWidth('work', 'right', 9999);
    expect(ui.panelWidth('work', 'right')).toBe(720);

    // Reloading a fresh store restores persisted resizable widths (clamped to live min) and ignores stale fixed-panel entries.
    localStorage.setItem(PANEL_WIDTHS_KEY, JSON.stringify({ 'command:left': 500, 'command:right': 240, 'work:right': 720 }));
    TestBed.resetTestingModule();
    TestBed.configureTestingModule({
      providers: [
        provideRouter([]),
        { provide: ApiClientService, useValue: { get: vi.fn(), post: vi.fn(), setUnauthorizedHandler: vi.fn() } },
      ],
    });
    const ui2 = TestBed.inject(ModeUiStore);
    expect(ui2.panelWidth('command', 'left')).toBe(liveW);
    expect(ui2.panelWidth('command', 'right')).toBe(needsYouMin);
    expect(ui2.panelWidth('work', 'right')).toBe(720);

    // Reset restores default and cleans storage.
    ui2.resetPanelWidth('command', 'right');
    ui2.resetPanelWidth('work', 'right');
    expect(ui2.panelWidth('command', 'right')).toBe(needsYouDefault);
    expect(localStorage.getItem(PANEL_WIDTHS_KEY)).toBeNull();
  });

  it('recomputes panel bounds when --sy-fs changes', () => {
    const ui = TestBed.inject(ModeUiStore);
    const metrics = TestBed.inject(PanelMetricsService);
    const baseLeft = ui.panelBounds('command', 'left')!.defaultWidth;
    const baseRightMin = ui.panelBounds('command', 'right')!.minWidth;

    document.documentElement.style.setProperty('--sy-fs', '1.4px');
    try {
      metrics.refresh();
      expect(ui.panelBounds('command', 'left')!.defaultWidth).toBeGreaterThan(baseLeft);
      expect(ui.panelBounds('command', 'right')!.minWidth).toBeGreaterThan(baseRightMin);
    } finally {
      document.documentElement.style.removeProperty('--sy-fs');
      metrics.refresh();
    }
  });
});

describe('PaneSashComponent', () => {
  afterEach(() => {
    document.body.classList.remove('sy-resizing-col');
    TestBed.resetTestingModule();
  });

  it('drags inward to widen a left pane, clamps to bounds, and clears resizing class on end', () => {
    const fixture = TestBed.createComponent(SashHostComponent);
    fixture.detectChanges();
    const host = fixture.componentInstance;
    const sash = fixture.nativeElement.querySelector('sy-pane-sash') as HTMLElement;

    expect(sash.getAttribute('role')).toBe('separator');
    expect(sash.getAttribute('aria-orientation')).toBe('vertical');
    expect(sash.getAttribute('aria-valuenow')).toBe('320');

    sash.dispatchEvent(pointerEvent('pointerdown', { clientX: 320 }));
    expect(document.body.classList.contains('sy-resizing-col')).toBe(true);

    sash.dispatchEvent(pointerEvent('pointermove', { clientX: 380 }));
    expect(host.width()).toBe(380);

    // Exceeding maxWidth clamps at 500.
    sash.dispatchEvent(pointerEvent('pointermove', { clientX: 900 }));
    expect(host.width()).toBe(500);

    // Going below minWidth clamps at 220.
    sash.dispatchEvent(pointerEvent('pointermove', { clientX: 10 }));
    expect(host.width()).toBe(220);

    sash.dispatchEvent(pointerEvent('pointerup', { clientX: 10 }));
    expect(document.body.classList.contains('sy-resizing-col')).toBe(false);
    expect(host.ended).toBe(1);
  });

  it('drags leftward (inward) to widen a right pane', () => {
    const fixture = TestBed.createComponent(SashHostComponent);
    fixture.componentInstance.side.set('right');
    fixture.detectChanges();
    const host = fixture.componentInstance;
    const sash = fixture.nativeElement.querySelector('sy-pane-sash') as HTMLElement;

    sash.dispatchEvent(pointerEvent('pointerdown', { clientX: 800 }));
    sash.dispatchEvent(pointerEvent('pointermove', { clientX: 740 }));
    expect(host.width()).toBe(380);

    sash.dispatchEvent(pointerEvent('pointerup', { clientX: 740 }));
    expect(host.ended).toBe(1);
  });

  it('resets on double-click and supports keyboard arrows and Home', () => {
    const fixture = TestBed.createComponent(SashHostComponent);
    fixture.detectChanges();
    const host = fixture.componentInstance;
    const sash = fixture.nativeElement.querySelector('sy-pane-sash') as HTMLElement;

    sash.dispatchEvent(new KeyboardEvent('keydown', { key: 'ArrowRight', bubbles: true }));
    expect(host.width()).toBe(336);
    expect(host.ended).toBe(1);
    fixture.detectChanges();

    sash.dispatchEvent(new KeyboardEvent('keydown', { key: 'ArrowLeft', shiftKey: true, bubbles: true }));
    expect(host.width()).toBe(288);
    expect(host.ended).toBe(2);

    sash.dispatchEvent(new KeyboardEvent('keydown', { key: 'Home', bubbles: true }));
    expect(host.resets).toBe(1);

    sash.dispatchEvent(new MouseEvent('dblclick', { bubbles: true }));
    expect(host.resets).toBe(2);
  });
});
