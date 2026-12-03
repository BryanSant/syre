import { DOCUMENT } from '@angular/common';
import { Injectable, inject, signal } from '@angular/core';
import { HostService } from '../../core/services/host.service';
import {
  ContextMenuEntry,
  ContextMenuProvider,
  ContextMenuState,
  normalizeMenuEntries,
} from './context-menu.models';

const TEXT_INPUT_TYPES = new Set(['', 'text', 'search', 'url', 'tel', 'email', 'password', 'number']);
const SPELLCHECK_INPUT_TYPES = new Set(['', 'text', 'search']);
const FALLBACK_MAX_AGE_MS = 1500;

function isTextInput(el: Element | null): el is HTMLInputElement | HTMLTextAreaElement {
  if (!el) return false;
  if (el instanceof HTMLTextAreaElement) return true;
  if (el instanceof HTMLInputElement) {
    return TEXT_INPUT_TYPES.has((el.type || 'text').toLowerCase());
  }
  return false;
}

function isSpellCheckEditable(el: HTMLInputElement | HTMLTextAreaElement | HTMLElement): boolean {
  if (el instanceof HTMLTextAreaElement) {
    if (el.readOnly || el.disabled || el.value.trim().length === 0) return false;
  } else if (el instanceof HTMLInputElement) {
    const type = (el.type || 'text').toLowerCase();
    if (!SPELLCHECK_INPUT_TYPES.has(type) || el.readOnly || el.disabled || el.value.trim().length === 0) {
      return false;
    }
  } else if (!el.isContentEditable || (el.textContent?.trim().length ?? 0) === 0) {
    return false;
  }
  if (el.spellcheck === false) return false;
  const attr = el.closest('[spellcheck]')?.getAttribute('spellcheck');
  if (attr?.toLowerCase() === 'false') return false;
  return true;
}

function findEditableTarget(target: Element | null): HTMLInputElement | HTMLTextAreaElement | HTMLElement | null {
  let cur: Element | null = target;
  while (cur) {
    if (isTextInput(cur)) return cur;
    if (cur instanceof HTMLElement && cur.isContentEditable) return cur;
    cur = cur.parentElement;
  }
  return null;
}

function isMacPlatform(host: HostService): boolean {
  if (host.info) return host.info.platform === 'macos';
  if (typeof navigator === 'undefined') return false;
  return /mac/i.test(navigator.platform || navigator.userAgent);
}

@Injectable({ providedIn: 'root' })
export class ContextMenuService {
  private readonly doc = inject(DOCUMENT);
  private readonly host = inject(HostService);

  private readonly providers = new WeakMap<HTMLElement, ContextMenuProvider>();
  private pendingFallback: {
    x: number;
    y: number;
    editable: HTMLInputElement | HTMLTextAreaElement | HTMLElement;
    at: number;
  } | null = null;

  /** Currently open context menu, or null when closed. */
  readonly state = signal<ContextMenuState | null>(null);

  constructor() {
    if (this.host.isDesktopApp) {
      this.host.onContextMenuFallback(() => this.handleNativeFallback());
    }
  }

  /** Registers a custom menu provider for an element; returns the unregister function. */
  register(el: HTMLElement, provider: ContextMenuProvider): () => void {
    this.providers.set(el, provider);
    return () => {
      if (this.providers.get(el) === provider) {
        this.providers.delete(el);
      }
    };
  }

  /** Opens the context menu at viewport coordinates (x, y). */
  open(x: number, y: number, entries: readonly ContextMenuEntry[], label = 'Context menu'): void {
    this.pendingFallback = null;
    const items = normalizeMenuEntries(entries);
    if (items.length === 0) {
      this.close();
      return;
    }
    this.state.set({ x, y, label, items });
  }

  /** Closes any open context menu. */
  close(): void {
    this.pendingFallback = null;
    if (this.state() !== null) {
      this.state.set(null);
    }
  }

