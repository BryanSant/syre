import { Component, signal } from '@angular/core';
import { TestBed } from '@angular/core/testing';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { ChipTriggerComponent } from './chip-trigger.component';
import { PopoverComponent, PopoverPlacement, PopoverTriggerDirective } from './popover.component';
import {
  TOOLTIP_DELAY_MS,
  TOOLTIP_LEAVE_MS,
  TooltipDirective,
  resetTooltipWarmState,
} from './tooltip.directive';

@Component({
  standalone: true,
  imports: [TooltipDirective],
  template: `
    <button id="a" type="button" aria-label="Attach file" syTooltip="Attach file">+</button>
    <button id="b" type="button" aria-label="Approval mode" [syTooltip]="tip()" [syTooltipWrap]="wrap()">S</button>
  `,
})
class TooltipHost {
  readonly tip = signal('Full access');
  readonly wrap = signal(false);
}

@Component({
  standalone: true,
  imports: [PopoverComponent, PopoverTriggerDirective, ChipTriggerComponent],
  template: `
    <button id="outside" type="button">outside</button>
    <sy-popover label="Approval mode" [placement]="placement()" [(open)]="open">
      <button syChip syPopoverTrigger id="trigger">Mode</button>
      @for (m of modes; track m) {
        <button
          type="button"
          role="menuitemradio"
          class="sy-menu-item"
          [id]="'item-' + m"
          [attr.aria-checked]="m === current()"
          [attr.aria-disabled]="m === 'locked' ? 'true' : null"
          (click)="current.set(m)"
        >
          {{ m }}
        </button>
      }
    </sy-popover>
  `,
})
class PopoverHost {
  readonly open = signal(false);
  readonly placement = signal<PopoverPlacement>('top-start');
  readonly current = signal('accept');
  readonly modes = ['ask', 'accept', 'locked', 'full'];
}

function key(el: Element, k: string): KeyboardEvent {
  const ev = new KeyboardEvent('keydown', { key: k, bubbles: true, cancelable: true });
  el.dispatchEvent(ev);
  return ev;
}

