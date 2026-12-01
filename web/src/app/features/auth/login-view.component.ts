import { Component, InjectionToken, OnDestroy, inject, output, signal } from '@angular/core';
import { FormsModule } from '@angular/forms';
import { AuthService } from '../../core/services/auth.service';
import { LAUNCHER_URL, isLoopbackHost, normalizeCode, thisMachine } from './device-name';

/** The page's hostname (tests provide another). */
export const PAGE_HOSTNAME = new InjectionToken<string>('PAGE_HOSTNAME', {
  factory: () => (typeof location === 'undefined' ? '' : location.hostname),
});

/** The "Nothing opened?" hint shows this long after the click. */
export const HINT_AFTER_MS = 4000;
const POLL_EVERY_MS = 1500;
const POLL_FOR_MS = 2 * 60_000;

/**
 * Signed out. Signing in is pairing: open a one-time link from `syre serve`,
 * `syre pair`, or a signed-in device (or type its code here). The recovery key is
 * a fallback for emergencies.
 *
 * On this machine's own hub (a loopback origin) the page offers one button instead
 * (SYR-RAA5X): it opens syre://open, whose handler (registered by `syre setup`) runs
 * `syre open`, and that signs this window in with a launcher link. The code and the
 * recovery key stay one click away. Off loopback (the LAN, a phone) nothing changes.
 */
@Component({
  selector: 'app-login-view',
  standalone: true,
  imports: [FormsModule],
  template: `
    <main class="min-h-dvh w-screen flex items-center justify-center bg-[var(--sy-bg-canvas)] px-4 py-8">
      <div class="w-full max-w-sm rounded-xl border border-[var(--sy-border)] bg-[#18191c] p-6 shadow-2xl">
        <div class="flex items-center gap-3 mb-5">
          <img src="logo.svg" alt="" class="h-9 w-9 rounded-lg" />
          <div>
            <h1 class="fs-15 font-semibold tracking-tight text-[var(--sy-text)]">Syre</h1>
            <p class="fs-12 text-[var(--sy-text-muted)]">Sign in this device</p>
          </div>
        </div>

        @if (approving()) {
          <p
            class="mb-4 rounded-lg border border-[#4a668a]/40 bg-[#4a668a]/10 px-3 py-2 fs-12 text-[#c9d6e8]"
            data-testid="approve-hint"
          >
            A CLI is asking to sign in. Sign this browser in first, then approve it.
          </p>
        }

        @if (!showCode()) {
          <button
            type="button"
            (click)="signInHere()"
            data-testid="sign-in-here"
            class="w-full rounded-lg bg-[#ececed] hover:bg-white px-4 py-2.5 fs-13.5 font-medium text-[#111214] cursor-pointer"
          >
            Sign in on {{ machine }}
          </button>
          <p class="mt-2.5 fs-12 leading-relaxed text-[var(--sy-text-muted)]">
            Syre's launcher signs this window in. Nothing to copy or type.
          </p>
          @if (nothingOpened()) {
            <p
              role="status"
              data-testid="launch-hint"
              class="mt-3 rounded-lg border border-[var(--sy-border)] bg-[var(--sy-bg-canvas)] px-3 py-2 fs-12 leading-relaxed text-[#c4c5ca]"
            >
              Nothing opened? Run
              <code class="font-mono-ide fs-11.5 text-[var(--sy-text)]">syre open</code> in a terminal.
              <code class="font-mono-ide fs-11.5 text-[var(--sy-text)]">syre setup</code> installs the
              launcher. The Syre app opened instead? Use it, or sign this browser in with
              <code class="font-mono-ide fs-11.5 text-[var(--sy-text)]">syre open --browser</code>.
            </p>
          }
        } @else {
          <ol class="space-y-2.5 fs-12.5 leading-relaxed text-[#c4c5ca] list-none p-0 m-0">
            <li class="flex gap-2.5">
              <span class="text-[var(--sy-text-muted)] font-mono-ide">1</span
              ><span
                >Open the <b class="text-[var(--sy-text)] font-medium">Sign in</b> link that
                <code class="font-mono-ide fs-11.5 text-[var(--sy-text)]">syre serve</code> printed, or
                scan its QR code.</span
              >
            </li>
            <li class="flex gap-2.5">
              <span class="text-[var(--sy-text-muted)] font-mono-ide">2</span
              ><span
                >Need a new one? Run
                <code class="font-mono-ide fs-11.5 text-[var(--sy-text)]">syre pair</code> on the hub, or
                use <b class="text-[var(--sy-text)] font-medium">Add a device</b> on a signed-in
                device.</span
              >
            </li>
          </ol>

          <form (ngSubmit)="useCode()" class="mt-5 space-y-2" aria-label="Sign in with a code">
            <label for="pair-code" class="block fs-11 font-medium text-[var(--sy-text-muted)]"
              >Have a code?</label
            >
            <div class="flex gap-2">
              <input
                id="pair-code"
                name="code"
                [ngModel]="code()"
                (ngModelChange)="code.set($event)"
                placeholder="XXXX-XXXX"
                autocomplete="one-time-code"
                autocapitalize="characters"
                spellcheck="false"
                maxlength="12"
                class="min-w-0 flex-1 rounded-lg border border-[var(--sy-border)] bg-[var(--sy-bg-canvas)] px-3 py-2 fs-14 tracking-[0.2em] uppercase text-[var(--sy-text)] placeholder-[var(--sy-field-placeholder)] font-mono-ide focus:bg-[var(--sy-field-bg-focus)] focus:outline-none"
              />
              <button
                type="submit"
                [disabled]="!validCode()"
                class="rounded-lg bg-[#ececed] hover:bg-white disabled:opacity-40 px-4 py-2 fs-13 font-medium text-[#111214] cursor-pointer"
              >
                Continue
              </button>
            </div>
          </form>
        }

        @if (auth.error()) {
          <div
            role="alert"
            class="mt-4 rounded-lg border border-[#e05d5d]/30 bg-[#e05d5d]/10 px-3 py-2 fs-12 text-[var(--sy-red)]"
          >
            {{ auth.error() }}
          </div>
        }

        <div class="mt-5 border-t border-[var(--sy-border)] pt-4">
          @if (!showCode()) {
            <button
              type="button"
              (click)="showCode.set(true)"
              data-testid="use-code"
              class="fs-12 text-[var(--sy-text-muted)] hover:text-[var(--sy-text)] underline-offset-2 hover:underline cursor-pointer"
            >
              Use a code
            </button>
            <span class="mx-1.5 fs-12 text-[#5e6068]" aria-hidden="true">·</span>
          }
          @if (!showRecovery()) {
            <button
              type="button"
              (click)="showCode.set(true); showRecovery.set(true)"
              class="fs-12 text-[var(--sy-text-muted)] hover:text-[var(--sy-text)] underline-offset-2 hover:underline cursor-pointer"
            >
              Use recovery key
            </button>
          } @else {
            <form
              (ngSubmit)="submitRecovery()"
              class="space-y-3"
              aria-label="Sign in with the recovery key"
            >
              <div>
                <label for="token" class="block fs-11 font-medium text-[var(--sy-text-muted)] mb-1.5"
                  >Recovery key</label
                >
                <input
                  id="token"
                  type="password"
                  name="token"
                  [ngModel]="token()"
                  (ngModelChange)="token.set($event)"
                  autocomplete="current-password"
                  class="w-full rounded-lg border border-[var(--sy-border)] bg-[var(--sy-bg-canvas)] px-3 py-2 fs-13 text-[var(--sy-text)] placeholder-[var(--sy-field-placeholder)] font-mono-ide focus:bg-[var(--sy-field-bg-focus)] focus:outline-none"
                />
                <p class="mt-1.5 fs-11 leading-snug text-[#7c7e86]">
                  For emergencies. It is <code class="font-mono-ide">recovery_key</code> in the
                  hub's <code class="font-mono-ide">syre-tokens.json</code>.
                </p>
              </div>
              <button
                type="submit"
                [disabled]="submitting() || !token().trim()"
                class="w-full rounded-lg border border-[var(--sy-border)] hover:border-[#4a4d57] disabled:opacity-40 px-4 py-2 fs-13 font-medium text-[var(--sy-text)] transition cursor-pointer"
              >
                {{ submitting() ? 'Signing in...' : 'Sign In' }}
              </button>
            </form>
          }
        </div>
      </div>
    </main>
  `,
})
export class LoginViewComponent implements OnDestroy {
  readonly auth = inject(AuthService);
  /** Emits a typed code; the app shows the pairing page for it. */
  readonly pairCode = output<string>();

