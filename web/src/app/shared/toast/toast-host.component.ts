import { ChangeDetectionStrategy, Component, inject } from '@angular/core';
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
        [attr.data-testid]="t.savedSession ? 'session-saved-toast' : 'toast'"
        class="fixed bottom-4 left-3 right-3 sm:left-auto sm:right-4 sm:w-[min(28rem,calc(100vw-2rem))] z-50 flex items-start gap-2.5 rounded-[var(--sy-radius-lg)] border px-3.5 py-2.5 shadow-[var(--sy-shadow-popover)]"
        [class.bg-[var(--sy-surface-3)]]="t.kind === 'success'"
        [class.border-[var(--sy-hairline)]]="t.kind === 'success'"
        [class.bg-[#2a1a1c]]="t.kind === 'error'"
        [class.border-[#5c2b30]]="t.kind === 'error'"
      >
        <span
          class="mt-0.5 shrink-0"
          [class.text-[#6dd39b]]="t.kind === 'success'"
          [class.text-[#f3a5a5]]="t.kind === 'error'"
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
              class="mt-0.5 block max-w-full text-left font-mono-ide fs-11.5 text-[#7aa8e8] hover:text-[#9ec2f5] underline decoration-dotted break-all bg-transparent border-0 p-0 cursor-pointer"
              data-testid="toast-open-file"
              (click)="openSaved(t)"
            >
              {{ saved.path }}
            </button>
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

  openSaved(t: ToastItem): void {
    const saved = t.savedSession;
    if (!saved) return;
    this.toast.dismiss();
    this.viewer.open({
      source: null,
      path: saved.path,
      mode: 'file',
      savedSession: saved.filename,
    });
  }
}
