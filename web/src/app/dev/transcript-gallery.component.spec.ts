import { TestBed } from '@angular/core/testing';
import { afterEach, describe, expect, it } from 'vitest';
import { TOOL_FIXTURES } from '../../testing/agent-output.fixtures';
import { toolView } from '../features/chat/transcript/tool-view';
import { TranscriptGalleryComponent } from './transcript-gallery.component';

describe('transcript gallery (SYR-XBS8G)', () => {
  afterEach(() => TestBed.resetTestingModule());

  it('renders every collected shape, with no terminal escapes or CLI wrappers in what it shows', async () => {
    const f = TestBed.createComponent(TranscriptGalleryComponent);
    f.detectChanges();
    await f.whenStable();
    const el = f.nativeElement as HTMLElement;
    expect(el.querySelectorAll('[data-testid="gallery-tool"]')).toHaveLength(TOOL_FIXTURES.length);
    expect(el.querySelectorAll('sy-tool-call-card [data-tool-shape]')).toHaveLength(TOOL_FIXTURES.length);
    expect(el.querySelectorAll('[data-testid="gallery-agent"]').length).toBeGreaterThanOrEqual(6);
    // What the cards and transcript show (the gallery's own labels name the tags).
    const text = Array.from(el.querySelectorAll('sy-tool-call-card, sy-chat-transcript'))
      .map((c) => c.textContent)
      .join('\n');
    expect(text).not.toContain('\x1b');
    expect(text).not.toContain('<system-reminder>');
    expect(text).not.toContain('<task-notification>');
    expect(text).not.toContain('<workspace_result');
    expect(text).not.toContain('<tool_use_error>');
    expect(text).not.toContain('Created At:');
    expect(el.querySelector('table')).toBeTruthy();
    expect(el.querySelectorAll('[data-testid="turn"]')).toHaveLength(2);
    expect(el.querySelector('[data-testid="chat-notice"]')?.textContent).toContain('make test');
  });

  it('formats shell, edit and agent calls from every agent that has them', () => {
    const by = (shape: string) => [...new Set(TOOL_FIXTURES.filter((f) => toolView(f.call).shape === shape).map((f) => f.agent.split(/[- ]/)[0]))].sort();
    expect(by('shell')).toEqual(['agy', 'claude', 'codex', 'copilot', 'cursor', 'grok']);
    expect(by('edit')).toEqual(['acp', 'agy', 'claude', 'codex', 'copilot', 'grok']);
    expect(by('agent')).toEqual(['agy', 'claude', 'codex', 'cursor']);
  });

  it('a formatted shell card never shows its input JSON', () => {
    for (const fx of TOOL_FIXTURES) {
      const v = toolView(fx.call);
      if (v.shape !== 'shell') continue;
      expect(v.command, fx.label).not.toMatch(/^\{"/);
      expect(v.output, fx.label).not.toMatch(/^Exit code|^Script completed|^Created At|<shellId/);
    }
  });
});
