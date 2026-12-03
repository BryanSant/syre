import { Component } from '@angular/core';
import { TestBed } from '@angular/core/testing';
import { vi } from 'vitest';
import { provideRouter } from '@angular/router';
import { HOST_WINDOW } from '../../core/services/host.service';
import { ContextMenuDirective } from './context-menu.directive';
import { CONTEXT_MENU_LEAVE_MS, ContextMenuHostComponent } from './context-menu-host.component';
import { ContextMenuEntry, normalizeMenuEntries } from './context-menu.models';
import { ContextMenuService } from './context-menu.service';

@Component({
  standalone: true,
  imports: [ContextMenuHostComponent, ContextMenuDirective],
  template: `
    <div id="custom-zone" [syContextMenu]="customItems">Custom zone</div>
    <input id="text-input" type="text" value="hello world" />
    <input id="no-spell-input" type="text" spellcheck="false" value="wrng wrd" />
    <input id="empty-input" type="text" value="" />
    <textarea id="prompt-area">teh prompt</textarea>
    <a id="ext-link" href="https://example.com/docs">Docs</a>
    <p id="plain-text">Selectable text</p>
    <sy-context-menu-host />
  `,
})
class TestHostComponent {
  lastAction = '';
  customItems: ContextMenuEntry[] = [
    { id: 'custom-one', label: 'Custom One', action: () => { this.lastAction = 'one'; } },
    { type: 'separator' },
    { id: 'custom-disabled', label: 'Disabled', disabled: true, action: () => { this.lastAction = 'disabled'; } },
    { id: 'custom-two', label: 'Custom Two', action: () => { this.lastAction = 'two'; } },
  ];
}

function makeFakeHostWindow(platform: 'macos' | 'windows' | 'linux' | null, spellCheckMenu = false) {
  const posted: string[] = [];
  const listeners = new Map<string, Set<(ev: Event) => void>>();
  const win = {
    __syreHost: platform
      ? {
          platform,
          bridge: platform === 'windows' ? ('webview2' as const) : ('webkit' as const),
          version: '1.0.0',
          ...(spellCheckMenu ? { spellCheckMenu: true } : {}),
        }
      : undefined,
    location: { origin: 'http://127.0.0.1:8420' },
    webkit: { messageHandlers: { syre: { postMessage: (m: string) => posted.push(m) } } },
    chrome: { webview: { postMessage: (m: string) => posted.push(m) } },
    addEventListener: (type: string, fn: (ev: Event) => void) => {
      let set = listeners.get(type);
      if (!set) {
        set = new Set();
        listeners.set(type, set);
      }
      set.add(fn);
    },
  };
  const emit = (detail: unknown) => {
    const ev = new CustomEvent('syrehost', { detail });
    for (const fn of listeners.get('syrehost') ?? []) fn(ev);
  };
  return { win, posted, emit };
}

