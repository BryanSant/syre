import { ChangeDetectionStrategy, Component, computed, inject, input, signal } from '@angular/core';
import { AgentImage } from '../../../core/models/agent-chat.models';
import type { TranscriptSource } from '../../../core/models/file-view.models';
import { TRANSCRIPT_HOST } from '../../../shared/file-viewer/transcript-source';
import { IconComponent } from '../../../shared/icon.component';

/** Builds the hub image URL for an AgentImage, or null when it cannot be fetched. */
export function chatImageUrl(src: TranscriptSource | null | undefined, img: AgentImage): string | null {
  if (!src || img.too_large) return null;
  const base = `/api/${src.scope}/${encodeURIComponent(src.id)}/image`;
  if (img.id) return `${base}?id=${encodeURIComponent(img.id)}`;
  if (img.path) return `${base}?path=${encodeURIComponent(img.path)}`;
  return null;
}

/** Readable label for an image reference (its name, path basename, or "image"). */
export function chatImageLabel(img: AgentImage): string {
  if (img.name) return img.name;
  if (img.path) return img.path.replace(/\\/g, '/').split('/').pop() || img.path;
  return 'image';
}

function formatBytes(n: number | undefined): string {
  if (!n || n <= 0) return '';
  if (n >= 1024 * 1024) return `${(n / (1024 * 1024)).toFixed(1)} MB`;
  if (n >= 1024) return `${Math.round(n / 1024)} KB`;
  return `${n} B`;
}

interface ImageEntry {
  key: string;
  img: AgentImage;
  label: string;
  url: string | null;
  sizeText: string;
}

/**
 * Renders thumbnails for images an agent read or returned (SYR-5FQ0H), fetched through
 * the hub's bounded image endpoint, with click-to-enlarge and size-cap / error fallbacks.
 */
@Component({
  selector: 'sy-chat-images',
  standalone: true,
  changeDetection: ChangeDetectionStrategy.OnPush,
  imports: [IconComponent],
  host: {
    '(document:keydown.escape)': 'preview.set(null)',
  },
  template: `
    <div class="flex flex-wrap items-start gap-2" data-testid="chat-images">
      @for (e of entries(); track e.key) {
        @if (e.img.too_large) {
          <div
            class="inline-flex items-center gap-1.5 rounded-[var(--sy-radius-md)] border border-[var(--sy-hairline)] bg-[var(--sy-surface-card)] px-2.5 py-1.5 fs-11 text-[var(--sy-text-muted)]"
            data-testid="chat-image-too-large"
          >
            <app-icon name="file" [size]="16" />
            <span class="max-w-[220px] truncate">{{ e.label }}</span>
            <span>· too large to preview{{ e.sizeText ? ' (' + e.sizeText + ')' : '' }}</span>
          </div>
        } @else if (e.url && !failed().has(e.key)) {
          <figure class="m-0 inline-flex flex-col gap-1 max-w-[320px]">
            <button
              type="button"
              class="group relative block overflow-hidden rounded-[var(--sy-radius-md)] border border-[var(--sy-hairline)] bg-[var(--sy-surface-well)] p-0 cursor-zoom-in sy-focusable"
              [attr.aria-label]="'View ' + e.label"
              data-testid="chat-image-btn"
              (click)="preview.set({ url: e.url!, label: e.label })"
            >
              <img
                [src]="e.url"
                [alt]="e.label"
                loading="lazy"
                class="block max-h-48 max-w-full object-contain"
                data-testid="chat-image-thumb"
                (error)="markFailed(e.key)"
              />
            </button>
            @if (e.label !== 'image') {
              <figcaption class="max-w-[320px] truncate font-mono-ide fs-10.5 text-[var(--sy-text-muted)]">
                {{ e.label }}
              </figcaption>
            }
          </figure>
        } @else {
          <div
            class="inline-flex items-center gap-1.5 rounded-[var(--sy-radius-md)] border border-[var(--sy-hairline)] bg-[var(--sy-surface-card)] px-2.5 py-1.5 fs-11 text-[var(--sy-text-muted)]"
            data-testid="chat-image-unavailable"
          >
            <app-icon name="file" [size]="16" />
            <span class="max-w-[220px] truncate">{{ e.label }}</span>
            @if (failed().has(e.key)) {
              <span>· unavailable</span>
            }
          </div>
        }
      }
    </div>

    @if (preview(); as p) {
      <div
        class="fixed inset-0 z-50 flex items-center justify-center bg-black/80 p-6"
        role="dialog"
        aria-modal="true"
        [attr.aria-label]="p.label"
        data-testid="chat-image-lightbox"
        (click)="preview.set(null)"
      >
        <div class="relative max-h-[90vh] max-w-[90vw]" (click)="$event.stopPropagation()">
          <button
            type="button"
            class="absolute -top-3 -right-3 inline-flex h-7 w-7 items-center justify-center rounded-full bg-[var(--sy-surface-2,#1c1d22)] border border-[var(--sy-hairline)] text-[var(--sy-text)] cursor-pointer sy-focusable"
            aria-label="Close image preview"
            (click)="preview.set(null)"
          >
            <app-icon name="x" [size]="13" />
          </button>
          <img [src]="p.url" [alt]="p.label" class="block max-h-[85vh] max-w-[85vw] rounded-[var(--sy-radius-md)] object-contain bg-black/40" />
          @if (p.label !== 'image') {
            <div class="mt-2 text-center font-mono-ide fs-11 text-[#c9cbd2]">{{ p.label }}</div>
          }
        </div>
      </div>
    }
  `,
})
export class ChatImagesComponent {
  private readonly host = inject(TRANSCRIPT_HOST, { optional: true });
  readonly images = input.required<AgentImage[]>();
  readonly failed = signal<Set<string>>(new Set());
  readonly preview = signal<{ url: string; label: string } | null>(null);

  readonly entries = computed<ImageEntry[]>(() => {
    const src = this.host?.source();
    return this.images().map((img, i) => ({
      key: `${img.id || img.path || i}`,
      img,
      label: chatImageLabel(img),
      url: chatImageUrl(src, img),
      sizeText: formatBytes(img.size),
    }));
  });

  markFailed(key: string): void {
    const next = new Set(this.failed());
    next.add(key);
    this.failed.set(next);
  }
}
