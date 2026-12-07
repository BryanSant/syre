import { Show, createEffect, createSignal } from 'solid-js';
import { useApp } from '../../core/app-context';
import type { FileViewRequest } from '../file-viewer/file-view-model';
import { Icon } from '../Icon';
import type { ToastItem } from './toast.service';

function savedRequest(saved: { path: string; filename: string }): FileViewRequest {
  return { source: null, path: saved.path, mode: 'file', savedSession: saved.filename };
}

/**
 * Rich saved-session toast overlay (links directly to the saved file in Shiki FileViewer
 * and offers Open in editor). Standard notifications continue through `solid-sonner`.
 */
export function ToastHost() {
  const app = useApp();
  const [editorOk, setEditorOk] = createSignal(false);

  createEffect(
    () => app.toast.current()?.savedSession,
    (saved) => {
      setEditorOk(false);
      if (!saved) return;
      void app.fileViewer.editorAvailable(savedRequest(saved)).then((ok) => {
        if (app.toast.current()?.savedSession === saved) setEditorOk(ok);
      });
    },
  );

  function openSaved(item: ToastItem) {
    const saved = item.savedSession;
    if (!saved) return;
    app.toast.dismiss();
    app.fileViewer.open(savedRequest(saved));
  }

  function openEditor(item: ToastItem) {
    const saved = item.savedSession;
    if (!saved) return;
    void app.fileViewer.openInEditor(savedRequest(saved), saved.path).then(
      (note) => (note ? app.toast.showInfo(note) : app.toast.dismiss()),
      (err: unknown) =>
        app.toast.showError('Could not open the editor', err instanceof Error ? err.message : undefined),
    );
  }

  return (
    <Show when={app.toast.current()?.savedSession ? app.toast.current() : null}>
      {(item) => (
        <div
          role="status"
          aria-live="polite"
          data-testid="session-saved-toast"
          class="fixed right-3 bottom-4 left-3 z-50 flex items-start gap-2.5 rounded-[var(--sy-radius-lg)] border border-[var(--sy-hairline)] bg-[var(--sy-surface-3)] px-3.5 py-2.5 shadow-[var(--sy-shadow-popover)] sm:right-4 sm:left-auto sm:w-[min(28rem,calc(100vw-2rem))]"
        >
          <span class="mt-0.5 shrink-0 text-[var(--sy-green)]">
            <Icon name="check-circle" size={15} />
          </span>
          <div class="min-w-0 flex-1">
            <div class="fs-12.5 font-medium text-[var(--sy-text)]" data-testid="toast-title">
              {item().title}
            </div>
            <Show when={item().savedSession}>
              {(saved) => (
                <>
                  <button
                    type="button"
                    class="mt-0.5 block max-w-full cursor-pointer break-all border-0 bg-transparent p-0 text-left font-mono-ide fs-11.5 text-[var(--sy-blue)] underline decoration-dotted hover:opacity-80"
                    data-testid="toast-open-file"
                    onClick={() => openSaved(item())}
                  >
                    {saved().path}
                  </button>
                  <Show when={editorOk()}>
                    <button
                      type="button"
                      class="sy-btn sy-btn-sm sy-btn-soft mt-1.5"
                      data-testid="toast-open-editor"
                      onClick={() => openEditor(item())}
                    >
                      <Icon name="edit" size={12} /> Open in editor
                    </button>
                  </Show>
                </>
              )}
            </Show>
          </div>
          <button
            type="button"
            class="sy-icon-btn sy-icon-btn-sm -mt-0.5 -mr-1 shrink-0"
            aria-label="Dismiss"
            data-testid="toast-dismiss"
            onClick={() => app.toast.dismiss()}
          >
            <Icon name="x" size={12} />
          </button>
        </div>
      )}
    </Show>
  );
}