  readonly code = signal('');
  readonly token = signal('');
  readonly submitting = signal(false);
  readonly showRecovery = signal(false);
  readonly approving = signal(
    typeof location !== 'undefined' && location.pathname.startsWith('/approve/'),
  );

  /** This page is on this machine's own hub: offer the launcher instead of a code. */
  readonly local = isLoopbackHost(inject(PAGE_HOSTNAME));
  readonly machine = thisMachine();
  /** The code entry and recovery key: behind a link on a loopback hub, else shown. */
  readonly showCode = signal(!this.local);
  /** The launcher was asked a while ago and this window is still signed out. */
  readonly nothingOpened = signal(false);
  private hintTimer: ReturnType<typeof setTimeout> | undefined;
  private pollTimer: ReturnType<typeof setInterval> | undefined;

  /** Opens a URL in this window (tests replace it). */
  navigate = (url: string): void => location.assign(url);

  /**
   * Asks the launcher to sign this window in. Only ever on a click: a page that opened
   * the launcher by itself would sign straight back in after Sign out, and a sign-in
   * that fails would bring it back here to try again.
   */
  signInHere(): void {
    this.stopWaiting();
    this.nothingOpened.set(false);
    this.navigate(LAUNCHER_URL);
    // Without a handler for the scheme the browser does nothing at all.
    this.hintTimer = setTimeout(() => this.nothingOpened.set(true), HINT_AFTER_MS);
    // The launcher's link may land in a browser tab rather than this window: they share
    // the cookie, so this window watches for the session.
    const until = Date.now() + POLL_FOR_MS;
    this.pollTimer = setInterval(async () => {
      if (Date.now() > until) {
        clearInterval(this.pollTimer);
        return;
      }
      if (await this.auth.refreshSignedIn()) this.stopWaiting();
    }, POLL_EVERY_MS);
  }

  private stopWaiting(): void {
    clearInterval(this.pollTimer);
    clearTimeout(this.hintTimer);
    this.pollTimer = this.hintTimer = undefined;
  }

  ngOnDestroy(): void {
    this.stopWaiting();
  }

  validCode(): boolean {
    return normalizeCode(this.code()) !== '';
  }

  useCode(): void {
    const c = normalizeCode(this.code());
    if (c) this.pairCode.emit(c);
  }

  async submitRecovery(): Promise<void> {
    if (!this.token().trim()) return;
    this.submitting.set(true);
    try {
      await this.auth.login(this.token().trim());
    } finally {
      this.submitting.set(false);
    }
  }
}
