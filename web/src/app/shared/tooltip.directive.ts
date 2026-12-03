import { DOCUMENT } from '@angular/common';
import { Directive, ElementRef, OnDestroy, effect, inject, input } from '@angular/core';

/** Delay before the first tooltip appears on hover. */
export const TOOLTIP_DELAY_MS = 450;
/** After a tooltip hides, others open instantly for this long (moving between controls). */
export const TOOLTIP_WARM_MS = 600;
/** Length of the fade-out (matches --sy-dur-exit in styles.css). */
export const TOOLTIP_LEAVE_MS = 120;
/** Space between the control and the pill; the chevron sits in it. */
const GAP = 10;

let nextId = 0;
/** Shared across instances: when the last tooltip closed (for the "instant" handoff). */
let lastHiddenAt = 0;
let anyOpen: TooltipDirective | null = null;
/** The pill that is fading out, finished at once when another one opens. */
let leaving: TooltipDirective | null = null;

/** Test hook: forget the warm state between specs. */
export function resetTooltipWarmState(): void {
  lastHiddenAt = 0;
  anyOpen = null;
  leaving = null;
}

/**
 * `syTooltip="Attach file"`: a light pill above the control, with a chevron pointing at it.
 *
 * - First hover waits {@link TOOLTIP_DELAY_MS}, then the pill fades in while flying a few
 *   pixels away from the control (opposite the chevron). Moving to another control while
 *   warm swaps it instantly, without the animation.
 * - Keyboard focus shows it too (no delay); Escape, blur and pointer leave fade it out
 *   toward the control.
 * - The pill is linked with aria-describedby (skipped when it repeats the aria-label).
 * - It flips below the control when there is no room above. When it is pushed sideways to
 *   stay on screen, the chevron still points at the control's centre. Under
 *   prefers-reduced-motion it only fades (styles.css).
 */
@Directive({
  selector: '[syTooltip]',
  standalone: true,
  host: {
    '(mouseenter)': 'onEnter()',
    '(mouseleave)': 'hide()',
    '(focusin)': 'onFocus()',
    '(focusout)': 'hide()',
    '(pointerdown)': 'hide()',
    '(keydown.escape)': 'hide()',
  },
})
export class TooltipDirective implements OnDestroy {
  readonly syTooltip = input<string | null | undefined>('');
  /** Optional bold header line rendered above the tooltip text. */
  readonly syTooltipTitle = input<string | null | undefined>('');
  /** Preferred side; flips when it would leave the viewport. */
  readonly syTooltipPlacement = input<'top' | 'bottom' | 'right'>('top');
  /** Wrap long single-line text across multiple lines instead of truncating at 280px. */
  readonly syTooltipWrap = input(false);
  /** Only open the tooltip when the host element's text overflows horizontally. */
  readonly syTooltipWhenTruncated = input(false);

  private readonly host = inject<ElementRef<HTMLElement>>(ElementRef);
  private readonly doc = inject(DOCUMENT);
  readonly id = `sy-tooltip-${++nextId}`;
  private tip: HTMLElement | null = null;
  private titleEl: HTMLElement | null = null;
  private text: HTMLElement | null = null;
  private timer: ReturnType<typeof setTimeout> | null = null;
  private leaveTimer: ReturnType<typeof setTimeout> | null = null;
  private shown = false;

  constructor() {
    effect(() => {
      const title = (this.syTooltipTitle() ?? '').trim();
      const text = (this.syTooltip() ?? '').trim();
      const wrap = this.syTooltipWrap();
      this.sync(title, text, wrap);
    });
  }

  private sync(title: string, text: string, wrap: boolean): void {
    const el = this.host.nativeElement;
    if (!title && !text) {
      this.removeTip();
      this.unlinkDescribedBy();
      return;
    }
    if (!this.tip) {
      this.tip = this.doc.createElement('div');
      this.tip.id = this.id;
      this.tip.className = 'sy-tooltip';
      this.tip.setAttribute('role', 'tooltip');
      this.tip.hidden = true;
      this.titleEl = this.doc.createElement('span');
      this.titleEl.className = 'sy-tooltip-title';
      this.titleEl.hidden = true;
      this.tip.appendChild(this.titleEl);
      // The pill draws the chevron (::after), so it can't clip; the inner span truncates.
      this.text = this.doc.createElement('span');
      this.text.className = 'sy-tooltip-text';
      this.tip.appendChild(this.text);
      this.doc.body.appendChild(this.tip);
    }
    this.titleEl!.textContent = title;
    this.titleEl!.hidden = !title;
    this.text!.textContent = text;
    this.text!.hidden = !text;
    const multiline = wrap || text.includes('\n') || (!!title && !!text);
    this.tip.classList.toggle('sy-tooltip-multiline', multiline);
    this.tip.classList.toggle('sy-tooltip-wrap', wrap);
    const combined = [title, text].filter(Boolean).join('\n');
    const label = (el.getAttribute('aria-label') ?? '').trim();
    if (label && label.toLowerCase() === combined.toLowerCase()) {
      this.unlinkDescribedBy();
    } else {
      this.linkDescribedBy();
    }
    if (this.shown) this.position();
  }

  private linkDescribedBy(): void {
    const el = this.host.nativeElement;
    const ids = (el.getAttribute('aria-describedby') ?? '').split(/\s+/).filter(Boolean);
    if (!ids.includes(this.id)) el.setAttribute('aria-describedby', [...ids, this.id].join(' '));
  }