describe('ContextMenu', () => {
  it('normalizes leading, trailing, and duplicate separators', () => {
    const items = normalizeMenuEntries([
      { type: 'separator' },
      { id: 'a', label: 'A', action: () => undefined },
      { type: 'separator' },
      { type: 'separator' },
      { id: 'b', label: 'B', action: () => undefined },
      { type: 'separator' },
    ]);
    expect(items.map((i) => (i.type === 'separator' ? '---' : i.label))).toEqual(['A', '---', 'B']);
  });

  function setup(platform: 'macos' | 'windows' | 'linux' | null, spellCheckMenu = false) {
    const fake = makeFakeHostWindow(platform, spellCheckMenu);
    TestBed.configureTestingModule({
      imports: [TestHostComponent],
      providers: [provideRouter([]), { provide: HOST_WINDOW, useValue: fake.win }],
    });
    const fixture = TestBed.createComponent(TestHostComponent);
    fixture.detectChanges();
    const service = TestBed.inject(ContextMenuService);
    return { fixture, service, posted: fake.posted, emit: fake.emit };
  }

  it('opens custom [syContextMenu] items and runs actions on click', () => {
    const { fixture, service } = setup('macos');
    const zone = fixture.nativeElement.querySelector('#custom-zone') as HTMLElement;
    const ev = new MouseEvent('contextmenu', { bubbles: true, cancelable: true, clientX: 50, clientY: 60 });
    zone.dispatchEvent(ev);
    fixture.detectChanges();

    expect(ev.defaultPrevented).toBe(true);
    expect(service.state()?.items.length).toBe(4);
    const items = fixture.nativeElement.querySelectorAll('[role="menuitem"]') as NodeListOf<HTMLButtonElement>;
    expect(items.length).toBe(3);
    expect(items[0].textContent).toContain('Custom One');
    expect(items[1].disabled).toBe(true);

    items[0].click();
    fixture.detectChanges();
    expect(fixture.componentInstance.lastAction).toBe('one');
    expect(service.state()).toBeNull();
  });

  it('grows away from the click point and fades out before it is removed', () => {
    vi.useFakeTimers();
    try {
      const { fixture, service } = setup('macos');
      const zone = fixture.nativeElement.querySelector('#custom-zone') as HTMLElement;
      const panel = () => fixture.nativeElement.querySelector('[role="menu"]') as HTMLElement | null;
      zone.dispatchEvent(new MouseEvent('contextmenu', { bubbles: true, cancelable: true, clientX: 50, clientY: 60 }));
      fixture.detectChanges();

      // Opened below-right of the click: the click is the panel's top-left corner.
      const first = panel()!;
      expect(first.classList).toContain('sy-context-menu');
      expect(first.style.transformOrigin).toBe('0px 0px');
      expect(first.classList).not.toContain('sy-menu-up');

      service.close();
      fixture.detectChanges();
      expect(panel()).toBe(first);
      expect(first.classList).toContain('sy-menu-leaving');
      vi.advanceTimersByTime(CONTEXT_MENU_LEAVE_MS + 1);
      fixture.detectChanges();
      expect(panel()).toBeNull();

      // Reopening mid-fade replaces the fading panel with a fresh one that animates in.
      zone.dispatchEvent(new MouseEvent('contextmenu', { bubbles: true, cancelable: true, clientX: 50, clientY: 60 }));
      fixture.detectChanges();
      service.close();
      fixture.detectChanges();
      zone.dispatchEvent(new MouseEvent('contextmenu', { bubbles: true, cancelable: true, clientX: 80, clientY: 90 }));
      fixture.detectChanges();
      expect(fixture.nativeElement.querySelectorAll('[role="menu"]').length).toBe(1);
      expect(panel()!.classList).not.toContain('sy-menu-leaving');
      vi.advanceTimersByTime(CONTEXT_MENU_LEAVE_MS + 1);
      fixture.detectChanges();
      expect(panel()).not.toBeNull();
    } finally {
      vi.useRealTimers();
    }
  });

  it('supports keyboard navigation (ArrowDown, Enter, Escape) and skips disabled items', () => {
    const { fixture, service } = setup('macos');
    const zone = fixture.nativeElement.querySelector('#custom-zone') as HTMLElement;
    zone.dispatchEvent(new MouseEvent('contextmenu', { bubbles: true, cancelable: true, clientX: 20, clientY: 20 }));
    fixture.detectChanges();

    // ArrowDown -> Custom One (index 0), ArrowDown -> skips separator & Disabled -> Custom Two (index 3)
    document.dispatchEvent(new KeyboardEvent('keydown', { key: 'ArrowDown', bubbles: true, cancelable: true }));
    document.dispatchEvent(new KeyboardEvent('keydown', { key: 'ArrowDown', bubbles: true, cancelable: true }));
    fixture.detectChanges();

    document.dispatchEvent(new KeyboardEvent('keydown', { key: 'Enter', bubbles: true, cancelable: true }));
    fixture.detectChanges();
    expect(fixture.componentInstance.lastAction).toBe('two');
    expect(service.state()).toBeNull();

    // Reopen and close with Escape
    zone.dispatchEvent(new MouseEvent('contextmenu', { bubbles: true, cancelable: true, clientX: 20, clientY: 20 }));
    fixture.detectChanges();
    expect(service.state()).not.toBeNull();

    document.dispatchEvent(new KeyboardEvent('keydown', { key: 'Escape', bubbles: true, cancelable: true }));
    fixture.detectChanges();
    expect(service.state()).toBeNull();
  });

  it('suppresses native menus in desktop app and shows default edit menu on inputs', () => {
    const { fixture, service, posted } = setup('macos');
    const input = fixture.nativeElement.querySelector('#text-input') as HTMLInputElement;
    input.setSelectionRange(0, 5);

    const ev = new MouseEvent('contextmenu', { bubbles: true, cancelable: true, clientX: 40, clientY: 40 });
    input.dispatchEvent(ev);
    fixture.detectChanges();

    expect(ev.defaultPrevented).toBe(true);
    const labels = (service.state()?.items ?? [])
      .filter((i) => i.type !== 'separator' && i.type !== 'heading')
      .map((i) => i.label);
    expect(labels).toEqual(['Cut', 'Copy', 'Paste', 'Select All']);

    // Clicking Paste on macOS desktop app posts native `paste` bridge message
    const buttons = fixture.nativeElement.querySelectorAll('[role="menuitem"]') as NodeListOf<HTMLButtonElement>;
    const pasteBtn = Array.from(buttons).find((b) => b.textContent?.includes('Paste'));
    pasteBtn?.click();
    expect(posted.map((p) => JSON.parse(p))).toContainEqual({ type: 'paste' });
  });

  it('shows link menu on anchors in desktop app and opens external links via HostService', () => {
    const { fixture, service, posted } = setup('windows');
    const link = fixture.nativeElement.querySelector('#ext-link') as HTMLAnchorElement;
    const ev = new MouseEvent('contextmenu', { bubbles: true, cancelable: true, clientX: 30, clientY: 30 });
    link.dispatchEvent(ev);
    fixture.detectChanges();

    expect(ev.defaultPrevented).toBe(true);
    const labels = (service.state()?.items ?? [])
      .filter((i) => i.type !== 'separator' && i.type !== 'heading')
      .map((i) => i.label);
    expect(labels).toEqual(['Open Link', 'Copy Link Address']);

    const buttons = fixture.nativeElement.querySelectorAll('[role="menuitem"]') as NodeListOf<HTMLButtonElement>;
    buttons[0].click();
    expect(posted.map((p) => JSON.parse(p))).toContainEqual({
      type: 'openExternal',
      url: 'https://example.com/docs',
    });
  });

  it('suppresses native menus on blank areas in desktop app without opening an empty menu', () => {
    const { fixture, service } = setup('linux');
    const p = fixture.nativeElement.querySelector('#plain-text') as HTMLElement;
    const ev = new MouseEvent('contextmenu', { bubbles: true, cancelable: true, clientX: 10, clientY: 10 });
    p.dispatchEvent(ev);
    fixture.detectChanges();

    expect(ev.defaultPrevented).toBe(true);
    expect(service.state()).toBeNull();
  });

  it('does not block browser default menu on generic areas outside the desktop app', () => {
    const { fixture, service } = setup(null);
    const p = fixture.nativeElement.querySelector('#plain-text') as HTMLElement;
    const ev = new MouseEvent('contextmenu', { bubbles: true, cancelable: true, clientX: 10, clientY: 10 });
    p.dispatchEvent(ev);
    fixture.detectChanges();

    expect(ev.defaultPrevented).toBe(false);
    expect(service.state()).toBeNull();
  });

  it('allows Option+Right-Click passthrough on macOS desktop app for Web Inspector', () => {
    const { fixture, service } = setup('macos');
    const zone = fixture.nativeElement.querySelector('#custom-zone') as HTMLElement;
    const ev = new MouseEvent('contextmenu', {
      bubbles: true,
      cancelable: true,
      altKey: true,
      clientX: 10,
      clientY: 10,
    });
    zone.dispatchEvent(ev);
    fixture.detectChanges();

    expect(ev.defaultPrevented).toBe(false);
    expect(service.state()).toBeNull();
  });

  it('defers editable right-clicks to native spelling menu when spellCheckMenu is enabled and opens HTML menu on fallback', () => {
    const { fixture, service, emit } = setup('windows', true);
    const textarea = fixture.nativeElement.querySelector('#prompt-area') as HTMLTextAreaElement;
    textarea.setSelectionRange(0, 3);

    const ev = new MouseEvent('contextmenu', { bubbles: true, cancelable: true, clientX: 64, clientY: 72 });
    textarea.dispatchEvent(ev);
    fixture.detectChanges();

    // Native webview gets a chance to show spelling fixes; no HTML menu yet.
    expect(ev.defaultPrevented).toBe(false);
    expect(service.state()).toBeNull();

    // Native host found no spelling items and asks Angular to show the HTML edit menu.
    emit({ type: 'contextMenuFallback' });
    fixture.detectChanges();

    expect(service.state()?.x).toBe(64);
    expect(service.state()?.y).toBe(72);
    const labels = (service.state()?.items ?? [])
      .filter((i) => i.type !== 'separator' && i.type !== 'heading')
      .map((i) => i.label);
    expect(labels).toEqual(['Cut', 'Copy', 'Paste', 'Select All']);

    // A duplicate or unrequested fallback does not reopen the menu once consumed.
    service.close();
    emit({ type: 'contextMenuFallback' });
    expect(service.state()).toBeNull();
  });

  it('keeps immediate HTML edit menu for spellcheck="false" and empty inputs even when spellCheckMenu is enabled', () => {
    const { fixture, service } = setup('linux', true);

    const noSpell = fixture.nativeElement.querySelector('#no-spell-input') as HTMLInputElement;
    const ev1 = new MouseEvent('contextmenu', { bubbles: true, cancelable: true, clientX: 25, clientY: 35 });
    noSpell.dispatchEvent(ev1);
    fixture.detectChanges();
    expect(ev1.defaultPrevented).toBe(true);
    expect(service.state()).not.toBeNull();

    service.close();
    const empty = fixture.nativeElement.querySelector('#empty-input') as HTMLInputElement;
    const ev2 = new MouseEvent('contextmenu', { bubbles: true, cancelable: true, clientX: 25, clientY: 35 });
    empty.dispatchEvent(ev2);
    fixture.detectChanges();
    expect(ev2.defaultPrevented).toBe(true);
    expect(service.state()).not.toBeNull();
  });
});
