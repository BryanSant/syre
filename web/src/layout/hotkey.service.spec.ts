import { describe, expect, it } from 'vitest';
import { resolveHotkey } from './hotkey.service';

function key(k: string, mods: Partial<KeyboardEventInit> = {}, target?: EventTarget): KeyboardEvent {
  const ev = new KeyboardEvent('keydown', { key: k, ...mods });
  if (target) Object.defineProperty(ev, 'target', { value: target });
  return ev;
}

function terminalInput(): HTMLElement {
  const host = document.createElement('div');
  host.className = 'xterm';
  const input = document.createElement('textarea');
  host.append(input);
  return input;
}

describe('resolveHotkey', () => {
  it('maps the primary modifier per platform', () => {
    expect(resolveHotkey(key('k', { ctrlKey: true }), false)).toEqual({ kind: 'palette' });
    expect(resolveHotkey(key('k', { metaKey: true }), true)).toEqual({ kind: 'palette' });
    expect(resolveHotkey(key('P', { ctrlKey: true, shiftKey: true }), false)).toEqual({ kind: 'palette' });
    expect(resolveHotkey(key('w', { ctrlKey: true }), false)).toEqual({ kind: 'close-tab' });
    expect(resolveHotkey(key('w', { metaKey: true }), true)).toEqual({ kind: 'close-tab' });
    expect(resolveHotkey(key('3', { ctrlKey: true }), false)).toEqual({ kind: 'select-tab', index: 2 });
  });

  it('leaves Ctrl+K to text fields on Apple platforms (kill-line)', () => {
    expect(resolveHotkey(key('k', { ctrlKey: true }), true)).toBeNull();
    expect(resolveHotkey(key('k', { metaKey: true }), false)).toBeNull();
  });

  it('leaves Ctrl+W and Ctrl+K typed into a terminal to the shell off Apple platforms', () => {
    const input = terminalInput();
    expect(resolveHotkey(key('w', { ctrlKey: true }, input), false)).toBeNull();
    expect(resolveHotkey(key('k', { ctrlKey: true }, input), false)).toBeNull();
    // Shortcuts the shell does not use still work from a terminal.
    expect(resolveHotkey(key('P', { ctrlKey: true, shiftKey: true }, input), false)).toEqual({ kind: 'palette' });
    expect(resolveHotkey(key('1', { ctrlKey: true }, input), false)).toEqual({ kind: 'select-tab', index: 0 });
    expect(resolveHotkey(key('w', { metaKey: true }, input), true)).toEqual({ kind: 'close-tab' });
  });
});
