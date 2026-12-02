import { Component, signal } from '@angular/core';
import { TestBed } from '@angular/core/testing';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { SyMotionReadyDirective } from './motion-ready.directive';

@Component({
  standalone: true,
  imports: [SyMotionReadyDirective],
  template: `<div syMotionReady [syMotionEnabled]="enabled()" [syMotionReset]="resetKey()" data-testid="host"></div>`,
})
class HostComponent {
  readonly enabled = signal(true);
  readonly resetKey = signal('a');
}

describe('SyMotionReadyDirective', () => {
  let frames: FrameRequestCallback[] = [];
  let nextId = 1;

  beforeEach(() => {
    frames = [];
    nextId = 1;
    vi.stubGlobal('requestAnimationFrame', (cb: FrameRequestCallback) => {
      frames.push(cb);
      return nextId++;
    });
    vi.stubGlobal('cancelAnimationFrame', vi.fn());
  });

  afterEach(() => {
    vi.unstubAllGlobals();
  });

  function flushFrame(): void {
    const batch = frames.splice(0, frames.length);
    for (const cb of batch) cb(performance.now());
  }

  it('suppresses motion on initial mount and enables after two animation frames', () => {
    const fixture = TestBed.createComponent(HostComponent);
    fixture.detectChanges();
    const host: HTMLElement = fixture.nativeElement.querySelector('[data-testid="host"]');

    expect(host.classList.contains('sy-motion-ready')).toBe(false);

    flushFrame();
    expect(host.classList.contains('sy-motion-ready')).toBe(false);

    flushFrame();
    expect(host.classList.contains('sy-motion-ready')).toBe(true);
  });

  it('removes sy-motion-ready immediately when disabled', () => {
    const fixture = TestBed.createComponent(HostComponent);
    fixture.detectChanges();
    flushFrame();
    flushFrame();
    const host: HTMLElement = fixture.nativeElement.querySelector('[data-testid="host"]');
    expect(host.classList.contains('sy-motion-ready')).toBe(true);

    fixture.componentInstance.enabled.set(false);
    fixture.detectChanges();
    expect(host.classList.contains('sy-motion-ready')).toBe(false);
  });

  it('temporarily suppresses motion when reset key changes', () => {
    const fixture = TestBed.createComponent(HostComponent);
    fixture.detectChanges();
    flushFrame();
    flushFrame();
    const host: HTMLElement = fixture.nativeElement.querySelector('[data-testid="host"]');
    expect(host.classList.contains('sy-motion-ready')).toBe(true);

    fixture.componentInstance.resetKey.set('b');
    fixture.detectChanges();
    expect(host.classList.contains('sy-motion-ready')).toBe(false);

    flushFrame();
    flushFrame();
    expect(host.classList.contains('sy-motion-ready')).toBe(true);
  });
});
