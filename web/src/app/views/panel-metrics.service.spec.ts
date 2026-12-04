import { TestBed } from '@angular/core/testing';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import {
  PIPELINE_CHROME_PX,
  PIPELINE_MAX_TITLE_SAMPLE,
  PanelMetricsService,
  ceilPanelPx,
  parsePx,
  resolveFsScale,
} from './panel-metrics.service';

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

describe('PanelMetricsService', () => {
  beforeEach(() => {
    document.documentElement.style.removeProperty('--sy-fs');
    TestBed.configureTestingModule({});
  });

  afterEach(() => {
    document.documentElement.style.removeProperty('--sy-fs');
    vi.restoreAllMocks();
    TestBed.resetTestingModule();
  });

  it('falls back deterministically when Canvas 2D is unavailable and scales with --sy-fs', () => {
    vi.spyOn(HTMLCanvasElement.prototype, 'getContext').mockReturnValue(null);
    const metrics = TestBed.inject(PanelMetricsService);

    const basePipeline = metrics.pipelineWidth();
    const baseDecisions = metrics.decisionsMinWidth();
    expect(basePipeline).toBeGreaterThan(PIPELINE_CHROME_PX);
    expect(baseDecisions).toBeGreaterThan(240);

    document.documentElement.style.setProperty('--sy-fs', '1.5px');
    metrics.refresh();

    expect(metrics.fsScale()).toBe(1.5);
    expect(metrics.pipelineWidth()).toBeGreaterThan(basePipeline);
    expect(metrics.decisionsMinWidth()).toBeGreaterThan(baseDecisions);
  });

  it('uses Canvas 2D measureText() with the active font and scales widths accurately', () => {
    const measureText = vi.fn((text: string) => ({ width: text.length * 6 }));
    const fakeCtx = {
      font: '',
      measureText,
    } as unknown as CanvasRenderingContext2D;
    vi.spyOn(HTMLCanvasElement.prototype, 'getContext').mockReturnValue(fakeCtx);

    const metrics = TestBed.inject(PanelMetricsService);
    const pipelineWidth = metrics.pipelineWidth();

    expect(measureText).toHaveBeenCalledWith(PIPELINE_MAX_TITLE_SAMPLE);
    expect(pipelineWidth).toBe(PIPELINE_CHROME_PX + PIPELINE_MAX_TITLE_SAMPLE.length * 6);
    expect(fakeCtx.font).toContain('12.5px');
  });
});
