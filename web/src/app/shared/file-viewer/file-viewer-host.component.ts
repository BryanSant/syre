import { ChangeDetectionStrategy, Component, inject } from '@angular/core';
import { ModalDialogComponent } from '../modal-dialog.component';
import { FileViewerComponent } from './file-viewer.component';
import { FileViewerService } from './file-viewer.service';

/** The file viewer dialog (SYR-YKPXR), mounted once for the app: Esc, the backdrop and Close dismiss it. */
@Component({
  selector: 'sy-file-viewer-host',
  standalone: true,
  changeDetection: ChangeDetectionStrategy.OnPush,
  imports: [ModalDialogComponent, FileViewerComponent],
  template: `
    @if (viewer.modal(); as req) {
      <app-modal-dialog
        [label]="'File ' + req.path"
        panelClass="flex flex-col w-[min(1200px,calc(100vw-2rem))] h-[min(860px,calc(100dvh-2rem))] overflow-hidden rounded-[var(--sy-radius-xl)] border border-[var(--sy-hairline)] bg-[var(--sy-surface-1)] shadow-[var(--sy-shadow-popover)]"
        (close)="viewer.close()"
      >
        <sy-file-viewer
          class="flex-1"
          [req]="req"
          data-testid="file-viewer-modal"
          (close)="viewer.close()"
          (dock)="viewer.dock(req)"
        />
      </app-modal-dialog>
    }
  `,
})
export class FileViewerHostComponent {
  readonly viewer = inject(FileViewerService);
}
