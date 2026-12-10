import { Errored, Show, type Component } from 'solid-js';
import type { JSX } from '@solidjs/web';
import { useApp } from '../core/app-context';
import { isChunkLoadError } from '../core/services/app-update.service';
import { errorText } from './error-text';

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
 * render error there blanks only that part: the rest keeps working, and Retry renders it
 * again. The notice says what failed in plain words; the error's own text, which is for
 * whoever fixes it, sits behind Details (and in the console). A lazy chunk of an older
 * build (the hub was upgraded) reloads into the new one.
 */
export function Contained(props: ContainedProps) {
  const app = useApp();
  return (
    <Errored
      fallback={(err, reset) => {
        const e = err();
        if (isChunkLoadError(e)) queueMicrotask(() => app.appUpdate.chunkFailed());
        console.error(`${props.name} failed to render`, e);
        const message = errorText(e, String(e));
        const notice = (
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
            <button type="button" class="sy-btn sy-btn-sm" onClick={reset}>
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