  private unlinkDescribedBy(): void {
    const el = this.host.nativeElement;
    const ids = (el.getAttribute('aria-describedby') ?? '').split(/\s+/).filter((i) => i && i !== this.id);
    if (ids.length) el.setAttribute('aria-describedby', ids.join(' '));
    else el.removeAttribute('aria-describedby');
  }

  private isTruncated(): boolean {
    const el = this.host.nativeElement;
    return el.scrollWidth > el.clientWidth + 1;
  }

  onEnter(): void {
    if (!this.tip) return;
    if (this.syTooltipWhenTruncated() && !this.isTruncated()) return;
    const warm = anyOpen !== null || Date.now() - lastHiddenAt < TOOLTIP_WARM_MS;
    this.clearTimer();
    if (warm) {
      this.show(false);
    } else {
      this.timer = setTimeout(() => this.show(true), TOOLTIP_DELAY_MS);
    }
  }

  onFocus(): void {
    // Only keyboard focus (not a mouse click) shows the tooltip.
    const el = this.host.nativeElement;
    let keyboard = true;
    try {
      keyboard = el.matches(':focus-visible');
    } catch {
      keyboard = true; // engines without :focus-visible support
    }
    if (!keyboard || !this.tip) return;
    if (this.syTooltipWhenTruncated() && !this.isTruncated()) return;
    this.clearTimer();
    this.show(anyOpen === null);
  }

  private show(animate: boolean): void {
    if (!this.tip) return;
    if (anyOpen && anyOpen !== this) anyOpen.hide(true);
    if (leaving && leaving !== this) leaving.finishLeave();
    this.clearLeave();
    anyOpen = this;
    this.shown = true;
    this.tip.hidden = false;
    this.tip.classList.toggle('sy-tooltip-animate', animate);
    this.position();
  }

  /** Hides the pill: a quick fade, or at once for a handoff to another control. */
  hide(handoff = false): void {
    this.clearTimer();
    if (!this.shown || !this.tip) return;
    this.shown = false;
    if (anyOpen === this) anyOpen = null;
    if (handoff) {
      this.finishLeave();
      return;
    }
    lastHiddenAt = Date.now();
    this.tip.classList.remove('sy-tooltip-animate');
    this.tip.classList.add('sy-tooltip-leaving');
    leaving = this;
    this.leaveTimer = setTimeout(() => this.finishLeave(), TOOLTIP_LEAVE_MS);
  }

  private finishLeave(): void {
    this.clearLeave();
    if (this.tip && !this.shown) this.tip.hidden = true;
  }

  private clearLeave(): void {
    if (this.leaveTimer) {
      clearTimeout(this.leaveTimer);
      this.leaveTimer = null;
    }
    this.tip?.classList.remove('sy-tooltip-leaving');
    if (leaving === this) leaving = null;
  }

  /** True while the pill is visible (for tests). */
  get visible(): boolean {
    return this.shown;
  }

  private position(): void {
    if (!this.tip) return;
    const tip = this.tip;
    const r = this.host.nativeElement.getBoundingClientRect();
    const tipH = tip.offsetHeight || 24;
    const tipW = tip.offsetWidth || 0;
    const vh = this.doc.defaultView?.innerHeight ?? 800;
    const vw = this.doc.defaultView?.innerWidth ?? 1200;
    const placement = this.syTooltipPlacement();
    // How far the chevron may move from the pill's centre: it stays on the straight part
    // of the edge, clear of the rounded ends.
    const room = (len: number) => Math.max(0, len / 2 - Math.min(tipH / 2, 12) - 6);
    if (placement === 'right') {
      const anchor = r.top + r.height / 2;
      const cy = Math.min(Math.max(anchor, tipH / 2 + 6), vh - tipH / 2 - 6);
      const shift = Math.min(Math.max(anchor - cy, -room(tipH)), room(tipH));
      tip.dataset['side'] = 'right';
      tip.style.left = `${Math.min(r.right + GAP, vw - tipW - 6)}px`;
      tip.style.top = `${cy}px`;
      tip.style.setProperty('--sy-tip-arrow', `${shift}px`);
      return;
    }
    let below = placement === 'bottom';
    if (!below && r.top - GAP - tipH < 4) below = true;
    else if (below && r.bottom + GAP + tipH > vh - 4) below = false;
    const anchor = r.left + r.width / 2;
    const half = tipW / 2;
    const cx = Math.min(Math.max(anchor, half + 6), vw - half - 6);
    const shift = Math.min(Math.max(anchor - cx, -room(tipW)), room(tipW));
    tip.dataset['side'] = below ? 'bottom' : 'top';
    tip.style.left = `${cx}px`;
    tip.style.top = below ? `${r.bottom + GAP}px` : `${r.top - GAP - tipH}px`;
    tip.style.setProperty('--sy-tip-arrow', `${shift}px`);
  }

  private clearTimer(): void {
    if (this.timer) {
      clearTimeout(this.timer);
      this.timer = null;
    }
  }

  private removeTip(): void {
    this.hide(true);
    this.clearLeave();
    this.tip?.remove();
    this.tip = null;
    this.titleEl = null;
    this.text = null;
  }

  ngOnDestroy(): void {
    this.removeTip();
  }
}
