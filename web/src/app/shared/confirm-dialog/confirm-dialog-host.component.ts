import { ChangeDetectionStrategy, Component, inject, viewChild } from '@angular/core';
import { ModalDialogComponent } from '../modal-dialog.component';
import { ConfirmDialogService } from './confirm-dialog.service';

/** Global confirmation modal host, mounted once at the application root (`App`). */
@Component({
  selector: 'sy-confirm-dialog-host',
  standalone: true,
  changeDetection: ChangeDetectionStrategy.OnPush,
  imports: [ModalDialogComponent],
  template: `
    @if (dialog.pending(); as req) {
      <app-modal-dialog
        labelledBy="sy-confirm-dialog-title"
        describedBy="sy-confirm-dialog-body"
        panelClass="w-full max-w-[420px] p-5"
        (close)="cancel()"
      >
        <h2 id="sy-confirm-dialog-title" class="fs-15 font-semibold text-[var(--sy-text)] m-0">{{ req.title }}</h2>
        <p id="sy-confirm-dialog-body" class="mt-2 mb-0 fs-13 leading-relaxed text-[var(--sy-text-secondary)]">
          {{ req.message }}
        </p>
        <div class="mt-5 flex justify-end gap-2">
          <button type="button" class="sy-btn" data-testid="confirm-dialog-cancel" autofocus (click)="cancel()">
            {{ req.cancelLabel }}
          </button>
          <button
            type="button"
            class="sy-btn"
            [class.sy-btn-danger]="req.danger"
            [class.sy-btn-primary]="!req.danger"
            data-testid="confirm-dialog-accept"
            (click)="accept()"
          >
            {{ req.confirmLabel }}
          </button>
        </div>
      </app-modal-dialog>
    }
  `,
})
export class ConfirmDialogHostComponent {
  readonly dialog = inject(ConfirmDialogService);
  private readonly modal = viewChild(ModalDialogComponent);

  cancel(): void {
    this.dialog.resolve(false);
  }

  accept(): void {
    // Release modal inertness immediately and suppress opener focus restoration so
    // callers can move focus right away (e.g., focusing the new-chat composer after delete).
    this.modal()?.dismissImmediate();
    this.dialog.resolve(true);
  }
}
