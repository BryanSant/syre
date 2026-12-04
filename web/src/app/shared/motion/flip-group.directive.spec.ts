import { Component, signal } from '@angular/core';
import { TestBed } from '@angular/core/testing';
import { describe, expect, it, vi } from 'vitest';
import { SyFlipGroupDirective } from './flip-group.directive';

@Component({
  standalone: true,
  imports: [SyFlipGroupDirective],
  template: `
    <div syFlipGroup [syFlipTrigger]="items()" [syFlipReset]="resetKey()">
      @for (id of items(); track id) {
        <div [attr.data-flip-id]="id" [attr.data-testid]="'item-' + id">{{ id }}</div>
      }
    </div>
  `,
})
class FlipHostComponent {
  readonly items = signal<string[]>(['a', 'b']);
  readonly resetKey = signal('lane-1');
}

describe('SyFlipGroupDirective', () => {
  it('glides moved items using Web Animations API after initial mount', () => {
    const fixture = TestBed.createComponent(FlipHostComponent);
    fixture.detectChanges();

    const elA = fixture.nativeElement.querySelector('[data-testid="item-a"]') as HTMLElement;
    const elB = fixture.nativeElement.querySelector('[data-testid="item-b"]') as HTMLElement;

    let topA = 0;
    let topB = 40;
    vi.spyOn(elA, 'getBoundingClientRect').mockImplementation(() => new DOMRect(0, topA, 100, 32));
    vi.spyOn(elB, 'getBoundingClientRect').mockImplementation(() => new DOMRect(0, topB, 100, 32));
    const animA = vi.fn((_kf: Keyframe[] | PropertyIndexedKeyframes | null, _opt?: number | KeyframeAnimationOptions) => ({ cancel: vi.fn(), onfinish: null }) as unknown as Animation);
    const animB = vi.fn((_kf: Keyframe[] | PropertyIndexedKeyframes | null, _opt?: number | KeyframeAnimationOptions) => ({ cancel: vi.fn(), onfinish: null }) as unknown as Animation);
    elA.animate = animA;
    elB.animate = animB;

    // Establish baseline rects after resetting (jsdom starts with 0x0 rects before spying).
    fixture.componentInstance.resetKey.set('baseline');
    fixture.componentInstance.items.set(['a', 'b']);
    fixture.detectChanges();
    expect(animA).not.toHaveBeenCalled();
    expect(animB).not.toHaveBeenCalled();

    // Swap positions and trigger update.
    topA = 40;
    topB = 0;
    fixture.componentInstance.items.set(['b', 'a']);
    fixture.detectChanges();

    expect(animA).toHaveBeenCalledTimes(1);
    expect(animA.mock.calls[0][0]).toEqual([
      { transform: 'translate3d(0px, -40px, 0)' },
      { transform: 'translate3d(0, 0, 0)' },
    ]);
    expect(animB).toHaveBeenCalledTimes(1);
    expect(animB.mock.calls[0][0]).toEqual([
      { transform: 'translate3d(0px, 40px, 0)' },
      { transform: 'translate3d(0, 0, 0)' },
    ]);
  });

  it('suppresses animation when resetKey changes', () => {
    const fixture = TestBed.createComponent(FlipHostComponent);
    fixture.detectChanges();

    const elA = fixture.nativeElement.querySelector('[data-testid="item-a"]') as HTMLElement;
    let topA = 0;
    vi.spyOn(elA, 'getBoundingClientRect').mockImplementation(() => new DOMRect(0, topA, 100, 32));
    const animA = vi.fn(() => ({ cancel: vi.fn(), onfinish: null }) as unknown as Animation);
    elA.animate = animA;

    fixture.componentInstance.resetKey.set('baseline');
    fixture.componentInstance.items.set(['a', 'b']);
    fixture.detectChanges();
    animA.mockClear();

    topA = 80;
    fixture.componentInstance.resetKey.set('lane-2');
    fixture.componentInstance.items.set(['b', 'a']);
    fixture.detectChanges();

    expect(animA).not.toHaveBeenCalled();
  });

  it('does not animate when the scroll container scrolls between trigger updates', () => {
    const fixture = TestBed.createComponent(FlipHostComponent);
    fixture.detectChanges();

    const host = fixture.nativeElement.querySelector('[syFlipGroup]') as HTMLElement;
    const elA = fixture.nativeElement.querySelector('[data-testid="item-a"]') as HTMLElement;
    const elB = fixture.nativeElement.querySelector('[data-testid="item-b"]') as HTMLElement;

    let scrollTop = 0;
    Object.defineProperty(host, 'scrollTop', { get: () => scrollTop, configurable: true });
    vi.spyOn(host, 'getBoundingClientRect').mockImplementation(() => new DOMRect(0, 100, 300, 400));
    vi.spyOn(elA, 'getBoundingClientRect').mockImplementation(() => new DOMRect(0, 100 - scrollTop, 300, 32));
    vi.spyOn(elB, 'getBoundingClientRect').mockImplementation(() => new DOMRect(0, 140 - scrollTop, 300, 32));
    const animA = vi.fn(() => ({ cancel: vi.fn(), onfinish: null }) as unknown as Animation);
    const animB = vi.fn(() => ({ cancel: vi.fn(), onfinish: null }) as unknown as Animation);
    elA.animate = animA;
    elB.animate = animB;

    fixture.componentInstance.resetKey.set('scroll-baseline');
    fixture.componentInstance.items.set(['a', 'b']);
    fixture.detectChanges();
    animA.mockClear();
    animB.mockClear();

    // Scroll down by 120px and re-emit items in the same order: content-relative positions did not change.
    scrollTop = 120;
    fixture.componentInstance.items.set(['a', 'b']);
    fixture.detectChanges();

    expect(animA).not.toHaveBeenCalled();
    expect(animB).not.toHaveBeenCalled();
  });
});
