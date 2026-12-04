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
  it('has a monochrome default mark for every agent syre runs, plus -c colored variants', () => {
    expect(Object.keys(AGENT_MARKS).sort()).toEqual([
      'agy', 'agy-c', 'claude', 'claude-c', 'codex', 'copilot', 'grok', 'muse', 'muse-c',
    ]);
  });

  it('draws all default agent marks inline in monochrome, at the asked size', () => {
    for (const name of ['agy', 'claude', 'codex', 'copilot', 'grok', 'muse']) {
      const svg = render(name, 16).querySelector('svg')!;
      expect(svg, name).toBeTruthy();
      expect(svg.getAttribute('width')).toBe('16');
      const paths = Array.from(svg.querySelectorAll('path'));
      expect(paths.length, name).toBeGreaterThan(0);
      for (const p of paths) {
        expect(p.getAttribute('fill'), name).toBe('currentColor');
      }
    }
    expect(render('copilot').querySelector('svg')!.getAttribute('viewBox')).toBe('0 0 16 16');
  });

  it('keeps colored variants under a -c suffix', () => {
    expect(render('claude-c').querySelector('path')!.getAttribute('fill')).toBe('#D97757');
    for (const [name, src] of [['agy-c', 'agents/antigravity-c.svg'], ['muse-c', 'agents/muse-c.svg']]) {
      const el = render(name, 12);
      expect(el.querySelector('svg'), name).toBeNull();
      const img = el.querySelector('img')!;
      expect(img.getAttribute('src')).toBe(src);
      expect(img.getAttribute('alt')).toBe('');
    }
  });

  it("keeps Syre's own icons for everything else", () => {
    expect(render('shell').querySelector('svg path')!.getAttribute('stroke')).toBe('currentColor');
    expect(render('orchestrator').querySelector('svg')).toBeTruthy();
  });
});