  /**
   * Global contextmenu handler. Resolves the nearest `[syContextMenu]` provider,
   * falling back to smart edit/selection/link actions in the desktop app.
   *
   * On desktop hosts that support `spellCheckMenu`, right-clicks inside spellcheck-enabled
   * editable fields are allowed through to the native webview so it can show spelling fixes
   * (and nothing else) when a misspelled word is under the cursor, or emit
   * `contextMenuFallback` to open Syre's HTML edit menu otherwise.
   */
  handleContextMenu(ev: MouseEvent): void {
    this.pendingFallback = null;
    if (ev.defaultPrevented) return;

    // On macOS desktop app, Option+Right-Click is reserved for the Web Inspector
    // "Inspect Element" escape hatch when `inspectable` is enabled.
    if (this.host.info?.platform === 'macos' && ev.altKey) {
      this.close();
      return;
    }

    const custom = this.resolveCustomItems(ev);
    if (custom !== null) {
      ev.preventDefault();
      this.open(ev.clientX, ev.clientY, custom);
      return;
    }

    if (!this.host.isDesktopApp) {
      // In a normal browser tab, keep the browser's own context menu on generic areas.
      this.close();
      return;
    }

    const target = ev.target instanceof Element ? ev.target : (ev.target as Node | null)?.parentElement ?? null;
    const editable = findEditableTarget(target);
    if (this.host.info?.spellCheckMenu && editable && isSpellCheckEditable(editable)) {
      this.close();
      this.pendingFallback = { x: ev.clientX, y: ev.clientY, editable, at: Date.now() };
      return;
    }

    // Desktop app: suppress the underlying webview's context menu.
    ev.preventDefault();
    const fallback = this.buildDefaultItems(ev);
    if (fallback.length > 0) {
      this.open(ev.clientX, ev.clientY, fallback);
    } else {
      this.close();
    }
  }

  private handleNativeFallback(): void {
    const pending = this.pendingFallback;
    this.pendingFallback = null;
    if (!pending || !pending.editable.isConnected || Date.now() - pending.at > FALLBACK_MAX_AGE_MS) {
      return;
    }
    const items = this.buildEditableItems(pending.editable);
    if (items.length > 0) {
      this.open(pending.x, pending.y, items);
    }
  }

  /** Copies text to the clipboard using Clipboard API with execCommand fallback. */
  copyText(text: string): void {
    if (!text) return;
    const nav = this.doc.defaultView?.navigator;
    if (nav?.clipboard?.writeText) {
      void nav.clipboard.writeText(text).catch(() => this.legacyCopy(text));
      return;
    }
    this.legacyCopy(text);
  }

  /**
   * Pastes clipboard text into the focused element or delivers it to `onText`.
   * On macOS WKWebView, uses the native `paste` bridge message when pasting into
   * the focused element to avoid WebKit's floating "Paste" permission pill.
   */
  pasteInto(target: HTMLElement | null, onText?: (text: string) => void): void {
    if (target) target.focus();
    if (!onText && this.host.info?.platform === 'macos') {
      this.host.paste();
      return;
    }
    const nav = this.doc.defaultView?.navigator;
    if (nav?.clipboard?.readText) {
      void nav.clipboard
        .readText()
        .then((text) => {
          if (!text) return;
          if (onText) {
            onText(text);
          } else if (target) {
            this.insertTextIntoEditable(target, text);
          }
        })
        .catch(() => {
          if (!onText && this.host.info?.platform === 'macos') {
            this.host.paste();
          } else {
            this.tryExecCommand('paste');
          }
        });
      return;
    }
    this.tryExecCommand('paste');
  }

  private resolveCustomItems(ev: MouseEvent): ContextMenuEntry[] | null {
    let node = ev.target as Node | null;
    while (node) {
      if (node instanceof HTMLElement) {
        const provider = this.providers.get(node);
        if (provider) {
          const items = provider(ev);
          if (items && items.length > 0) {
            return normalizeMenuEntries(items);
          }
        }
      }
      node = node.parentNode;
    }
    return null;
  }

  private buildDefaultItems(ev: MouseEvent): ContextMenuEntry[] {
    const mod = isMacPlatform(this.host) ? '⌘' : 'Ctrl+';
    const target = ev.target instanceof Element ? ev.target : (ev.target as Node | null)?.parentElement ?? null;
    const editable = findEditableTarget(target);

    if (editable) {
      return this.buildEditableItems(editable);
    }

    const items: ContextMenuEntry[] = [];
    const anchor = target?.closest<HTMLAnchorElement>('a[href]') ?? null;
    if (anchor && anchor.href) {
      const href = anchor.href;
      items.push(
        {
          id: 'link-open',
          label: 'Open Link',
          icon: 'release',
          action: () => this.host.openLink(href),
        },
        {
          id: 'link-copy',
          label: 'Copy Link Address',
          icon: 'link',
          action: () => this.copyText(href),
        },
      );
    }

    const selected = this.doc.defaultView?.getSelection?.()?.toString() ?? '';
    if (selected.length > 0) {
      if (items.length > 0) items.push({ type: 'separator' });
      items.push({
        id: 'selection-copy',
        label: 'Copy',
        icon: 'copy',
        shortcut: `${mod}C`,
        action: () => this.copyText(selected),
      });
    }

    return items;
  }

