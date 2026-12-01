import { Injector, inject } from '@angular/core';
import { CanActivateFn, Route, Router, UrlMatchResult, UrlSegment, Routes } from '@angular/router';
import { resolveSidRoute, sidMatcher } from './core/routing/sid-links';
import { DEV_ROUTES } from './dev/dev-routes';

/** Phone widths get the watch-and-answer inbox; everything wider lands in Command. */
export const PHONE_QUERY = '(max-width: 767px)';

export function isPhoneWidth(): boolean {
  return typeof window !== 'undefined' && window.matchMedia?.(PHONE_QUERY).matches === true;
}

/**
 * Matches `/<mode>` and `/<mode>/<sid>` with one route, so moving between a mode's
 * overview and an item (a tab, a review card, a machine) keeps the component (and its
 * terminals) alive. The sid is a short user-facing id (t-…, c-…, m-…).
 */
export function modeMatcher(mode: string): (segments: UrlSegment[]) => UrlMatchResult | null {
  return (segments) => {
    if (segments[0]?.path !== mode || segments.length > 2) return null;
    const posParams: Record<string, UrlSegment> = {};
    if (segments[1]) posParams['sid'] = segments[1];
    return { consumed: segments, posParams };
  };
}

/** A guard that opens a global dialog and lands on the default mode instead. */
export function openDialog(which: 'updates' | 'settings'): CanActivateFn {
  return () => {
    const injector = inject(Injector);
    const target = inject(Router).parseUrl(isPhoneWidth() ? '/inbox' : '/command');
    // Loaded lazily: the store imports modules that import this file.
    return import('./modes/mode-ui.store').then(({ ModeUiStore }) => {
      const ui = injector.get(ModeUiStore);
      if (which === 'updates') ui.updatesOpen.set(true);
      else ui.openSettings();
      return target;
    });
  };
}

const modeShell = () => import('./modes/mode-shell.component').then((m) => m.ModeShellComponent);

export const MODES: ReadonlyArray<{ id: 'command' | 'work' | 'fleet' | 'wall'; key: string; label: string; icon: string }> = [
  { id: 'command', key: '1', label: 'Command', icon: 'activity-command' },
  { id: 'work', key: '2', label: 'Work', icon: 'activity-work' },
  { id: 'fleet', key: '3', label: 'Fleet', icon: 'activity-fleet' },
  { id: 'wall', key: '4', label: 'Wall', icon: 'activity-wall' },
];

const modeRoutes: Route[] = [
  {
    matcher: modeMatcher('command'),
    title: 'Command · Syre',
    loadComponent: () => import('./modes/command/command-mode.component').then((m) => m.CommandModeComponent),
  },
  {
    matcher: modeMatcher('work'),
    title: 'Work · Syre',
    loadComponent: () => import('./modes/work/work-mode.component').then((m) => m.WorkModeComponent),
  },
  {
    matcher: modeMatcher('fleet'),
    title: 'Fleet · Syre',
    loadComponent: () => import('./modes/fleet/fleet-mode.component').then((m) => m.FleetModeComponent),
  },
  {
    path: 'wall',
    title: 'Wall · Syre',
    loadComponent: () => import('./modes/wall/wall-mode.component').then((m) => m.WallModeComponent),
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
  // Mode-agnostic short links (`/<sid>`) redirect to the right mode URL.
  {
    matcher: sidMatcher,
    redirectTo: (info) => {
      const sid = info.params['sid'] ?? info.url[0]?.path ?? '';
      return resolveSidRoute(sid, { phone: isPhoneWidth() }) ?? '/';
    },
  },
  {
    path: '',
    loadComponent: () => import('./modes/workspace-root.component').then((m) => m.WorkspaceRootComponent),
    children: [
      { path: '', pathMatch: 'full', redirectTo: () => (isPhoneWidth() ? 'inbox' : 'command') },
      {
        path: 'inbox',
        title: 'Needs you · Syre',
        loadComponent: () => import('./modes/mobile/mobile-inbox.component').then((m) => m.MobileInboxComponent),
      },
      {
        path: 'inbox/fleet',
        title: 'Fleet · Syre',
        loadComponent: () => import('./modes/mobile/mobile-fleet.component').then((m) => m.MobileFleetComponent),
      },
      {
        path: 'inbox/:sid',
        title: 'Session · Syre',
        loadComponent: () => import('./modes/mobile/mobile-session.component').then((m) => m.MobileSessionComponent),
      },
      // Deep links the native menus and tray open (syre open --path /updates, /settings):
      // open the dialog over the default mode.
      { path: 'updates', canActivate: [openDialog('updates')], children: [] },
      { path: 'settings', canActivate: [openDialog('settings')], children: [] },
      { path: '', loadComponent: modeShell, children: modeRoutes },
    ],
  },
  { path: '**', redirectTo: '' },
];
