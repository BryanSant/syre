import { Show, createSignal } from 'solid-js';
import { useApp } from '../../core/app-context';
import { ModalDialog } from '../ModalDialog';

/** Global confirmation modal host, mounted once at the application root. */
export function ConfirmDialogHost() {
  const app = useApp();
  /** Accepted: the caller moves focus on (e.g. to the composer after a delete). */
  const [accepted, setAccepted] = createSignal(false);

  const cancel = () => {
    setAccepted(false);
    app.confirmDialog.resolve(false);
  };

  const accept = () => {
    setAccepted(true);
    app.confirmDialog.resolve(true);
  };

  return (
    <ModalDialog
      open={app.confirmDialog.pending() !== null}
      onOpenChange={(next) => {
        if (!next) cancel();
      }}
      labelledBy="sy-confirm-dialog-title"
      describedBy="sy-confirm-dialog-body"
      panelClass="w-full max-w-[420px] p-5"
      noRestoreFocus={accepted()}
    >
      <Show when={app.confirmDialog.pending()}>
        {(req) => (
          <>
            <h2
              id="sy-confirm-dialog-title"
              class="fs-15 font-semibold text-[var(--sy-text)] m-0"
            >
              {req().title}
            </h2>
            <p
              id="sy-confirm-dialog-body"
              class="mt-2 mb-0 fs-13 leading-relaxed text-[var(--sy-text-secondary)]"
            >
              {req().message}
            </p>
            <div class="mt-5 flex justify-end gap-2">
              <button
                type="button"
                class="sy-btn"
                data-testid="confirm-dialog-cancel"
                data-dialog-focus=""
                onClick={cancel}
              >
                {req().cancelLabel}
              </button>
              <button
                type="button"
                class={[
                  'sy-btn',
                  {
                    'sy-btn-danger': req().danger,
                    'sy-btn-primary': !req().danger,
                  },
                ]}
                data-testid="confirm-dialog-accept"
                onClick={accept}
              >
                {req().confirmLabel}
              </button>
            </div>
          </>
        )}
      </Show>
    </ModalDialog>
  );
}

export default ConfirmDialogHost;