  private buildEditableItems(editable: HTMLInputElement | HTMLTextAreaElement | HTMLElement): ContextMenuEntry[] {
    const mod = isMacPlatform(this.host) ? '⌘' : 'Ctrl+';
    const readOnly =
      isTextInput(editable) ? editable.readOnly || editable.disabled : !editable.isContentEditable;
    const selected = this.getSelectedText(editable);
    const hasValue = isTextInput(editable) ? editable.value.length > 0 : (editable.textContent?.length ?? 0) > 0;
    return [
      {
        id: 'edit-cut',
        label: 'Cut',
        shortcut: `${mod}X`,
        disabled: readOnly || !selected,
        action: () => this.cutEditable(editable),
      },
      {
        id: 'edit-copy',
        label: 'Copy',
        icon: 'copy',
        shortcut: `${mod}C`,
        disabled: !selected,
        action: () => this.copyText(selected),
      },
      {
        id: 'edit-paste',
        label: 'Paste',
        shortcut: `${mod}V`,
        disabled: readOnly,
        action: () => this.pasteInto(editable),
      },
      { type: 'separator' },
      {
        id: 'edit-select-all',
        label: 'Select All',
        shortcut: `${mod}A`,
        disabled: !hasValue,
        action: () => this.selectAllEditable(editable),
      },
    ];
  }

  private getSelectedText(editable: HTMLInputElement | HTMLTextAreaElement | HTMLElement): string {
    if (isTextInput(editable)) {
      const start = editable.selectionStart ?? 0;
      const end = editable.selectionEnd ?? 0;
      return end > start ? editable.value.slice(start, end) : '';
    }
    return this.doc.defaultView?.getSelection?.()?.toString() ?? '';
  }

  private cutEditable(editable: HTMLInputElement | HTMLTextAreaElement | HTMLElement): void {
    const selected = this.getSelectedText(editable);
    if (!selected) return;
    this.copyText(selected);
    editable.focus();
    if (isTextInput(editable)) {
      const start = editable.selectionStart ?? 0;
      const end = editable.selectionEnd ?? 0;
      if (end > start) {
        editable.setRangeText('', start, end, 'start');
        editable.dispatchEvent(new Event('input', { bubbles: true }));
      }
      return;
    }
    this.tryExecCommand('delete');
  }

  private insertTextIntoEditable(editable: HTMLElement, text: string): void {
    if (isTextInput(editable)) {
      const start = editable.selectionStart ?? editable.value.length;
      const end = editable.selectionEnd ?? editable.value.length;
      editable.setRangeText(text, start, end, 'end');
      editable.dispatchEvent(new Event('input', { bubbles: true }));
      return;
    }
    if (!this.tryExecCommand('insertText', text)) {
      const sel = this.doc.defaultView?.getSelection?.();
      if (sel && sel.rangeCount > 0) {
        const range = sel.getRangeAt(0);
        range.deleteContents();
        range.insertNode(this.doc.createTextNode(text));
        range.collapse(false);
      }
    }
  }

  private selectAllEditable(editable: HTMLInputElement | HTMLTextAreaElement | HTMLElement): void {
    editable.focus();
    if (isTextInput(editable)) {
      editable.select();
      return;
    }
    const sel = this.doc.defaultView?.getSelection?.();
    if (sel) {
      const range = this.doc.createRange();
      range.selectNodeContents(editable);
      sel.removeAllRanges();
      sel.addRange(range);
    }
  }

  private legacyCopy(text: string): void {
    const ta = this.doc.createElement('textarea');
    ta.value = text;
    ta.setAttribute('readonly', '');
    ta.style.position = 'fixed';
    ta.style.opacity = '0';
    ta.style.pointerEvents = 'none';
    this.doc.body.appendChild(ta);
    ta.select();
    this.tryExecCommand('copy');
    ta.remove();
  }

  private tryExecCommand(cmd: string, value?: string): boolean {
    try {
      return typeof this.doc.execCommand === 'function' && this.doc.execCommand(cmd, false, value);
    } catch {
      return false;
    }
  }
}
