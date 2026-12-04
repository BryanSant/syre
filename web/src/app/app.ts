import { Component, DestroyRef, OnInit, inject, signal } from '@angular/core';
import { deepLinkFromSearch } from './core/routing/deep-link';
import { NavigationError, Router, RouterOutlet } from '@angular/router';
import { AppUpdateService } from './core/services/app-update.service';
import { AuthService } from './core/services/auth.service';
import { ThemeService } from './core/services/theme.service';
import { codeFromPath, isLauncherLink } from './features/auth/device-name';
import { LoginViewComponent } from './features/auth/login-view.component';
import { PairViewComponent } from './features/auth/pair-view.component';
import { ConfirmDialogHostComponent } from './shared/confirm-dialog/confirm-dialog-host.component';
import { ContextMenuHostComponent } from './shared/context-menu/context-menu-host.component';

@Component({
  selector: 'app-root',
  standalone: true,
  imports: [LoginViewComponent, PairViewComponent, RouterOutlet, ConfirmDialogHostComponent, ContextMenuHostComponent],
  template: `
    @if (auth.loading()) {
      <div class="h-screen w-screen flex items-center justify-center bg-[var(--sy-bg-canvas)] text-[var(--sy-text-muted)] fs-13 font-mono-ide" role="status">
        Connecting to Syre...
      </div>
    } @else if (!auth.authenticated()) {
      @if (pairCode(); as code) {
        <app-pair-view [code]="code" [launch]="launchLink" (paired)="leavePairing()" (cancel)="leavePairing()" />
      } @else {
        <app-login-view (pairCode)="startPairing($event)" />
      }
    } @else {
      <!-- Modes and the classic shell are lazy route chunks: the login screen doesn't pay for them. -->
      <router-outlet />
      @if (routeLoadFailed()) {
        <div class="fixed inset-0 z-[70] flex flex-col gap-3 items-center justify-center bg-[var(--sy-bg-canvas)] text-[var(--sy-red)] fs-13" role="alert">
          <span>Syre failed to load. The hub may have been upgraded.</span>
          <button type="button" (click)="updates.reload()" class="rounded-md border border-[var(--sy-border)] px-3 py-1.5 text-[var(--sy-text)] cursor-pointer">Reload</button>
        </div>
      }
    }

    @if (updates.updateReady() || updates.unrecoverable()) {
      <div
        role="alert"
        class="fixed bottom-10 left-1/2 -translate-x-1/2 z-[60] flex items-center gap-3 rounded-lg border border-[var(--sy-border)] bg-[var(--sy-surface-2)] px-4 py-2.5 fs-12 text-[var(--sy-text)] shadow-2xl"
      >
        <span>
          {{ updates.unrecoverable() ? 'This version of Syre can no longer run. Reload to continue.' : 'A new version of Syre is available.' }}
        </span>
        <button type="button" (click)="updates.reload()" class="sy-btn sy-btn-primary sy-btn-sm">
          Reload
        </button>
        @if (!updates.unrecoverable()) {
          <button type="button" (click)="updates.dismiss()" aria-label="Dismiss update notice" class="text-[var(--sy-text-muted)] hover:text-[var(--sy-text)] cursor-pointer">Later</button>
        }
      </div>
    }

    <sy-confirm-dialog-host />
    <sy-context-menu-host />
  `,
})
export class App implements OnInit {
  readonly auth = inject(AuthService);
  readonly updates = inject(AppUpdateService);
  private readonly theme = inject(ThemeService);
  private readonly destroyRef = inject(DestroyRef);
  /** A lazy route chunk failed to load (usually: the hub was upgraded under this page). */
  readonly routeLoadFailed = signal(false);
  /** The pairing code of a /pair/{code} sign-in link this signed-out browser opened. */
  readonly pairCode = signal(typeof location === 'undefined' ? '' : codeFromPath(location.pathname, 'pair'));
  /** The pairing link came from the local launcher: sign in without asking. */
  readonly launchLink = typeof location !== 'undefined' && isLauncherLink(location.hostname, location.hash);
  private readonly router = inject(Router);

  constructor() {
    const sub = inject(Router).events.subscribe((ev) => {
      if (ev instanceof NavigationError) this.routeLoadFailed.set(true);
    });
    this.destroyRef.onDestroy(() => sub.unsubscribe());
  }

  startPairing(code: string): void {
    this.pairCode.set(code);
    void this.router.navigateByUrl(`/pair/${code}`);
  }

  /** A deep link the sign-in link carried (?next=, from the tray): opened once signed in. */
  private readonly next = typeof location === 'undefined' ? null : deepLinkFromSearch(location.search);

  /** Paired (or cancelled): drop the code from the address bar and open the app. */
  leavePairing(): void {
    this.pairCode.set('');
    void this.router.navigateByUrl(this.next ?? '/', { replaceUrl: true });
  }

  ngOnInit(): void {
    void this.auth.checkAuth();
    this.updates.start(this.destroyRef);
  }
}
