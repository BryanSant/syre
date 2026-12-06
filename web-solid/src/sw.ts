/// <reference lib="webworker" />
import { cleanupOutdatedCaches, createHandlerBoundToURL, precacheAndRoute } from 'workbox-precaching';
import { NavigationRoute, registerRoute } from 'workbox-routing';
import { NetworkOnly } from 'workbox-strategies';

declare const self: ServiceWorkerGlobalScope & {
  __WB_MANIFEST: Array<{ url: string; revision: string | null }>;
};

export interface SyrePushPayload {
  title?: string;
  body?: string;
  icon?: string;
  badge?: string;
  tag?: string;
  renotify?: boolean;
  url?: string;
}

cleanupOutdatedCaches();
precacheAndRoute(self.__WB_MANIFEST);

// Never cache live API, WebSocket, or MCP traffic.
registerRoute(
  ({ url }) =>
    url.pathname.startsWith('/api/') ||
    url.pathname.startsWith('/ws/') ||
    url.pathname === '/mcp' ||
    url.pathname.startsWith('/mcp/'),
  new NetworkOnly(),
);

// SPA navigation fallback for all client routes.
registerRoute(
  new NavigationRoute(createHandlerBoundToURL('/index.html'), {
    denylist: [/^\/api\//, /^\/ws\//, /^\/mcp(\/|$)/],
  }),
);

self.addEventListener('message', (event) => {
  if (event.data && typeof event.data === 'object' && (event.data as { type?: string }).type === 'SKIP_WAITING') {
    void self.skipWaiting();
  }
});

self.addEventListener('push', (event) => {
  if (!event.data) return;
  let payload: SyrePushPayload;
  try {
    payload = event.data.json() as SyrePushPayload;
  } catch {
    payload = { title: 'Syre', body: event.data.text() };
  }
  const title = payload.title || 'Syre';
  const options: NotificationOptions & { renotify?: boolean } = {
    body: payload.body ?? '',
    icon: payload.icon ?? '/logo.svg',
    badge: payload.badge ?? '/logo.svg',
    tag: payload.tag || undefined,
    renotify: payload.renotify ?? Boolean(payload.tag),
    data: { url: sanitizePath(payload.url) },
  };
  event.waitUntil(self.registration.showNotification(title, options));
});

self.addEventListener('notificationclick', (event) => {
  event.notification.close();
  const targetUrl = sanitizePath((event.notification.data as { url?: string } | undefined)?.url);
  event.waitUntil(
    self.clients.matchAll({ type: 'window', includeUncontrolled: true }).then(async (clients) => {
      for (const client of clients) {
        if ('focus' in client) {
          try {
            if ('navigate' in client) await client.navigate(targetUrl);
          } catch {
            // Same-origin navigate failed; focusing existing window is still better than dropping click.
          }
          return client.focus();
        }
      }
      return self.clients.openWindow(targetUrl);
    }),
  );
});

function sanitizePath(raw: unknown): string {
  if (typeof raw !== 'string' || !raw.startsWith('/') || raw.startsWith('//') || /[\\\r\n]/.test(raw)) {
    return '/';
  }
  return raw;
}
