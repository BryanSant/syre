import {
  ChangeDetectionStrategy,
  Component,
  ElementRef,
  OnDestroy,
  afterNextRender,
  input,
  output,
  viewChild,
} from '@angular/core';

const FOCUSABLE = ':is(a[href], button, input:not([type="hidden"]), select, textarea, [tabindex], [contenteditable="true"]):not(:disabled):not([tabindex="-1"])';

/**
 * Accessible modal shell built on the native <dialog> element.
 *
 * `showModal()` gives dialog semantics, aria-modal behaviour and a focus trap (the
 * rest of the page becomes inert). Initial focus goes to an explicit target or
 * the first available control outside the dialog header. On close, focus returns
 * to the opener. Escape and backdrop clicks emit `close`.
 */
@Component({
  selector: 'app-modal-dialog',
  standalone: true,
  changeDetection: ChangeDetectionStrategy.OnPush,
  template: `
    <dialog
      #dialog
      class="sy-dialog"
      animate.leave="sy-dialog-leaving"
      aria-modal="true"
      [attr.aria-labelledby]="labelledBy() || null"
      [attr.aria-label]="label() || null"
      [attr.aria-describedby]="describedBy() || null"
      (cancel)="onCancel($event)"
    >
      <!-- The backdrop scrolls: a panel taller than the viewport (a phone, a short window)
           starts at the top and scrolls instead of being cut off at both ends. my-auto
           centers it while it fits. -->
      <div
        class="sy-backdrop fixed inset-0 flex justify-center items-start overflow-y-auto px-4 py-4"
        [class.pt-[12vh]]="align() === 'top'"
        (click)="close.emit()"
      >
        <div #panel tabindex="-1" [class]="'sy-modal ' + (align() === 'center' ? 'my-auto ' : '') + panelClass()" (click)="$event.stopPropagation()">
          <ng-content />
        </div>
      </div>
    </dialog>
  `,
})
export class ModalDialogComponent implements OnDestroy {
  /** id of the element that names the dialog (usually its heading). */
  readonly labelledBy = input<string>('');
  /** Accessible name when there is no visible heading. */
  readonly label = input<string>('');
  readonly describedBy = input<string>('');
  /** Classes for the visible panel (size, colours, padding). */
  readonly panelClass = input<string>('');
  readonly align = input<'center' | 'top'>('center');

  readonly close = output<void>();

  private readonly dialogRef = viewChild.required<ElementRef<HTMLDialogElement>>('dialog');
  private readonly panelRef = viewChild.required<ElementRef<HTMLElement>>('panel');
  private readonly previouslyFocused: HTMLElement | null =
    typeof document !== 'undefined' && document.activeElement instanceof HTMLElement
      ? document.activeElement
      : null;
  private skipRestore = false;

  constructor() {
    afterNextRender(() => {
      const dialog = this.dialogRef().nativeElement;
      const panel = this.panelRef().nativeElement;
      if (typeof dialog.showModal === 'function') {
        if (!dialog.open) {
          // Give native dialog opening a safe target before checking body visibility.
          panel.setAttribute('autofocus', '');
          try {
            dialog.showModal();
          } finally {
            panel.removeAttribute('autofocus');
          }
        }
      } else {
        dialog.setAttribute('open', '');
      }
      this.focusInitial(panel);
    });
  }

  onCancel(ev: Event): void {
    // Keep the element mounted until the parent removes us (so focus restore runs once).
    ev.preventDefault();
    this.close.emit();
  }

  private focusInitial(panel: HTMLElement): void {
    for (const selector of ['[autofocus], [data-dialog-focus]', FOCUSABLE]) {
      for (const target of panel.querySelectorAll<HTMLElement>(selector)) {
        // Only the dialog's own header counts: a dialog opened from the page banner (a
        // <header>, e.g. Pause all) sits inside it.
        const skip = target.closest('header, [data-dialog-header], [hidden], [inert]');
        if ((skip && panel.contains(skip)) || target.matches(':disabled')) continue;
        if (target.checkVisibility?.({ visibilityProperty: true }) === false) continue;
        target.focus({ preventScroll: true });
        if (panel.ownerDocument.activeElement === target) return;
      }
    }
    panel.focus({ preventScroll: true });
  }

  /** Closes the native <dialog> immediately without restoring focus, releasing modal inertness right away. */
  dismissImmediate(): void {
    const dialog = this.dialogRef().nativeElement;
    if (dialog.open && typeof dialog.close === 'function') dialog.close();
    this.skipRestore = true;
  }

  ngOnDestroy(): void {
    const dialog = this.dialogRef().nativeElement;
    const finish = () => {
      if (dialog.open && typeof dialog.close === 'function') dialog.close();
      const prev = this.previouslyFocused;
      if (!this.skipRestore && prev && prev.isConnected) {
        prev.focus({ preventScroll: true });
      }
    };
    const anim = typeof getComputedStyle === 'function' ? getComputedStyle(dialog).animationName : '';
    if (dialog.open && anim && anim !== 'none') {
      let done = false;
      const runOnce = () => {
        if (done) return;
        done = true;
        finish();
      };
      dialog.addEventListener('animationend', runOnce, { once: true });
      setTimeout(runOnce, 200);
    } else {
      finish();
    }
  }
}
