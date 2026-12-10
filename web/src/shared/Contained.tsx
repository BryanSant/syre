import { Errored, Show, onCleanup, type Component } from 'solid-js';
import type { JSX } from '@solidjs/web';
import { useApp } from '../core/app-context';
import { isChunkLoadError } from '../core/services/app-update.service';
import { errorText } from './error-text';

/**
 * How long after each failure in a row the part is rendered again by itself. The first
 * wait shows nothing: a part fed live data usually draws again with the next update, and
 * a notice that comes and goes in a second is worse than a short gap. After the last,
 * the notice stays until Retry.
 */
export const RETRY_DELAYS_MS: readonly number[] = [1_000, 4_000, 15_000];

/** A part that has drawn for this long has recovered: its next failure starts over. */
export const SETTLED_MS = 60_000;

interface ContainedProps {
  /** What failed, for the message ("The Plan view", "This dialog", "This message"). */
  name: string;
  /** A one-line notice (transcript rows, list rows, a footer's part) instead of a block. */
  inline?: boolean;
  /** The notice's element when its parent takes only list items. */
  as?: 'li';
  children: JSX.Element;
}

/**
 * An error boundary around one part of the app (a view, a dialog, a transcript row), so a
 * render error there blanks only that part: the rest keeps working. The part is rendered
 * again by itself (RETRY_DELAYS_MS), and Retry does it at once. The notice says what
 * failed in plain words; the error's own text, which is for whoever fixes it, sits behind
 * Details, in the console, and in the hub's log (ClientErrorService). A lazy chunk of an
 * older build (the hub was upgraded) reloads into the new one.
 */
export function Contained(props: ContainedProps) {
  const app = useApp();
  let failures = 0;
  let failedAt = 0;
  let timer: ReturnType<typeof setTimeout> | undefined;
  onCleanup(() => clearTimeout(timer));
  return (
    <Errored
      fallback={(err, reset) => {
        const e = err();
        clearTimeout(timer);
        const stale = isChunkLoadError(e);
        if (stale) queueMicrotask(() => app.appUpdate.chunkFailed());
        console.error(`${props.name} failed to render`, e);
        app.clientErrors.report(props.name, e);

        const now = Date.now();
        if (now - failedAt > SETTLED_MS) failures = 0;
        failedAt = now;
        // Rendering an older build's missing chunk again cannot work: the page reloads.
        const delay = stale ? undefined : RETRY_DELAYS_MS[failures];
        const quiet = failures === 0 && delay !== undefined;
        failures++;
        if (delay !== undefined) timer = setTimeout(reset, delay);
        const retry = () => {
          clearTimeout(timer);
          reset();
        };

        const message = errorText(e, String(e));
        const notice = quiet ? (
          <span hidden data-testid="contained-retrying" />
        ) : (
          <div
            role="alert"
            data-testid="contained-error"
            class={[
              'text-[var(--sy-red)] fs-12',
              props.inline
                ? 'flex items-center gap-2 py-1'
                : 'm-3 flex flex-col items-start gap-2 rounded-[var(--sy-radius-md)] bg-[var(--sy-red-soft)] px-3 py-2.5',
            ]}
          >
            <span>{props.name} hit an error and can't be shown.</span>
            <button type="button" class="sy-btn sy-btn-sm" onClick={retry}>
              Retry
            </button>
            <Show when={!props.inline && message}>
              <details class="fs-11.5 text-[var(--sy-text-muted)]" data-testid="contained-error-details">
                <summary class="cursor-pointer select-none">Details</summary>
                <span class="break-words">{message}</span>
              </details>
            </Show>
          </div>
        );
        return props.as === 'li' ? <li class="list-none">{notice}</li> : notice;
      }}
    >
      {props.children}
    </Errored>
  );
}

/** A route component wrapped in its own boundary (one per view). */
export function contained<P extends object>(name: string, Comp: Component<P>): Component<P> {
  return (props: P) => (
    <Contained name={name}>
      <Comp {...props} />
    </Contained>
  );
}