describe('TooltipDirective', () => {
  beforeEach(() => {
    vi.useFakeTimers();
    resetTooltipWarmState();
  });
  afterEach(() => {
    vi.useRealTimers();
    TestBed.resetTestingModule();
    document.querySelectorAll('.sy-tooltip').forEach((n) => n.remove());
  });

  function setup() {
    const fixture = TestBed.createComponent(TooltipHost);
    document.body.appendChild(fixture.nativeElement);
    fixture.detectChanges();
    TestBed.tick();
    const a = fixture.nativeElement.querySelector('#a') as HTMLButtonElement;
    const b = fixture.nativeElement.querySelector('#b') as HTMLButtonElement;
    return { fixture, a, b };
  }

  function tipFor(el: HTMLElement): HTMLElement | null {
    const tips = Array.from(document.querySelectorAll<HTMLElement>('.sy-tooltip'));
    const described = el.getAttribute('aria-describedby');
    return described ? document.getElementById(described) : (tips.find((t) => !t.hidden) ?? null);
  }

  it('creates a role=tooltip pill and links aria-describedby unless it repeats the aria-label', () => {
    const { a, b } = setup();
    expect(a.getAttribute('aria-describedby')).toBeNull();
    const id = b.getAttribute('aria-describedby');
    expect(id).toBeTruthy();
    const tip = document.getElementById(id!)!;
    expect(tip.getAttribute('role')).toBe('tooltip');
    expect(tip.textContent).toBe('Full access');
    expect(tip.hidden).toBe(true);
    expect(a.title).toBe('');
  });

  it('waits on the first hover, then is instant when moving between controls', () => {
    const { a, b } = setup();
    a.dispatchEvent(new MouseEvent('mouseenter'));
    const tips = () => Array.from(document.querySelectorAll<HTMLElement>('.sy-tooltip'));
    expect(tips().every((t) => t.hidden)).toBe(true);
    vi.advanceTimersByTime(TOOLTIP_DELAY_MS + 1);
    const tipA = tips().find((t) => t.textContent === 'Attach file')!;
    expect(tipA.hidden).toBe(false);
    expect(tipA.classList.contains('sy-tooltip-animate')).toBe(true);

    // Leaving fades it out; the next control's pill cuts the fade short and skips the fly-in.
    a.dispatchEvent(new MouseEvent('mouseleave'));
    expect(tipA.classList.contains('sy-tooltip-leaving')).toBe(true);
    b.dispatchEvent(new MouseEvent('mouseenter'));
    expect(tipA.hidden).toBe(true);
    expect(tipA.classList.contains('sy-tooltip-leaving')).toBe(false);
    const tipB = tipFor(b)!;
    expect(tipB.hidden).toBe(false);
    expect(tipB.classList.contains('sy-tooltip-animate')).toBe(false);
  });

  it('fades out before it is hidden, and comes back if hovered again mid-fade', () => {
    const { b } = setup();
    b.dispatchEvent(new MouseEvent('mouseenter'));
    vi.advanceTimersByTime(TOOLTIP_DELAY_MS + 1);
    const tip = tipFor(b)!;
    b.dispatchEvent(new MouseEvent('mouseleave'));
    expect(tip.hidden).toBe(false);
    expect(tip.classList.contains('sy-tooltip-leaving')).toBe(true);
    b.dispatchEvent(new MouseEvent('mouseenter'));
    expect(tip.classList.contains('sy-tooltip-leaving')).toBe(false);
    vi.advanceTimersByTime(TOOLTIP_LEAVE_MS + 1);
    expect(tip.hidden).toBe(false);
    b.dispatchEvent(new MouseEvent('mouseleave'));
    vi.advanceTimersByTime(TOOLTIP_LEAVE_MS + 1);
    expect(tip.hidden).toBe(true);
  });

  it('hides on Escape and updates its text from the binding', () => {
    const { fixture, b } = setup();
    b.dispatchEvent(new MouseEvent('mouseenter'));
    vi.advanceTimersByTime(TOOLTIP_DELAY_MS + 1);
    expect(tipFor(b)!.hidden).toBe(false);
    key(b, 'Escape');
    vi.advanceTimersByTime(TOOLTIP_LEAVE_MS + 1);
    expect(tipFor(b)!.hidden).toBe(true);
    fixture.componentInstance.tip.set('Ask for approval');
    fixture.detectChanges();
    TestBed.tick();
    expect(tipFor(b)!.textContent).toBe('Ask for approval');
  });

  it('shows on keyboard focus without the hover delay', () => {
    const { b } = setup();
    b.focus();
    b.dispatchEvent(new FocusEvent('focusin', { bubbles: true }));
    expect(tipFor(b)!.hidden).toBe(false);
    b.dispatchEvent(new FocusEvent('focusout', { bubbles: true }));
    vi.advanceTimersByTime(TOOLTIP_LEAVE_MS + 1);
    expect(tipFor(b)!.hidden).toBe(true);
  });

  function rect(left: number, top: number, width = 20, height = 20): DOMRect {
    return { left, top, width, height, right: left + width, bottom: top + height, x: left, y: top } as DOMRect;
  }

  function sized(tip: HTMLElement, width: number, height = 24): void {
    Object.defineProperty(tip, 'offsetWidth', { configurable: true, value: width });
    Object.defineProperty(tip, 'offsetHeight', { configurable: true, value: height });
  }

  it('sits above with the chevron centred, and flips below when there is no room', () => {
    const { b } = setup();
    const tip = tipFor(b)!;
    sized(tip, 120);
    b.getBoundingClientRect = () => rect(400, 300);
    b.dispatchEvent(new MouseEvent('mouseenter'));
    vi.advanceTimersByTime(TOOLTIP_DELAY_MS + 1);
    expect(tip.dataset['side']).toBe('top');
    expect(tip.style.getPropertyValue('--sy-tip-arrow')).toBe('0px');
    expect(tip.style.top).toBe(`${300 - 10 - 24}px`);

    b.dispatchEvent(new MouseEvent('mouseleave'));
    b.getBoundingClientRect = () => rect(400, 5);
    b.dispatchEvent(new MouseEvent('mouseenter'));
    expect(tip.dataset['side']).toBe('bottom');
    expect(tip.style.top).toBe(`${25 + 10}px`);
  });

  it('keeps the chevron on the control when the pill is pushed in from the edge', () => {
    const { b } = setup();
    const tip = tipFor(b)!;
    sized(tip, 120);
    // Control centre at x=10: the pill is pushed right to x=66, the chevron moves left as
    // far as the straight edge allows (60 - 12 - 6 = 42px).
    b.getBoundingClientRect = () => rect(0, 300);
    b.dispatchEvent(new MouseEvent('mouseenter'));
    vi.advanceTimersByTime(TOOLTIP_DELAY_MS + 1);
    expect(tip.style.left).toBe('66px');
    expect(tip.style.getPropertyValue('--sy-tip-arrow')).toBe('-42px');

    b.dispatchEvent(new MouseEvent('mouseleave'));
    sized(tip, 300);
    b.getBoundingClientRect = () => rect(20, 300);
    b.dispatchEvent(new MouseEvent('mouseenter'));
    // Centre 30, pill at 156: the chevron reaches the control (-126px), within 150 - 18.
    expect(tip.style.getPropertyValue('--sy-tip-arrow')).toBe('-126px');
  });

  it('removes its pill when destroyed', () => {
    const { fixture } = setup();
    expect(document.querySelectorAll('.sy-tooltip').length).toBe(2);
    fixture.destroy();
    expect(document.querySelectorAll('.sy-tooltip').length).toBe(0);
  });

  it('applies multiline wrapping to a single paragraph when syTooltipWrap is true', () => {
    const { fixture, b } = setup();
    const tip = tipFor(b)!;
    expect(tip.classList.contains('sy-tooltip-multiline')).toBe(false);
    fixture.componentInstance.tip.set('A single long settlement paragraph with no embedded newlines.');
    fixture.componentInstance.wrap.set(true);
    fixture.detectChanges();
    expect(tip.classList.contains('sy-tooltip-multiline')).toBe(true);
  });

  it('wraps full single-line text when syTooltipWrap is true and gates on overflow when syTooltipWhenTruncated is true', () => {
    @Component({
      standalone: true,
      imports: [TooltipDirective],
      template: `<span id="line" [syTooltip]="line()" [syTooltipWrap]="true" [syTooltipWhenTruncated]="true">{{ line() }}</span>`,
    })
    class TruncatedHost {
      readonly line = signal('ls -la /Users/bsant/src/oss/syre/web/src/app/features/chat/transcript && echo done');
    }

    const fixture = TestBed.createComponent(TruncatedHost);
    document.body.appendChild(fixture.nativeElement);
    fixture.detectChanges();
    TestBed.tick();
    const span = fixture.nativeElement.querySelector('#line') as HTMLElement;
    const tip = tipFor(span)!;
    expect(tip.classList.contains('sy-tooltip-wrap')).toBe(true);
    expect(tip.textContent).toBe(fixture.componentInstance.line());

    // Not overflowing: hover should not open the tooltip.
    Object.defineProperty(span, 'clientWidth', { configurable: true, value: 300 });
    Object.defineProperty(span, 'scrollWidth', { configurable: true, value: 200 });
    span.dispatchEvent(new MouseEvent('mouseenter'));
    vi.advanceTimersByTime(TOOLTIP_DELAY_MS + 1);
    expect(tip.hidden).toBe(true);

    // Overflowing (truncated): hover opens the full-line wrapped tooltip.
    Object.defineProperty(span, 'scrollWidth', { configurable: true, value: 520 });
    span.dispatchEvent(new MouseEvent('mouseenter'));
    vi.advanceTimersByTime(TOOLTIP_DELAY_MS + 1);
    expect(tip.hidden).toBe(false);
    expect(tip.textContent).toBe(fixture.componentInstance.line());

    fixture.destroy();
  });
});

