import { toast, type ExternalToast } from 'solid-sonner';
import type { SaveSessionResult } from '../../core/models/file-view.models';
import { writableSignal } from '../../core/state/orchestrator.store';

export type ToastKind = 'success' | 'error' | 'info' | 'warn';

export interface ToastItem {
  id: number;
  kind: ToastKind;
  title: string;
  detail?: string;
  savedSession?: { path: string; filename: string };
}

/**
 * Global toast service backed by `solid-sonner` (swipeable, accessible toasts mounted once
 * in the app shell), preserving the lightweight Syre `ToastService` API.
 */
export class ToastService {
  readonly current = writableSignal<ToastItem | null>(null);
  private nextId = 0;
  private activeId = 0;
  private activeSonnerId: string | number | null = null;

  show(title: string, detail?: string, durationMs = 6000): void {
    this.emit({ kind: 'info', title, detail }, durationMs, 'default');
  }

  info(title: string, detail?: string, durationMs = 6000): void {
    this.emit({ kind: 'info', title, detail }, durationMs, 'info');
  }

  success(title: string, detail?: string, durationMs = 6000): void {
    this.emit({ kind: 'success', title, detail }, durationMs, 'success');
  }

  warn(title: string, detail?: string, durationMs = 6000): void {
    this.emit({ kind: 'warn', title, detail }, durationMs, 'warning');
  }

  error(title: string, detail?: string, durationMs = 6000): void {
    this.emit({ kind: 'error', title, detail }, durationMs, 'error');
  }

  showSessionSaved(res: SaveSessionResult): void {
    const id = ++this.nextId;
    this.activeId = id;
    this.activeSonnerId = null;
    this.current.set({
      id,
      kind: 'success',
      title: res.updated ? 'Session saved (updated)' : 'Session saved',
      detail: res.path,
      savedSession: { path: res.path, filename: res.filename },
    });
    setTimeout(() => {
      if (this.activeId === id) {
        this.activeId = 0;
        this.current.set(null);
      }
    }, 8000);
  }

  /** A passing note (how a file opened in the editor). */
  showInfo(title: string, detail?: string): void {
    this.emit({ kind: 'success', title, detail }, 6000, 'info');
  }

  showError(title: string, detail?: string): void {
    this.emit({ kind: 'error', title, detail }, 6000, 'error');
  }

  dismiss(): void {
    const sid = this.activeSonnerId;
    this.activeSonnerId = null;
    this.activeId = 0;
    this.current.set(null);
    if (sid !== null) {
      toast.dismiss(sid);
    } else {
      toast.dismiss();
    }
  }

  private emit(
    item: Omit<ToastItem, 'id'>,
    durationMs: number,
    variant: 'default' | 'info' | 'success' | 'warning' | 'error',
  ): void {
    const id = ++this.nextId;
    this.activeId = id;
    this.current.set({ ...item, id });

    const clearIfCurrent = () => {
      if (this.activeId === id) {
        this.activeId = 0;
        this.activeSonnerId = null;
        this.current.set(null);
      }
    };

    const opts: ExternalToast = {
      description: item.detail,
      duration: durationMs,
      onDismiss: clearIfCurrent,
      onAutoClose: clearIfCurrent,
    };

    switch (variant) {
      case 'success':
        this.activeSonnerId = toast.success(item.title, opts);
        break;
      case 'info':
        this.activeSonnerId = toast.info(item.title, opts);
        break;
      case 'warning':
        this.activeSonnerId = toast.warning(item.title, opts);
        break;
      case 'error':
        this.activeSonnerId = toast.error(item.title, opts);
        break;
      default:
        this.activeSonnerId = toast(item.title, opts);
        break;
    }
  }
}
