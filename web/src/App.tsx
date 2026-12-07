import { useNavigate } from '@solidjs/router';
import { Errored, Loading, Match, Show, Switch, createSignal, lazy, onSettled } from 'solid-js';
import type { JSX } from '@solidjs/web';
import { Toaster } from 'solid-sonner';
import { AppContext, createAppContainer, useApp } from './core/app-context';
import { isChunkLoadError } from './core/services/app-update.service';
import { deepLinkFromSearch } from './core/routing/deep-link';
import { codeFromPath, isLauncherLink } from './features/auth/device-name';
import { Router } from './router';
import { ContextMenuHost } from './shared/context-menu/ContextMenuHost';
import { PeopleContext } from './shared/PersonBadge';

const LoginView = lazy(() => import('./features/auth/LoginView'));
const PairView = lazy(() => import('./features/auth/PairView'));
const ApproveLogin = lazy(() => import('./features/auth/ApproveLogin'));

/** Wires `@solidjs/router`'s `useNavigate` into the root `AppContainer` once mounted. */
function RouterBridge(props: { children?: JSX.Element }) {
  const app = useApp();
  const navigate = useNavigate();

  onSettled(() => {
    app.setNavigator((path: string) => {
      navigate(path);
    });
  });

  return <>{props.children}</>;
}

export default function App() {
  const container = createAppContainer();

  /** The pairing code of a /pair/{code} sign-in link this signed-out browser opened. */
  const [pairCode, setPairCode] = createSignal(
    typeof location === 'undefined' ? '' : codeFromPath(location.pathname, 'pair'),
  );
  /** An /approve/{code} link opened directly. */
  const approveCode =
    typeof location === 'undefined' ? '' : codeFromPath(location.pathname, 'approve');
  /** The pairing link came from the local launcher: sign in without asking. */
  const launchLink =
    typeof location !== 'undefined' && isLauncherLink(location.hostname, location.hash);
  /** A deep link the sign-in link carried (?next=, from the tray): opened once signed in. */
  const nextPath =
    typeof location === 'undefined' ? null : deepLinkFromSearch(location.search);

  const startPairing = (code: string) => {
    setPairCode(code);
    if (typeof window !== 'undefined') {
      window.history.pushState({}, '', `/pair/${encodeURIComponent(code)}`);
    }
  };

  /** Paired (or cancelled): drop the code from the address bar and open the app. */
  const leavePairing = () => {
    setPairCode('');
    if (typeof window !== 'undefined') {
      window.history.replaceState({}, '', nextPath ?? '/');
    }
  };

  onSettled(() => {
    const stopUpdates = container.appUpdate.start();
    const stopChunkWatch = container.appUpdate.watchChunkErrors();
    const stopNotifs = container.notifications.start();
    void container.auth.checkAuth();
    return () => {
      stopUpdates();
      stopChunkWatch();
      stopNotifs();
      container.dispose();
    };
  });

  return (
    <AppContext value={container}>
      <PeopleContext value={container.people.byLogin}>
        <Errored
          fallback={(err, reset) => {
            // A lazy chunk of an older build: reload into the new one instead of failing.
            if (isChunkLoadError(err())) queueMicrotask(() => container.appUpdate.chunkFailed());
            return (
            <div
              class="fixed inset-0 z-[70] flex flex-col gap-3 items-center justify-center bg-[var(--sy-bg-canvas)] text-[var(--sy-red)] fs-13 p-6 text-center"
              role="alert"
            >
              <span>Syre failed to load. The hub may have been upgraded.</span>
              <span class="fs-11.5 text-[var(--sy-text-muted)] max-w-md break-words">
                {String(err())}
              </span>
              <div class="flex items-center gap-2">
                <button
                  type="button"
                  onClick={() => void container.appUpdate.reload()}
                  class="rounded-md border border-[var(--sy-border)] px-3 py-1.5 text-[var(--sy-text)] cursor-pointer"
                >
                  Reload
                </button>
                <button
                  type="button"
                  onClick={reset}
                  class="sy-btn sy-btn-soft"
                >
                  Retry
                </button>
              </div>
            </div>
            );
          }}
        >
          <Switch>
            <Match when={container.auth.loading()}>
              <div
                class="h-screen w-screen flex items-center justify-center bg-[var(--sy-bg-canvas)] text-[var(--sy-text-muted)] fs-13 font-mono-ide"
                role="status"
              >
                Connecting to Syre...
              </div>
            </Match>

            <Match when={!container.auth.authenticated()}>
              <Loading
                fallback={
                  <div
                    class="h-screen w-screen flex items-center justify-center bg-[var(--sy-bg-canvas)] text-[var(--sy-text-muted)] fs-13 font-mono-ide"
                    role="status"
                  >
                    Loading Syre…
                  </div>
                }
              >
                <Switch
                  fallback={<LoginView onPairCode={startPairing} />}
                >
                  <Match when={pairCode()}>
                    {(code) => (
                      <PairView
                        code={code()}
                        launch={launchLink}
                        onPaired={leavePairing}
                        onCancel={leavePairing}
                      />
                    )}
                  </Match>
                  <Match when={approveCode}>
                    <ApproveLogin code={approveCode} />
                  </Match>
                </Switch>
              </Loading>
            </Match>

            <Match when={container.auth.authenticated()}>
              <Loading
                fallback={
                  <div
                    class="h-screen w-screen flex items-center justify-center bg-[var(--sy-bg-canvas)] text-[var(--sy-text-muted)] fs-13 font-mono-ide"
                    role="status"
                  >
                    Loading Syre…
                  </div>
                }
              >
                <Router>
                  {(routeProps) => <RouterBridge>{routeProps.children}</RouterBridge>}
                </Router>
              </Loading>
            </Match>
          </Switch>
        </Errored>

        <Show when={container.appUpdate.updateReady() || container.appUpdate.unrecoverable()}>
          <div
            role="alert"
            class="fixed bottom-10 left-1/2 -translate-x-1/2 z-[60] flex items-center gap-3 rounded-lg border border-[var(--sy-border)] bg-[var(--sy-surface-2)] px-4 py-2.5 fs-12 text-[var(--sy-text)] shadow-2xl"
          >
            <span>
              {container.appUpdate.unrecoverable()
                ? 'This version of Syre can no longer run. Reload to continue.'
                : 'A new version of Syre is available.'}
            </span>
            <button
              type="button"
              onClick={() => void container.appUpdate.reload()}
              class="sy-btn sy-btn-primary sy-btn-sm"
            >
              Reload
            </button>
            <Show when={!container.appUpdate.unrecoverable()}>
              <button
                type="button"
                onClick={() => container.appUpdate.dismiss()}
                aria-label="Dismiss update notice"
                class="text-[var(--sy-text-muted)] hover:text-[var(--sy-text)] cursor-pointer"
              >
                Later
              </button>
            </Show>
          </div>
        </Show>

        <ContextMenuHost />
        <Toaster position="bottom-center" theme={container.theme.resolved()} />
      </PeopleContext>
    </AppContext>
  );
}
