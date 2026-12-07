import { Portal } from '@solidjs/web';
import { For, Match, Show, Switch, createEffect, createMemo, createSignal } from 'solid-js';
import type { AgentImage } from '../../../core/models/agent-chat.models';
import type { TranscriptSource } from '../../../core/models/file-view.models';
import { useTranscriptHost } from '../../../shared/file-viewer/transcript-source';
import { Icon } from '../../../shared/Icon';

/** Builds the hub image URL for an AgentImage, or null when it cannot be fetched. */
export function chatImageUrl(
  src: TranscriptSource | null | undefined,
  img: AgentImage,
): string | null {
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

export interface ChatImagesProps {
  images: readonly AgentImage[];
  class?: string;
}

/**
 * Renders thumbnails for images an agent read or returned (SYR-5FQ0H), fetched through
 * the hub's bounded image endpoint, with click-to-enlarge and size-cap / error fallbacks.
 */
export function ChatImages(props: ChatImagesProps) {
  const host = useTranscriptHost();
  const [failed, setFailed] = createSignal<ReadonlySet<string>>(new Set());
  const [preview, setPreview] = createSignal<{ url: string; label: string } | null>(null);

  const entries = createMemo<ImageEntry[]>(() => {
    const src = host?.source();
    return props.images.map((img, i) => ({
      key: `${img.id || img.path || i}`,
      img,
      label: chatImageLabel(img),
      url: chatImageUrl(src, img),
      sizeText: formatBytes(img.size),
    }));
  });

  createEffect(
    () => preview() !== null,
    (open) => {
      if (!open || typeof document === 'undefined') return;
      const onKey = (ev: KeyboardEvent) => {
        if (ev.key === 'Escape') setPreview(null);
      };
      document.addEventListener('keydown', onKey);
      return () => document.removeEventListener('keydown', onKey);
    },
  );

  const markFailed = (key: string) => {
    setFailed((cur) => {
      const next = new Set(cur);
      next.add(key);
      return next;
    });
  };

  return (
    <>
      <div class={['flex flex-wrap items-start gap-2', props.class]} data-testid="chat-images">
        <For each={entries()} keyed={(e) => e.key}>
          {(e) => (
            <Switch
              fallback={
                <div
                  class="inline-flex items-center gap-1.5 rounded-[var(--sy-radius-md)] border border-[var(--sy-hairline)] bg-[var(--sy-surface-card)] px-2.5 py-1.5 fs-11 text-[var(--sy-text-muted)]"
                  data-testid="chat-image-unavailable"
                >
                  <Icon name="file" size={16} />
                  <span class="max-w-[220px] truncate">{e().label}</span>
                  <Show when={failed().has(e().key)}>
                    <span>· unavailable</span>
                  </Show>
                </div>
              }
            >
              <Match when={e().img.too_large}>
                <div
                  class="inline-flex items-center gap-1.5 rounded-[var(--sy-radius-md)] border border-[var(--sy-hairline)] bg-[var(--sy-surface-card)] px-2.5 py-1.5 fs-11 text-[var(--sy-text-muted)]"
                  data-testid="chat-image-too-large"
                >
                  <Icon name="file" size={16} />
                  <span class="max-w-[220px] truncate">{e().label}</span>
                  <span>
                    · too large to preview{e().sizeText ? ` (${e().sizeText})` : ''}
                  </span>
                </div>
              </Match>
              <Match when={e().url && !failed().has(e().key) ? e().url : undefined}>
                {(imgUrl) => (
                  <figure class="m-0 inline-flex flex-col gap-1 max-w-[320px]">
                    <button
                      type="button"
                      class="group relative block overflow-hidden rounded-[var(--sy-radius-md)] border border-[var(--sy-hairline)] bg-[var(--sy-surface-well)] p-0 cursor-zoom-in sy-focusable"
                      aria-label={`View ${e().label}`}
                      data-testid="chat-image-btn"
                      onClick={() => setPreview({ url: imgUrl(), label: e().label })}
                    >
                      <img
                        src={imgUrl()}
                        alt={e().label}
                        loading="lazy"
                        class="block max-h-48 max-w-full object-contain"
                        data-testid="chat-image-thumb"
                        onError={() => markFailed(e().key)}
                      />
                    </button>
                    <Show when={e().label !== 'image'}>
                      <figcaption class="max-w-[320px] truncate font-mono-ide fs-10.5 text-[var(--sy-text-muted)]">
                        {e().label}
                      </figcaption>
                    </Show>
                  </figure>
                )}
              </Match>
            </Switch>
          )}
        </For>
      </div>

      <Show when={preview()}>
        {(p) => (
          <Portal>
            <div
              class="fixed inset-0 z-50 flex items-center justify-center bg-black/80 p-6"
              role="dialog"
              aria-modal="true"
              aria-label={p().label}
              data-testid="chat-image-lightbox"
              onClick={() => setPreview(null)}
            >
              <div class="relative max-h-[90vh] max-w-[90vw]" onClick={(ev) => ev.stopPropagation()}>
                <button
                  type="button"
                  class="absolute -top-3 -right-3 inline-flex h-7 w-7 items-center justify-center rounded-full bg-[var(--sy-surface-2,#1c1d22)] border border-[var(--sy-hairline)] text-[var(--sy-text)] cursor-pointer sy-focusable"
                  aria-label="Close image preview"
                  onClick={() => setPreview(null)}
                >
                  <Icon name="x" size={13} />
                </button>
                <img
                  src={p().url}
                  alt={p().label}
                  class="block max-h-[85vh] max-w-[85vw] rounded-[var(--sy-radius-md)] object-contain bg-black/40"
                />
                <Show when={p().label !== 'image'}>
                  <div class="mt-2 text-center font-mono-ide fs-11 text-[#c9cbd2]">{p().label}</div>
                </Show>
              </div>
            </div>
          </Portal>
        )}
      </Show>
    </>
  );
}

export default ChatImages;
