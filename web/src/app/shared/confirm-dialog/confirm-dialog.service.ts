import { Injectable, signal } from '@angular/core';

export interface ConfirmDialogOptions {
  title: string;
  message: string;
  confirmLabel?: string;
  cancelLabel?: string;
  danger?: boolean;
}

export interface PendingConfirmDialog {
  readonly title: string;
  readonly message: string;
  readonly confirmLabel: string;
  readonly cancelLabel: string;
  readonly danger: boolean;
}

/**
 * In-app confirmation modal service.
 *
 * Replaces `window.confirm()`, which blocks the event loop in browsers and silently
 * returns `false` in macOS WKWebView when no WKUIDelegate confirm panel is implemented.
 */
@Injectable({ providedIn: 'root' })
export class ConfirmDialogService {
  readonly pending = signal<PendingConfirmDialog | null>(null);
  private resolver: ((accepted: boolean) => void) | null = null;

  confirm(opts: ConfirmDialogOptions): Promise<boolean> {
    if (this.resolver) {
      const prev = this.resolver;
      this.resolver = null;
      prev(false);
    }
    return new Promise<boolean>((resolve) => {
      this.resolver = resolve;
      this.pending.set({
        title: opts.title,
        message: opts.message,
        confirmLabel: opts.confirmLabel || 'Confirm',
        cancelLabel: opts.cancelLabel || 'Cancel',
        danger: opts.danger ?? false,
      });
    });
  }

  resolve(accepted: boolean): void {
    const fn = this.resolver;
    this.resolver = null;
    this.pending.set(null);
    fn?.(accepted);
  }
}
