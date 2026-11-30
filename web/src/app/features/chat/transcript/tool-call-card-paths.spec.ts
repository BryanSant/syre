import { signal } from '@angular/core';
import { TestBed } from '@angular/core/testing';
import { afterEach, describe, expect, it, vi } from 'vitest';
import { AgentToolCall } from '../../../core/models/agent-chat.models';
import { PathRootsStore } from '../../../core/state/path-roots.store';
import { FileViewerService } from '../../../shared/file-viewer/file-viewer.service';
import { TRANSCRIPT_HOST } from '../../../shared/file-viewer/transcript-source';
import type { PathRoots } from '../../../shared/file-path/path-display';
import { ToolCallCardComponent } from './tool-call-card.component';

const ROOTS: PathRoots = {
  home: '/Users/bsant',
  cwd: '/Users/bsant/src/oss/syre',
  roots: [{ path: '/Users/bsant/src/oss/syre', name: 'syre' }],
};

const EDIT: AgentToolCall = {
  id: 'toolu_e',
  name: 'Edit',
  kind: 'edit',
  title: 'Edit: /Users/bsant/src/oss/syre/web/src/main.ts',
  status: 'completed',
  input: JSON.stringify({
    file_path: '/Users/bsant/src/oss/syre/web/src/main.ts',
    old_string: 'a',
    new_string: 'b',
  }),
  paths: ['/Users/bsant/src/oss/syre/web/src/main.ts'],
};
const READ: AgentToolCall = {
  id: 'toolu_r',
  name: 'Read',
  kind: 'read',
  title: 'Read: /Users/bsant/notes/todo.md',
  status: 'completed',
  input: JSON.stringify({ file_path: '/Users/bsant/notes/todo.md', offset: 12 }),
  output: '    12\tbuy milk',
};

/** Paths in tool cards (SYR-AGZBX) and opening the viewer from them (SYR-YKPXR). */
describe('ToolCallCardComponent paths', () => {
  afterEach(() => TestBed.resetTestingModule());

  function render(call: AgentToolCall) {
    const open = vi.fn();
    TestBed.configureTestingModule({
      providers: [
        { provide: TRANSCRIPT_HOST, useValue: { source: signal({ scope: 'chats', id: 'c1' }) } },
        { provide: PathRootsStore, useValue: { peek: () => ROOTS, roots: () => signal(ROOTS) } },
        { provide: FileViewerService, useValue: { open } },
      ],
    });
    const f = TestBed.createComponent(ToolCallCardComponent);
    f.componentRef.setInput('call', call);
    f.detectChanges();
    return { el: f.nativeElement as HTMLElement, f, open };
  }

  it('shows the header path from the repo, with the absolute path on hover', () => {
    const { el } = render(EDIT);
    const title = el.querySelector('[data-testid="tool-title"]')!;
    expect(title.querySelector('[data-testid="path-text"]')?.textContent).toBe(
      'syre/web/src/main.ts',
    );
    expect(title.querySelector('[data-testid="path-text"]')?.getAttribute('title')).toBe(
      '/Users/bsant/src/oss/syre/web/src/main.ts',
    );
    expect(title.textContent).toContain('Edit');
  });

  it('shows a path outside the repo from ~', () => {
    const { el } = render(READ);
    expect(
      el.querySelector('[data-testid="tool-title"] [data-testid="path-text"]')?.textContent,
    ).toBe('~/notes/todo.md');
  });

  it('opens an edit as its diff and a read at its offset', () => {
    const edit = render(EDIT);
    edit.el.querySelector<HTMLButtonElement>('button[aria-expanded]')!.click();
    edit.f.detectChanges();
    edit.el.querySelector<HTMLButtonElement>('[data-testid="tool-open-file"]')!.click();
    expect(edit.open).toHaveBeenCalledWith(
      expect.objectContaining({
        source: { scope: 'chats', id: 'c1' },
        path: '/Users/bsant/src/oss/syre/web/src/main.ts',
        mode: 'diff',
        call: expect.objectContaining({ id: 'toolu_e' }),
      }),
    );
    TestBed.resetTestingModule();

    const read = render(READ);
    read.el.querySelector<HTMLButtonElement>('button[aria-expanded]')!.click();
    read.f.detectChanges();
    read.el.querySelector<HTMLButtonElement>('[data-testid="tool-open-file"]')!.click();
    expect(read.open).toHaveBeenCalledWith(
      expect.objectContaining({ path: '/Users/bsant/notes/todo.md', mode: 'file', line: 12 }),
    );
  });
});
