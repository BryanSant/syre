import { ChangeDetectionStrategy, Component, effect, inject, signal, untracked } from '@angular/core';
import type { FileViewRequest } from '../file-viewer/file-view-model';
import { FileViewerService } from '../file-viewer/file-viewer.service';
import { IconComponent } from '../icon.component';
import { ToastItem, ToastService } from './toast.service';

/**
 * Global toast host (SYR-3HRV2). Renders above every mode on desktop, browser and phone;
 * a saved-session toast links directly to the saved file in the built-in Monaco viewer.
 */
@Component({
  selector: 'sy-toast-host',
  standalone: true,
  changeDetection: ChangeDetectionStrategy.OnPush,
  imports: [IconComponent],
  template: `
    @if (toast.current(); as t) {
      <div
        role="status"
        aria-live="polite"
        animate.enter="sy-toast-enter"
        animate.leave="sy-toast-leave"
        [attr.data-testid]="t.savedSession ? 'session-saved-toast' : 'toast'"
        class="fixed bottom-4 left-3 right-3 sm:left-auto sm:right-4 sm:w-[min(28rem,calc(100vw-2rem))] z-50 flex items-start gap-2.5 rounded-[var(--sy-radius-lg)] border px-3.5 py-2.5 shadow-[var(--sy-shadow-popover)]"
        [class.bg-[var(--sy-surface-3)]]="t.kind === 'success'"
        [class.border-[var(--sy-hairline)]]="t.kind === 'success'"
        [class.bg-[#2a1a1c]]="t.kind === 'error'"
        [class.border-[#5c2b30]]="t.kind === 'error'"
      >
        <span
          class="mt-0.5 shrink-0"
          [class.text-[var(--sy-green)]]="t.kind === 'success'"
          [class.text-[var(--sy-red)]]="t.kind === 'error'"
        >
          <app-icon [name]="t.kind === 'success' ? 'check-circle' : 'alert'" [size]="15" />
        </span>
        <div class="min-w-0 flex-1">
          <div class="fs-12.5 font-medium text-[var(--sy-text)]" data-testid="toast-title">
            {{ t.title }}
          </div>
          @if (t.savedSession; as saved) {
            <button
              type="button"
              class="mt-0.5 block max-w-full text-left font-mono-ide fs-11.5 text-[var(--sy-blue)] hover:opacity-80 underline decoration-dotted break-all bg-transparent border-0 p-0 cursor-pointer"
              data-testid="toast-open-file"
              (click)="openSaved(t)"
            >
              {{ saved.path }}
            </button>
            @if (editorOk()) {
              <button
                type="button"
                class="sy-btn sy-btn-sm sy-btn-soft mt-1.5"
                data-testid="toast-open-editor"
                (click)="openEditor(t)"
              >
                <app-icon name="edit" [size]="12" /> Open in editor
              </button>
            }
          } @else if (t.detail) {
            <div class="mt-0.5 fs-11.5 text-[var(--sy-text-secondary)] break-words" data-testid="toast-detail">
              {{ t.detail }}
            </div>
          }
        </div>
        <button
          type="button"
          class="sy-icon-btn sy-icon-btn-sm shrink-0 -mr-1 -mt-0.5"
          aria-label="Dismiss"
          data-testid="toast-dismiss"
          (click)="toast.dismiss()"
        >
          <app-icon name="x" [size]="12" />
        </button>
      </div>
    }
  `,
})
export class ToastHostComponent {
  readonly toast = inject(ToastService);
  private readonly viewer = inject(FileViewerService);

  /** The Session saved toast offers Open in editor when the hub says this browser may (SYR-KQNW8). */
  readonly editorOk = signal(false);

  constructor() {
    effect(() => {
      const saved = this.toast.current()?.savedSession;
      untracked(() => {
        this.editorOk.set(false);
        if (!saved) return;
        void this.viewer.editorAvailable(savedRequest(saved)).then((ok) => {
          if (this.toast.current()?.savedSession === saved) this.editorOk.set(ok);
        });
      });
    });
  }

  openEditor(t: ToastItem): void {
    const saved = t.savedSession;
    if (!saved) return;
    this.viewer.openInEditor(savedRequest(saved), saved.path).then(
      (note) => (note ? this.toast.showInfo(note) : this.toast.dismiss()),
      (err: unknown) =>
        this.toast.showError('Could not open the editor', err instanceof Error ? err.message : undefined),
    );
  }

  openSaved(t: ToastItem): void {
    const saved = t.savedSession;
    if (!saved) return;
    this.toast.dismiss();
    this.viewer.open(savedRequest(saved));
  }
}

function savedRequest(saved: { path: string; filename: string }): FileViewRequest {
  return { source: null, path: saved.path, mode: 'file', savedSession: saved.filename };
}
