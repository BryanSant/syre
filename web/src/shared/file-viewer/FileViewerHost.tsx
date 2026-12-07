import { Show } from 'solid-js';
import { useApp } from '../../core/app-context';
import { ModalDialog } from '../ModalDialog';
import { FileViewer } from './FileViewer';

/** The file viewer dialog, mounted once at the application root: Esc, backdrop and Close dismiss it. */
export function FileViewerHost() {
  const app = useApp();

  return (
    <ModalDialog
      open={app.fileViewer.modal() !== null}
      onOpenChange={(next) => {
        if (!next) app.fileViewer.close();
      }}
      label={app.fileViewer.modal() ? `File ${app.fileViewer.modal()!.path}` : 'File viewer'}
      panelClass="flex flex-col w-[min(1200px,calc(100vw-2rem))] h-[min(860px,calc(100dvh-2rem))] overflow-hidden rounded-[var(--sy-radius-xl)] border border-[var(--sy-hairline)] bg-[var(--sy-surface-1)] shadow-[var(--sy-shadow-popover)]"
    >
      <Show when={app.fileViewer.modal()}>
        {(req) => (
          <FileViewer
            class="flex-1"
            req={req()}
            testId="file-viewer-modal"
            onClose={() => app.fileViewer.close()}
            onDock={() => app.fileViewer.dock(req())}
          />
        )}
      </Show>
    </ModalDialog>
  );
}

export default FileViewerHost;
