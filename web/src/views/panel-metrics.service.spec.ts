import {  describe, expect, it } from 'vitest';
import { 
  ceilPanelPx,
  parsePx,
  resolveFsScale } from './panel-metrics.service';

describe('panel-metrics helpers', () => {
  it('parses valid px strings and rejects non-px values', () => {
    expect(parsePx('1px')).toBe(1);
    expect(parsePx('13.5px')).toBe(13.5);
    expect(parsePx('calc(16px / 13)')).toBeNull();
    expect(parsePx('')).toBeNull();
    expect(parsePx(null)).toBeNull();
  });

  it('resolves --sy-fs directly or via html fontSize when --sy-fs is a calc()', () => {
    const direct = {
      getPropertyValue: (name: string) => (name === '--sy-fs' ? '1.25px' : ''),
      fontSize: '16.25px',
    } as unknown as CSSStyleDeclaration;
    expect(resolveFsScale(direct)).toBe(1.25);

    const calc = {
      getPropertyValue: (name: string) => (name === '--sy-fs' ? 'calc(16px / 13)' : ''),
      fontSize: '16px',
    } as unknown as CSSStyleDeclaration;
    expect(resolveFsScale(calc)).toBeCloseTo(16 / 13, 5);

    const unstyled = {
      getPropertyValue: () => '',
      fontSize: '16px',
    } as unknown as CSSStyleDeclaration;
    expect(resolveFsScale(unstyled)).toBe(1);
  });

  it('rounds widths up cleanly across integer and fractional DPRs', () => {
    expect(ceilPanelPx(340.1, 1)).toBe(341);
    expect(ceilPanelPx(340.0, 1.25)).toBe(340);
    expect(ceilPanelPx(340.01, 1.5)).toBe(341);
  });
});

