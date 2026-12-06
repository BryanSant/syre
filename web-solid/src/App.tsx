import { Errored, Loading, onSettled } from 'solid-js';
import { Toaster } from 'solid-sonner';
import { AppContext, createAppStores } from './core/app-context';
import { Router } from './router';

export default function App() {
  const stores = createAppStores();

  onSettled(() => {
    stores.socket.connect();
    return () => {
      stores.dispose();
    };
  });

  return (
    <AppContext value={stores}>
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
      <Toaster position="bottom-center" theme="dark" />
    </AppContext>
  );
}
