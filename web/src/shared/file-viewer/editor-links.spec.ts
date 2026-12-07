import { describe, expect, it } from 'vitest';
import { editorLink, loadDeviceEditor, urlPath, validHost } from './editor-links';

describe('editor links', () => {
  it('builds local and SSH links per editor', () => {
    const t = { path: '/home/u/my repo/a.go', line: 7, os: 'linux', local: true, host: '' };
    expect(editorLink('vscode', t)).toBe('vscode://file/home/u/my%20repo/a.go:7:1');
    expect(editorLink('windsurf', { ...t, local: false, host: 'me@box' })).toBe('windsurf://vscode-remote/ssh-remote+me@box/home/u/my%20repo/a.go:7:1');
    expect(editorLink('zed', t)).toBe('zed://file/home/u/my%20repo/a.go:7');
    expect(editorLink('zed', { ...t, local: false, host: 'box' })).toBe('zed://ssh/box/home/u/my%20repo/a.go');
    expect(editorLink('download', t)).toBeNull();
    expect(editorLink('nope', t)).toBeNull();
  });

  it('writes Windows paths with the drive kept', () => {
    expect(urlPath('C:\\Users\\u\\a#b.go', 'windows')).toBe('/C:/Users/u/a%23b.go');
    expect(editorLink('cursor', { path: 'C:\\x\\a.go', line: 0, os: 'windows', local: false, host: 'win' })).toBe('cursor://vscode-remote/ssh-remote+win/C:/x/a.go:1:1');
  });

  it('refuses relative paths and hosts that would break out of the URL', () => {
    expect(editorLink('vscode', { path: 'a.go', line: 1, os: 'linux', local: true, host: '' })).toBeNull();
    for (const h of ['', 'box/x', 'box:22', '-oProxy', 'a b', 'a?b']) {
      expect(validHost(h)).toBe(false);
      expect(editorLink('vscode', { path: '/a.go', line: 1, os: 'linux', local: false, host: h })).toBeNull();
    }
  });

  it('reads back only sane stored choices', () => {
    const store = (v: string) => ({ getItem: () => v });
    expect(loadDeviceEditor(store('{"app":"evil","machineId":"w","hosts":{"w":"a b","x":"box"}}'))).toEqual({ app: '', machineId: 'w', hosts: { x: 'box' } });
    expect(loadDeviceEditor(store('not json'))).toEqual({ app: '', machineId: '', hosts: {} });
  });
});
