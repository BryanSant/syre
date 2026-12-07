import { useInRouter, useNavigate } from '@solidjs/router';
import { Match, Show, Switch } from 'solid-js';
import { useApp } from '../../core/app-context';
import { Contained } from '../../shared/Contained';
import { ModalDialog } from '../../shared/ModalDialog';
import { ReviewChanges } from '../review/ReviewChanges';
import { ChatChanges } from './ChatChanges';

/**
 * The changes drawer, mounted once at the root: a chat's turn diffs (D1) or a review (D2).
 * Nearly the whole window on a desktop, the whole screen on a phone.
 */
export function ChangesHost() {
  const app = useApp();
  const navigate = useInRouter() ? useNavigate() : null;

  const go = (href: string) => {
    app.changes.close();
    if (navigate) {
      navigate(href);
    } else if (typeof window !== 'undefined') {
      window.history.pushState({}, '', href);
      window.dispatchEvent(new PopStateEvent('popstate'));
    }
  };

  return (
    <ModalDialog
      open={app.changes.drawer() !== null}
      onOpenChange={(open) => {
        if (!open) app.changes.close();
      }}
      label={app.changes.drawer()?.kind === 'review' ? 'Review' : 'Changes'}
      panelClass="flex flex-col overflow-hidden rounded-[var(--sy-radius-xl)] border border-[var(--sy-hairline)] bg-[var(--sy-surface-1)] shadow-[var(--sy-shadow-popover)] w-[min(1480px,calc(100vw-2rem))] h-[calc(100dvh-2rem)] max-md:inset-0 max-md:translate-x-0 max-md:translate-y-0 max-md:w-screen max-md:h-dvh max-md:max-w-none max-md:max-h-none max-md:rounded-none max-md:border-0"
    >
      <Show when={app.changes.drawer()}>
        {(req) => (
          <Contained name="The changes">
            <Switch>
              <Match when={(() => { const r = req(); return r.kind === 'chat' ? r : undefined; })()}>
                {(r) => <ChatChanges chatId={r().chatId} range={r().range} title={r().title} onClose={() => app.changes.close()} onNavigate={go} />}
              </Match>
              <Match when={(() => { const r = req(); return r.kind === 'review' ? r : undefined; })()}>
                {(r) => <ReviewChanges taskId={r().taskId} title={r().title} onClose={() => app.changes.close()} onNavigate={go} />}
              </Match>
            </Switch>
          </Contained>
        )}
      </Show>
    </ModalDialog>
  );
}

export default ChangesHost;
