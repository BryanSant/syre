import { createRouter, defineRoutes } from '@solidjs/router';
import { lazy } from 'solid-js';

const MobileInbox = lazy(() => import('./views/mobile/MobileInbox'));

export const routes = defineRoutes([
  {
    path: '/',
    component: MobileInbox,
  },
  {
    path: '/inbox',
    component: MobileInbox,
  },
  {
    path: '/*rest',
    component: MobileInbox,
  },
]);

export const Router = createRouter({ routes });
export const { paths } = Router;
