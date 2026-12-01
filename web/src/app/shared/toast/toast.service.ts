import { Injectable, signal } from '@angular/core';
import type { SaveSessionResult } from '../../core/models/file-view.models';

export interface ToastItem {
  id: number;
  kind: 'success' | 'error';
  title: string;
  detail?: string;
  savedSession?: { path: string; filename: string };
}

/**
 * Lightweight global toast queue (SYR-3HRV2). Mounted once in WorkspaceRootComponent so
 * toasts appear identically on desktop, browser and phone across every mode.
 */
@Injectable({ providedIn: 'root' })
export class ToastService {
  readonly current = signal<ToastItem | null>(null);
  private nextId = 0;
  private timer: ReturnType<typeof setTimeout> | null = null;

  showSessionSaved(res: SaveSessionResult): void {
    this.show(
      {
        kind: 'success',
        title: res.updated ? 'Session saved (updated)' : 'Session saved',
        detail: res.path,
        savedSession: { path: res.path, filename: res.filename },
      },
      8000,
    );
  }

  /** A passing note (how a file opened in the editor). */
  showInfo(title: string, detail?: string): void {
    this.show({ kind: 'success', title, detail }, 6000);
  }

  showError(title: string, detail?: string): void {
    this.show({ kind: 'error', title, detail }, 6000);
  }

  dismiss(): void {
    if (this.timer) {
      clearTimeout(this.timer);
      this.timer = null;
    }
    this.current.set(null);
  }

  private show(item: Omit<ToastItem, 'id'>, durationMs: number): void {
    if (this.timer) clearTimeout(this.timer);
    const id = ++this.nextId;
    this.current.set({ ...item, id });
    this.timer = setTimeout(() => {
      if (this.current()?.id === id) {
        this.current.set(null);
        this.timer = null;
      }
    }, durationMs);
  }
}
