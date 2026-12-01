import { TestBed } from '@angular/core/testing';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import type { EditorSettings } from '../core/models/file-view.models';
import { ApiClientService } from '../core/services/api-client.service';
import { loadDeviceEditor } from '../shared/file-viewer/editor-links';
import { EditorSettingsComponent } from './editor-settings.component';

function settings(over: Partial<EditorSettings> = {}): EditorSettings {
  return {
    app: 'auto',
    command: '',
    local: true,
    detected: [{ id: 'vscode', name: 'Visual Studio Code' }, { id: 'zed', name: 'Zed', remote: true }],
    editors: [{ id: 'vscode', name: 'Visual Studio Code' }, { id: 'sublime', name: 'Sublime Text' }, { id: 'zed', name: 'Zed' }],
    resolved: { kind: 'editor', id: 'vscode', name: 'Visual Studio Code' },
    machines: [
      { worker_id: 'w1', name: 'hub', os: 'darwin', local: true, ssh_host: 'hub', default_ssh_host: 'hub', override: false },
      { worker_id: 'w2', name: 'box', os: 'linux', local: false, ssh_host: 'box.lan', default_ssh_host: 'box.lan', override: false },
    ],
    ...over,
  };
}

describe('EditorSettingsComponent', () => {
  let api: Record<string, ReturnType<typeof vi.fn>>;

  beforeEach(() => {
    localStorage.clear();
    api = {
      getEditorSettings: vi.fn(async () => settings()),
      setEditorSettings: vi.fn(async (app: string, command?: string) => settings({ app, command: command ?? '' })),
      setMachineSSHHost: vi.fn(async (_id: string, h: string) => settings({ machines: [settings().machines[0], { ...settings().machines[1], ssh_host: h, override: true }] })),
      testMachineSSH: vi.fn(async () => ({ ok: false, host: 'box.lan', error: 'Permission denied (publickey).' })),
    };
    TestBed.configureTestingModule({ providers: [{ provide: ApiClientService, useValue: api }] });
  });

  afterEach(() => TestBed.resetTestingModule());

  async function setup() {
    const fixture = TestBed.createComponent(EditorSettingsComponent);
    fixture.detectChanges();
    await fixture.whenStable();
    fixture.detectChanges();
    return { fixture, root: fixture.nativeElement as HTMLElement };
  }

  function pick(root: HTMLElement, testid: string, value: string) {
    const sel = root.querySelector<HTMLSelectElement>(`[data-testid="${testid}"]`)!;
    sel.value = value;
    sel.dispatchEvent(new Event('change'));
  }

  it('offers Automatic with the detected editor, the detected editors, system and custom, and saves a custom command', async () => {
    const { fixture, root } = await setup();
    const opts = Array.from(root.querySelectorAll<HTMLOptionElement>('[data-testid="editor-app"] option')).map((o) => o.textContent?.trim());
    expect(opts).toEqual(['Automatic (Visual Studio Code)', 'Visual Studio Code', 'Zed', 'System default app', 'Custom command…']);
    pick(root, 'editor-app', 'custom');
    fixture.detectChanges();
    const cmd = root.querySelector<HTMLInputElement>('[data-testid="editor-command"]')!;
    cmd.value = 'subl {path}:{line}';
    cmd.dispatchEvent(new Event('input'));
    fixture.detectChanges();
    root.querySelector<HTMLButtonElement>('[data-testid="editor-save"]')!.click();
    await fixture.whenStable();
    expect(api['setEditorSettings']).toHaveBeenCalledWith('custom', 'subl {path}:{line}');
  });

  it('keeps a choice made while a save is in flight', async () => {
    let finish!: (v: EditorSettings) => void;
    api['setEditorSettings'].mockImplementation(() => new Promise<EditorSettings>((r) => (finish = r)));
    const { fixture, root } = await setup();
    pick(root, 'editor-app', 'system');
    fixture.detectChanges();
    root.querySelector<HTMLButtonElement>('[data-testid="editor-save"]')!.click();
    pick(root, 'editor-app', 'custom');
    finish(settings({ app: 'system', resolved: { kind: 'system', name: 'the system default app' } }));
    await fixture.whenStable();
    fixture.detectChanges();
    expect(root.querySelector('[data-testid="editor-command"]')).not.toBeNull();
    expect(fixture.componentInstance.app()).toBe('custom');
  });

  it('marks a chosen editor that is no longer installed, and tests a machine over SSH', async () => {
    api['getEditorSettings'].mockResolvedValue(settings({ app: 'sublime' }));
    const { fixture, root } = await setup();
    expect(root.querySelector('[data-testid="editor-app"]')?.textContent).toContain('Sublime Text (not found)');
    expect(root.querySelector('[data-testid="editor-machine-w1"]')).toBeNull(); // the hub's own machine
    root.querySelector<HTMLButtonElement>('[data-testid="editor-test-w2"]')!.click();
    await fixture.whenStable();
    fixture.detectChanges();
    expect(root.querySelector('[data-testid="editor-machine-w2"]')?.textContent).toContain('box.lan: Permission denied (publickey).');
  });

  it('in a browser elsewhere: no custom command, and this device’s own editor is kept in the browser', async () => {
    api['getEditorSettings'].mockResolvedValue(settings({ local: false }));
    const { fixture, root } = await setup();
    const custom = Array.from(root.querySelectorAll<HTMLOptionElement>('[data-testid="editor-app"] option')).find((o) => o.value === 'custom')!;
    expect(custom.disabled).toBe(true);
    pick(root, 'editor-device-app', 'cursor');
    pick(root, 'editor-device-machine', 'w2');
    fixture.detectChanges();
    expect(loadDeviceEditor()).toEqual({ app: 'cursor', machineId: 'w2', hosts: {} });
  });
});
