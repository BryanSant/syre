import { ApplicationConfig, inject, isDevMode, provideAppInitializer, provideBrowserGlobalErrorListeners } from '@angular/core';
import { provideRouter } from '@angular/router';
import { provideServiceWorker } from '@angular/service-worker';
import { routes } from './app.routes';
import { HostService, hostInfo } from './core/services/host.service';

export const appConfig: ApplicationConfig = {
  providers: [
    provideBrowserGlobalErrorListeners(),
    provideRouter(routes),
    // The desktop app's bridge (SYR-MAZXQ) listens from the start: notification clicks
    // and window.open go through it.
    provideAppInitializer(() => void inject(HostService)),
    // The desktop app (SYR-MAZXQ) loads the UI from the hub on this machine and shows
    // notifications itself: no service worker, so no offline cache to go stale and
    // nothing that makes the page installable.
    provideServiceWorker('ngsw-worker.js', {
      enabled: !isDevMode() && !hostInfo(),
      registrationStrategy: 'registerWhenStable:30000',
    }),
  ],
};
