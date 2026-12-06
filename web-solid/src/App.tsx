import { Errored, Loading, onSettled } from 'solid-js';
import { Toaster } from 'solid-sonner';
import { AppContext, createAppContainer } from './core/app-context';
import { PeopleContext } from './shared/PersonBadge';
import { Router } from './router';

export default function App() {
  const container = createAppContainer();

  onSettled(() => {
    const stopUpdates = container.appUpdate.start();
    const stopNotifs = container.notifications.start();
    void container.auth.checkAuth().then(() => {
      if (container.auth.authenticated()) container.socket.connect();
    });
    return () => {
      stopUpdates();
      stopNotifs();
      container.dispose();
    };
  });

  return (
    <AppContext value={container}>
      <PeopleContext value={container.people.byLogin}>
        <Errored
          fallback={(err, reset) => (
            <div class="flex h-dvh flex-col items-center justify-center gap-3 p-6 text-center">
              <p class="text-[14px] text-[var(--sy-red)]">Something went wrong: {String(err())}</p>
              <button type="button" class="sy-btn sy-btn-soft" onClick={reset}>
                Reload view
              </button>
            </div>
          )}
        >
          <Loading fallback={<div class="p-4 text-[13px] text-[var(--sy-text-muted)]">Loading Syre…</div>}>
            <Router />
          </Loading>
        </Errored>
        <Toaster position="bottom-center" theme={container.theme.resolved()} />
      </PeopleContext>
    </AppContext>
  );
}
