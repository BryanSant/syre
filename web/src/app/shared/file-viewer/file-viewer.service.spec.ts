import { TestBed } from '@angular/core/testing';
import { Router } from '@angular/router';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { ApiClientService, ApiError } from '../../core/services/api-client.service';
import { WorkTabsStore } from '../../views/work/work-tabs.store';
import { FileViewerService } from './file-viewer.service';
import { saveDeviceEditor } from './editor-links';

function setup(api: Partial<ApiClientService>) {
  TestBed.configureTestingModule({
    providers: [
      { provide: ApiClientService, useValue: api },
      { provide: Router, useValue: {} },
      { provide: WorkTabsStore, useValue: {} },
    ],
  });
  const svc = TestBed.inject(FileViewerService);
  svc.coarsePointer = () => false;
  return svc;
}

const hubYes = { available: true, hub: true };
const elsewhere = {
  available: false,
  hub: false,
  machine: { id: 'w-2', name: 'box', os: 'linux', hub_local: false, ssh_host: 'box.lan' },
};

describe('FileViewerService open in editor', () => {
  beforeEach(() => localStorage.clear());
  afterEach(() => TestBed.resetTestingModule());

  it('asks the hub once per session', async () => {
    const getEditorAvailable = vi.fn().mockResolvedValue(hubYes);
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

  it('opens through the hub, words a refusal, and tells how a remote file opened', async () => {
    const openInEditor = vi.fn().mockResolvedValue({ ok: true, mode: 'local', editor: 'Zed' });
    const svc = setup({ openInEditor, getEditorAvailable: vi.fn().mockResolvedValue(hubYes) });
    const req = { source: { scope: 'tasks' as const, id: 't-9' }, path: '/a/b.ts', mode: 'file' as const };
    expect(await svc.openInEditor(req, '/a/b.ts', 12)).toBeNull();
    expect(openInEditor).toHaveBeenCalledWith('/api/tasks/t-9', '/a/b.ts', 12);

    openInEditor.mockResolvedValue({ ok: true, mode: 'copy', editor: 'Zed', machine: 'box', reason: "box isn't reachable over SSH (timed out)" });
    expect(await svc.openInEditor(req, '/a/b.ts')).toBe("Opened a read-only copy from box in Zed. box isn't reachable over SSH (timed out).");
    openInEditor.mockResolvedValue({ ok: true, mode: 'remote', editor: 'Visual Studio Code', machine: 'box' });
    expect(await svc.openInEditor(req, '/a/b.ts')).toBe('Opened in Visual Studio Code on box over SSH.');

    openInEditor.mockRejectedValue(new ApiError('file not found', 404));
    await expect(svc.openInEditor(req, '/a/gone.ts')).rejects.toThrow('The file is not there any more.');
    openInEditor.mockRejectedValue(new ApiError('', 403));
    await expect(svc.openInEditor(req, '/etc/x')).rejects.toThrow(/can’t be opened/);
    openInEditor.mockRejectedValue(new ApiError('permission denied', 403));
    await expect(svc.openInEditor(req, '/etc/x')).rejects.toThrow('permission denied');
  });

  it('in a browser elsewhere, opens this device’s editor through its link', async () => {
    const openInEditor = vi.fn();
    const svc = setup({ openInEditor, getEditorAvailable: vi.fn().mockResolvedValue(elsewhere), getCurrentFile: vi.fn().mockResolvedValue({ path: '/r/a b.go' }) });
    const opened: string[] = [];
    svc.openUrl = (url) => opened.push(url);
    const req = { source: { scope: 'chats' as const, id: 'c-1' }, path: '/r/a b.go', mode: 'file' as const };
    expect(await svc.editorAvailable(req)).toBe(true);
    await expect(svc.openInEditor(req, '/r/a b.go', 3)).rejects.toThrow(/Settings → Editor/);

    saveDeviceEditor({ app: 'vscode', machineId: '', hosts: {} });
    expect(await svc.openInEditor(req, '/r/a b.go', 3)).toMatch(/over SSH/);
    expect(opened.pop()).toBe('vscode://vscode-remote/ssh-remote+box.lan/r/a%20b.go:3:1');

    saveDeviceEditor({ app: 'cursor', machineId: 'w-2', hosts: {} });
    expect(await svc.openInEditor(req, 'a b.go', 3)).toBeNull(); // relative: the hub resolves it
    expect(opened.pop()).toBe('cursor://file/r/a%20b.go:3:1');

    saveDeviceEditor({ app: 'zed', machineId: '', hosts: { 'w-2': 'me@box' } });
    await svc.openInEditor(req, '/r/a b.go', 3);
    expect(opened.pop()).toBe('zed://ssh/me@box/r/a%20b.go');

    saveDeviceEditor({ app: 'download', machineId: '', hosts: {} });
    await svc.openInEditor(req, '/r/a b.go', 3);
    expect(opened.pop()).toBe('/api/chats/c-1/file?path=%2Fr%2Fa%20b.go&view=download');
    expect(openInEditor).not.toHaveBeenCalled();
  });

  it('hides the button on a touch device in a browser elsewhere', async () => {
    const svc = setup({ getEditorAvailable: vi.fn().mockResolvedValue(elsewhere) });
    svc.coarsePointer = () => true;
    expect(await svc.editorAvailable({ source: { scope: 'chats' as const, id: 'c-1' }, path: '/a', mode: 'file' })).toBe(false);
  });
});
