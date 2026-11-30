import { TestBed } from '@angular/core/testing';
import { Router } from '@angular/router';
import { afterEach, describe, expect, it, vi } from 'vitest';
import { ApiClientService, ApiError } from '../../core/services/api-client.service';
import { CommandTabsStore } from '../../modes/command/command-tabs.store';
import { FileViewerService } from './file-viewer.service';

function setup(api: Partial<ApiClientService>) {
  TestBed.configureTestingModule({
    providers: [
      { provide: ApiClientService, useValue: api },
      { provide: Router, useValue: {} },
      { provide: CommandTabsStore, useValue: {} },
    ],
  });
  return TestBed.inject(FileViewerService);
}

describe('FileViewerService open in editor', () => {
  afterEach(() => TestBed.resetTestingModule());

  it('asks the hub once per session', async () => {
    const getEditorAvailable = vi.fn().mockResolvedValue(true);
    const svc = setup({ getEditorAvailable });
    const req = { source: { scope: 'chats' as const, id: 'c-1' }, path: '/a/b.ts', mode: 'file' as const };
    expect(await svc.editorAvailable(req)).toBe(true);
    expect(await svc.editorAvailable({ ...req, path: '/a/c.ts' })).toBe(true);
    expect(getEditorAvailable).toHaveBeenCalledTimes(1);
    expect(getEditorAvailable).toHaveBeenCalledWith('/api/chats/c-1');
  });

  it('is unavailable with no session, and when the hub fails', async () => {
    const getEditorAvailable = vi.fn().mockRejectedValue(new Error('down'));
    const svc = setup({ getEditorAvailable });
    expect(await svc.editorAvailable({ source: null, path: '/a', mode: 'file' })).toBe(false);
    expect(getEditorAvailable).not.toHaveBeenCalled();
    expect(
      await svc.editorAvailable({ source: null, path: '/a', mode: 'file', savedSession: 's.md' }),
    ).toBe(false);
    expect(getEditorAvailable).toHaveBeenCalledWith('/api/saved-sessions/s.md');
  });

  it('opens by the session reference and path, and words a refusal', async () => {
    const openInEditor = vi.fn().mockResolvedValue({ ok: true });
    const svc = setup({ openInEditor });
    const req = { source: { scope: 'tasks' as const, id: 't-9' }, path: '/a/b.ts', mode: 'file' as const };
    await svc.openInEditor(req, '/a/b.ts', 12);
    expect(openInEditor).toHaveBeenCalledWith('/api/tasks/t-9', '/a/b.ts', 12);

    openInEditor.mockRejectedValue(new ApiError('file not found', 404));
    await expect(svc.openInEditor(req, '/a/gone.ts')).rejects.toThrow('The file is not there any more.');
    openInEditor.mockRejectedValue(new ApiError('x', 403));
    await expect(svc.openInEditor(req, '/etc/x')).rejects.toThrow(/can’t be opened/);
  });
});
