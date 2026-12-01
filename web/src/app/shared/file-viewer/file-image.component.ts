import {
  ChangeDetectionStrategy,
  Component,
  ElementRef,
  input,
  linkedSignal,
  viewChild,
} from '@angular/core';

@Component({
  selector: 'sy-file-image',
  changeDetection: ChangeDetectionStrategy.OnPush,
  host: { class: 'absolute inset-0 flex flex-col' },
  template: `
    <div class="flex gap-3 px-3 py-2 items-center justify-center" aria-label="Image zoom">
      <button
        type="button"
        (click)="adjust(1 / 1.25)"
        [disabled]="!naturalWidth() || zoom() === 0.001"
      >
        Zoom out
      </button>
      <button type="button" (click)="adjust(1.25)" [disabled]="!naturalWidth() || zoom() === 8">
        Zoom in
      </button>
      <button type="button" (click)="zoom.set(null)" [attr.aria-pressed]="zoom() === null">
        Fit
      </button>
      <button
        type="button"
        (click)="zoom.set(1)"
        [disabled]="!naturalWidth()"
        [attr.aria-pressed]="zoom() === 1"
      >
        Actual size
      </button>
      <span aria-live="polite">{{
        zoom() === null ? 'Fit' : (zoom()! * 100).toFixed(0) + '%'
      }}</span>
    </div>
    <div #viewport class="flex-1 min-h-0 overflow-auto">
      @if (!src()) {
        <p class="p-4 text-center" role="status">
          The image bytes were not recorded for this version.
        </p>
      } @else if (failed()) {
        <p class="p-4 text-center" role="status">The image could not be displayed.</p>
      } @else {
        <img
          class="block mx-auto"
          [src]="src()"
          [alt]="name()"
          [style.width.px]="zoom() === null ? null : naturalWidth() * zoom()!"
          [style.max-width]="zoom() === null ? '100%' : 'none'"
          [style.max-height]="zoom() === null ? '100%' : 'none'"
          (load)="naturalWidth.set(image.naturalWidth)"
          (error)="failed.set(true)"
          #image
        />
      }
    </div>
  `,
  styles: `
    button {
      padding: 0.25rem 0.5rem;
      border-radius: 0.25rem;
      color: var(--sy-text);
    }
    button:hover,
    button[aria-pressed='true'] {
      background: var(--sy-surface-2);
    }
    button:disabled {
      opacity: 0.5;
    }
    img {
      object-fit: contain;
    }
  `,
})
export class FileImageComponent {
  readonly src = input.required<string>();
  readonly name = input.required<string>();
  readonly zoom = linkedSignal(() => {
    this.src();
    return null as number | null;
  });
  readonly failed = linkedSignal(() => {
    this.src();
    return false;
  });
  readonly naturalWidth = linkedSignal(() => {
    this.src();
    return 0;
  });

  private readonly viewport = viewChild<ElementRef<HTMLElement>>('viewport');
  private readonly image = viewChild<ElementRef<HTMLImageElement>>('image');

  adjust(factor: number): void {
    const viewport = this.viewport()?.nativeElement;
    const image = this.image()?.nativeElement;
    if (!viewport || !image?.naturalHeight) return;
    const fit = Math.min(
      1,
      viewport.clientWidth / image.naturalWidth,
      viewport.clientHeight / image.naturalHeight,
    );
    this.zoom.update((value) => Math.min(8, Math.max(0.001, (value ?? fit) * factor)));
  }
}
