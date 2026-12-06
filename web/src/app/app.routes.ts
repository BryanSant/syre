import { Injector, inject } from '@angular/core';
import { CanActivateFn, Route, Router, UrlMatchResult, UrlSegment, Routes } from '@angular/router';
import { resolveSidRoute, sidMatcher } from './core/routing/sid-links';
import { DEV_ROUTES } from './dev/dev-routes';

/** Phone widths get the watch-and-answer inbox; everything wider lands in Work. */
export const PHONE_QUERY = '(max-width: 767px)';

export function isPhoneWidth(): boolean {
  return typeof window !== 'undefined' && window.matchMedia?.(PHONE_QUERY).matches === true;
}

/**
 * Matches `/<view>` and `/<view>/<sid>` with one route, so moving between a view's
 * overview and an item (a tab, a review card, a machine) keeps the component (and its
 * terminals) alive. The sid is a short user-facing id (t…, c…, m…).
 */
export function viewMatcher(view: string): (segments: UrlSegment[]) => UrlMatchResult | null {
  return (segments) => {
    if (segments[0]?.path !== view || segments.length > 2) return null;
    const posParams: Record<string, UrlSegment> = {};
    if (segments[1]) posParams['sid'] = segments[1];
    return { consumed: segments, posParams };
  };
}

/** A guard that opens a global dialog and lands on the default view instead. */
export function openDialog(which: 'updates' | 'settings'): CanActivateFn {
  return () => {
    const injector = inject(Injector);
    const target = inject(Router).parseUrl(isPhoneWidth() ? '/inbox' : '/work');
    // Loaded lazily: the store imports modules that import this file.
    return import('./views/view-ui.store').then(({ ViewUiStore }) => {
      const ui = injector.get(ViewUiStore);
      if (which === 'updates') ui.updatesOpen.set(true);
      else ui.openSettings();
      return target;
    });
  };
}

const viewShell = () => import('./views/view-shell.component').then((m) => m.ViewShellComponent);

export const VIEWS: ReadonlyArray<{ id: 'work' | 'plan' | 'ship' | 'fleet' | 'observe'; key: string; label: string; icon: string }> = [
  { id: 'work', key: '1', label: 'Work', icon: 'nav-work' },
  { id: 'plan', key: '2', label: 'Plan', icon: 'nav-plan' },
  { id: 'ship', key: '3', label: 'Ship', icon: 'nav-ship' },
  { id: 'fleet', key: '4', label: 'Fleet', icon: 'nav-fleet' },
  { id: 'observe', key: '5', label: 'Observe', icon: 'nav-observe' },
];

const viewRoutes: Route[] = [
  {
    matcher: viewMatcher('work'),
    title: 'Work · Syre',
    loadComponent: () => import('./views/work/work-view.component').then((m) => m.WorkViewComponent),
  },
  {
    matcher: viewMatcher('plan'),
    title: 'Plan · Syre',
    loadComponent: () => import('./views/plan/plan-view.component').then((m) => m.PlanViewComponent),
  },
  {
    matcher: viewMatcher('ship'),
    title: 'Ship · Syre',
    loadComponent: () => import('./features/ship/ship-view.component').then((m) => m.ShipViewComponent),
  },
  {
    matcher: viewMatcher('fleet'),
    title: 'Fleet · Syre',
    loadComponent: () => import('./views/fleet/fleet-view.component').then((m) => m.FleetViewComponent),
  },
  {
    path: 'observe',
    title: 'Observe · Syre',
    loadComponent: () => import('./views/observe/observe-view.component').then((m) => m.ObserveViewComponent),
  },
];

export const routes: Routes = [
  // Dev builds only (a production build has none).
  ...DEV_ROUTES,
  // Sign-in links. Signed out, the app shows the pairing page for /pair/{code}; signed in
  // there is nothing to pair. /approve/{code} approves a `syre login` request.
  {
    path: 'pair/:code',
    loadComponent: () => import('./features/auth/pair-redirect.component').then((m) => m.PairRedirectComponent),
  },
  {
    path: 'approve/:code',
    title: 'Approve sign-in · Syre',
    loadComponent: () => import('./features/auth/approve-login.component').then((m) => m.ApproveLoginComponent),
  },
  // View-agnostic short links (`/<sid>`) redirect to the right view URL.
  {
    matcher: sidMatcher,
    redirectTo: (info) => {
      const sid = info.params['sid'] ?? info.url[0]?.path ?? '';
      return resolveSidRoute(sid, { phone: isPhoneWidth() }) ?? '/';
    },
  },
  {
    path: '',
    loadComponent: () => import('./views/workspace-root.component').then((m) => m.WorkspaceRootComponent),
    children: [
      { path: '', pathMatch: 'full', redirectTo: () => (isPhoneWidth() ? 'inbox' : 'work') },
      {
        path: 'inbox',
        title: 'Decisions · Syre',
        loadComponent: () => import('./views/mobile/mobile-inbox.component').then((m) => m.MobileInboxComponent),
      },
      {
        path: 'inbox/fleet',
        title: 'Fleet · Syre',
        loadComponent: () => import('./views/mobile/mobile-fleet.component').then((m) => m.MobileFleetComponent),
      },
      {
        path: 'inbox/ship',
        title: 'Ship · Syre',
        loadComponent: () => import('./views/mobile/mobile-ship.component').then((m) => m.MobileShipComponent),
      },
      {
        path: 'inbox/:sid',
        title: 'Session · Syre',
        loadComponent: () => import('./views/mobile/mobile-session.component').then((m) => m.MobileSessionComponent),
      },
      // Deep links the native menus and tray open (syre open --path /updates, /settings):
      // open the dialog over the default view.
      { path: 'updates', canActivate: [openDialog('updates')], children: [] },
      { path: 'settings', canActivate: [openDialog('settings')], children: [] },
      { path: '', loadComponent: viewShell, children: viewRoutes },
    ],
  },
  { path: '**', redirectTo: '' },
];
