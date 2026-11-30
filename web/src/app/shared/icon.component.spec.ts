import { TestBed } from '@angular/core/testing';
import { describe, expect, it } from 'vitest';
import { AGENT_MARKS } from './agent-marks';
import { IconComponent } from './icon.component';

function render(name: string, size = 14): HTMLElement {
  const f = TestBed.createComponent(IconComponent);
  f.componentRef.setInput('name', name);
  f.componentRef.setInput('size', size);
  f.detectChanges();
  return f.nativeElement as HTMLElement;
}

describe('agent marks (SYR-TFG0Q)', () => {
  it('has a mark for every agent syre runs', () => {
    expect(Object.keys(AGENT_MARKS).sort()).toEqual(['agy', 'claude', 'codex', 'copilot', 'cursor', 'grok', 'muse']);
  });

  it('draws one-color and Claude marks inline, at the asked size', () => {
    for (const name of ['claude', 'grok', 'codex', 'copilot', 'cursor']) {
      const svg = render(name, 16).querySelector('svg')!;
      expect(svg, name).toBeTruthy();
      expect(svg.getAttribute('width')).toBe('16');
      expect(svg.querySelectorAll('path').length).toBeGreaterThan(0);
    }
    expect(render('claude').querySelector('path')!.getAttribute('fill')).toBe('#D97757');
    expect(render('copilot').querySelector('svg')!.getAttribute('viewBox')).toBe('0 0 16 16');
  });

  it('shows Antigravity and Muse as images (their filters/gradients stay isolated)', () => {
    for (const [name, src] of [['agy', 'agents/antigravity.svg'], ['muse', 'agents/muse.svg']]) {
      const el = render(name, 12);
      expect(el.querySelector('svg'), name).toBeNull();
      const img = el.querySelector('img')!;
      expect(img.getAttribute('src')).toBe(src);
      expect(img.getAttribute('alt')).toBe('');
    }
  });

  it("keeps Syre's own icons for everything else", () => {
    expect(render('shell').querySelector('svg path')!.getAttribute('stroke')).toBe('currentColor');
    expect(render('commander').querySelector('svg')).toBeTruthy();
  });
});
