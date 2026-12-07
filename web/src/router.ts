import { createRouter, defineRoutes, useLocation, useNavigate, useParams } from '@solidjs/router';
import { lazy, onSettled } from 'solid-js';
import { useApp } from './core/app-context';
import { isSidSegment, resolveSidRoute } from './core/routing/sid-links';
import { isPhoneWidth } from './views/media';
import WorkspaceRoot from './views/WorkspaceRoot';
import { contained } from './shared/Contained';

export { VIEWS } from './views/nav-views';

// Every route component is lazy-loaded so unauthenticated login and mobile /inbox
// download zero desktop view or modal JS on cold start.
const PairRedirect = lazy(() => import('./features/auth/PairRedirect'));
const ApproveLogin = lazy(() => import('./features/auth/ApproveLogin'));
const ViewShell = lazy(() => import('./views/ViewShell'));

const MobileInbox = contained('The inbox', lazy(() => import('./views/mobile/MobileInbox')));
const MobileFleet = contained('The fleet', lazy(() => import('./views/mobile/MobileFleet')));
const MobileShip = contained('Ship', lazy(() => import('./views/mobile/MobileShip')));
const MobileSession = contained('This session', lazy(() => import('./views/mobile/MobileSession')));

const WorkView = contained('The Work view', lazy(() => import('./views/work/WorkView')));
const PlanView = contained('The Plan view', lazy(() => import('./views/plan/PlanView')));
const ShipView = contained('The Ship view', lazy(() => import('./features/ship/ShipView')));
const FleetView = contained('The Fleet view', lazy(() => import('./views/fleet/FleetView')));
const ObserveView = contained('The Observe view', lazy(() => import('./views/observe/ObserveView')));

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
  const location = useLocation();
  const navigate = useNavigate();
  onSettled(() => {
    const sid = params.sid ?? '';
    const resolved = resolveSidRoute(sid, { phone: isPhoneWidth() });
    // A chat's link keeps its query: /<chat sid>?turn=<turn id> opens that turn.
    const target = resolved ? resolved + location.search : defaultHomePath();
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
