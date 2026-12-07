import { createRouter, defineRoutes, useNavigate, useParams } from '@solidjs/router';
import { lazy, onSettled } from 'solid-js';
import { useApp } from './core/app-context';
import { isSidSegment, resolveSidRoute } from './core/routing/sid-links';
import { isPhoneWidth } from './views/media';

export { VIEWS } from './views/nav-views';

// Every route component is lazy-loaded so unauthenticated login and mobile /inbox
// download zero desktop view or modal JS on cold start.
const PairRedirect = lazy(() => import('./features/auth/PairRedirect'));
const ApproveLogin = lazy(() => import('./features/auth/ApproveLogin'));
const WorkspaceRoot = lazy(() => import('./views/WorkspaceRoot'));
const ViewShell = lazy(() => import('./views/ViewShell'));

const MobileInbox = lazy(() => import('./views/mobile/MobileInbox'));
const MobileFleet = lazy(() => import('./views/mobile/MobileFleet'));
const MobileShip = lazy(() => import('./views/mobile/MobileShip'));
const MobileSession = lazy(() => import('./views/mobile/MobileSession'));

const WorkView = lazy(() => import('./views/work/WorkView'));
const PlanView = lazy(() => import('./views/plan/PlanView'));
const ShipView = lazy(() => import('./features/ship/ShipView'));
const FleetView = lazy(() => import('./views/fleet/FleetView'));
const ObserveView = lazy(() => import('./views/observe/ObserveView'));

function defaultHomePath(): string {
  return isPhoneWidth() ? '/inbox' : '/work';
}

function RedirectToDefault() {
  const navigate = useNavigate();
  onSettled(() => {
    const target = defaultHomePath();
    queueMicrotask(() => navigate(target, { replace: true }));
  });
  return null;
}

function OpenUpdatesRedirect() {
  const app = useApp();
  const navigate = useNavigate();
  onSettled(() => {
    app.ui.updatesOpen.set(true);
    const target = defaultHomePath();
    queueMicrotask(() => navigate(target, { replace: true }));
  });
  return null;
}

function OpenSettingsRedirect() {
  const app = useApp();
  const navigate = useNavigate();
  onSettled(() => {
    app.ui.openSettings();
    const target = defaultHomePath();
    queueMicrotask(() => navigate(target, { replace: true }));
  });
  return null;
}

function SidRedirect() {
  const params = useParams<{ sid?: string }>();
  const navigate = useNavigate();
  onSettled(() => {
    const sid = params.sid ?? '';
    const target = resolveSidRoute(sid, { phone: isPhoneWidth() }) ?? defaultHomePath();
    queueMicrotask(() => navigate(target, { replace: true }));
  });
  return null;
}

export const routes = defineRoutes([
  {
    path: '/pair/:code',
    component: PairRedirect,
  },
  {
    path: '/approve/:code',
    component: ApproveLogin,
  },
  {
    component: WorkspaceRoot,
    children: [
      {
        path: '/',
        component: RedirectToDefault,
      },
      {
        path: '/inbox',
        component: MobileInbox,
      },
      {
        path: '/inbox/fleet',
        component: MobileFleet,
      },
      {
        path: '/inbox/ship',
        component: MobileShip,
      },
      {
        path: '/inbox/:sid',
        component: MobileSession,
      },
      {
        path: '/updates',
        component: OpenUpdatesRedirect,
      },
      {
        path: '/settings',
        component: OpenSettingsRedirect,
      },
      {
        component: ViewShell,
        children: [
          {
            path: '/work/:sid?',
            component: WorkView,
          },
          {
            path: '/plan/:sid?',
            component: PlanView,
          },
          {
            path: '/ship/:sid?',
            component: ShipView,
          },
          {
            path: '/fleet/:sid?',
            component: FleetView,
          },
          {
            path: '/observe',
            component: ObserveView,
          },
        ],
      },
      {
        path: '/:sid',
        matchFilters: { sid: isSidSegment },
        component: SidRedirect,
      },
      {
        path: '/*rest',
        component: RedirectToDefault,
      },
    ],
  },
]);

export const Router = createRouter({ routes });
export const { paths } = Router;