describe('PopoverComponent', () => {
  afterEach(() => TestBed.resetTestingModule());

  async function setup() {
    const fixture = TestBed.createComponent(PopoverHost);
    document.body.appendChild(fixture.nativeElement);
    fixture.detectChanges();
    await fixture.whenStable();
    const el = fixture.nativeElement as HTMLElement;
    const trigger = el.querySelector('#trigger') as HTMLButtonElement;
    const render = async () => {
      fixture.detectChanges();
      await fixture.whenStable();
    };
    return { fixture, el, trigger, render };
  }

  it('wires menu ARIA on the trigger and opens on click', async () => {
    const { el, trigger, render } = await setup();
    expect(trigger.getAttribute('aria-haspopup')).toBe('menu');
    expect(trigger.getAttribute('aria-expanded')).toBe('false');
    trigger.click();
    await render();
    const panel = el.querySelector('[role="menu"]') as HTMLElement;
    expect(panel).toBeTruthy();
    expect(panel.getAttribute('aria-label')).toBe('Approval mode');
    expect(trigger.getAttribute('aria-controls')).toBe(panel.id);
    expect(trigger.getAttribute('aria-expanded')).toBe('true');
    // Focus starts on the checked item.
    expect(document.activeElement?.id).toBe('item-accept');
  });

  it('slides up from the trigger when above it, and down when below it', async () => {
    const { fixture, el, trigger, render } = await setup();
    trigger.click();
    await render();
    let panel = el.querySelector('[role="menu"]') as HTMLElement;
    expect(panel.classList).toContain('sy-menu-up');
    expect(panel.style.transformOrigin).toBe('0px 100%');

    fixture.componentInstance.open.set(false);
    fixture.componentInstance.placement.set('bottom-end');
    await render();
    trigger.click();
    await render();
    panel = el.querySelector('[role="menu"]') as HTMLElement;
    expect(panel.classList).not.toContain('sy-menu-up');
    expect(panel.style.transformOrigin).toBe('100% 0px');
  });

  it('moves with arrows/Home/End, skipping disabled items, and wraps', async () => {
    const { el, trigger, render } = await setup();
    trigger.focus();
    key(trigger, 'ArrowDown');
    await render();
    const panel = el.querySelector('[role="menu"]') as HTMLElement;
    expect(document.activeElement?.id).toBe('item-accept');
    key(panel, 'ArrowDown');
    expect(document.activeElement?.id).toBe('item-full'); // 'locked' is aria-disabled
    key(panel, 'ArrowDown');
    expect(document.activeElement?.id).toBe('item-ask');
    key(panel, 'ArrowUp');
    expect(document.activeElement?.id).toBe('item-full');
    key(panel, 'Home');
    expect(document.activeElement?.id).toBe('item-ask');
    key(panel, 'End');
    expect(document.activeElement?.id).toBe('item-full');
  });

  it('selects with Enter (native click), closes and returns focus to the trigger', async () => {
    const { fixture, el, trigger, render } = await setup();
    trigger.click();
    await render();
    const full = el.querySelector('#item-full') as HTMLButtonElement;
    full.focus();
    full.click(); // what Enter does on a native button
    await Promise.resolve();
    await render();
    expect(fixture.componentInstance.current()).toBe('full');
    expect(el.querySelector('[role="menu"]')).toBeNull();
    expect(document.activeElement).toBe(trigger);
  });

  it('closes on Escape with focus return, and on an outside pointerdown', async () => {
    const { el, trigger, render } = await setup();
    trigger.click();
    await render();
    key(el.querySelector('[role="menu"]')!, 'Escape');
    await render();
    expect(el.querySelector('[role="menu"]')).toBeNull();
    expect(document.activeElement).toBe(trigger);

    trigger.click();
    await render();
    el.querySelector('#outside')!.dispatchEvent(new Event('pointerdown', { bubbles: true }));
    await render();
    expect(el.querySelector('[role="menu"]')).toBeNull();
    expect(trigger.getAttribute('aria-expanded')).toBe('false');
  });
});
