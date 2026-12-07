import { Match, Switch, createEffect, createSignal } from 'solid-js';

export interface FileImageProps {
  src: string;
  name: string;
  class?: string;
}

/**
 * Image viewer with zoom out/in, Fit, and Actual size controls.
 */
export function FileImage(props: FileImageProps) {
  const [zoom, setZoom] = createSignal<number | null>(null);
  const [failed, setFailed] = createSignal(false);
  const [naturalWidth, setNaturalWidth] = createSignal(0);

  let viewportEl: HTMLDivElement | undefined;
  let imageEl: HTMLImageElement | undefined;

  // Reset zoom and load status whenever `src` changes.
  createEffect(
    () => props.src,
    () => {
      setZoom(null);
      setFailed(false);
      setNaturalWidth(0);
    },
  );

  const adjust = (factor: number) => {
    const viewport = viewportEl;
    const image = imageEl;
    if (!viewport || !image?.naturalHeight) return;
    const fit = Math.min(
      1,
      viewport.clientWidth / image.naturalWidth,
      viewport.clientHeight / image.naturalHeight,
    );
    setZoom((value) => Math.min(8, Math.max(0.001, (value ?? fit) * factor)));
  };

  const imgWidthPx = () => {
    const z = zoom();
    return z === null ? undefined : `${naturalWidth() * z}px`;
  };

  return (
    <div class={['absolute inset-0 flex flex-col', props.class]}>
      <div class="flex gap-3 px-3 py-2 items-center justify-center" aria-label="Image zoom">
        <button
          type="button"
          class="px-2 py-1 rounded text-[var(--sy-text)] hover:bg-[var(--sy-surface-2)] disabled:opacity-50 cursor-pointer disabled:cursor-default"
          onClick={() => adjust(1 / 1.25)}
          disabled={!naturalWidth() || zoom() === 0.001}
        >
          Zoom out
        </button>
        <button
          type="button"
          class="px-2 py-1 rounded text-[var(--sy-text)] hover:bg-[var(--sy-surface-2)] disabled:opacity-50 cursor-pointer disabled:cursor-default"
          onClick={() => adjust(1.25)}
          disabled={!naturalWidth() || zoom() === 8}
        >
          Zoom in
        </button>
        <button
          type="button"
          class={[
            'px-2 py-1 rounded text-[var(--sy-text)] hover:bg-[var(--sy-surface-2)] cursor-pointer',
            { 'bg-[var(--sy-surface-2)]': zoom() === null },
          ]}
          onClick={() => setZoom(null)}
          aria-pressed={zoom() === null ? 'true' : 'false'}
        >
          Fit
        </button>
        <button
          type="button"
          class={[
            'px-2 py-1 rounded text-[var(--sy-text)] hover:bg-[var(--sy-surface-2)] disabled:opacity-50 cursor-pointer disabled:cursor-default',
            { 'bg-[var(--sy-surface-2)]': zoom() === 1 },
          ]}
          onClick={() => setZoom(1)}
          disabled={!naturalWidth()}
          aria-pressed={zoom() === 1 ? 'true' : 'false'}
        >
          Actual size
        </button>
        <span aria-live="polite" class="fs-12 text-[var(--sy-text-secondary)]">
          {zoom() === null ? 'Fit' : `${(zoom()! * 100).toFixed(0)}%`}
        </span>
      </div>

      <div
        ref={(el) => {
          viewportEl = el;
        }}
        class="flex-1 min-h-0 overflow-auto"
      >
        <Switch
          fallback={
            <img
              ref={(el) => {
                imageEl = el;
              }}
              class="block mx-auto object-contain"
              src={props.src}
              alt={props.name}
              style={{
                width: imgWidthPx(),
                'max-width': zoom() === null ? '100%' : 'none',
                'max-height': zoom() === null ? '100%' : 'none',
              }}
              onLoad={(ev) => setNaturalWidth(ev.currentTarget.naturalWidth)}
              onError={() => setFailed(true)}
            />
          }
        >
          <Match when={!props.src}>
            <p class="p-4 text-center" role="status">
              The image bytes were not recorded for this version.
            </p>
          </Match>
          <Match when={failed()}>
            <p class="p-4 text-center" role="status">
              The image could not be displayed.
            </p>
          </Match>
        </Switch>
      </div>
    </div>
  );
}

export default FileImage;
