import { ChangeDetectionStrategy, Component, OnInit, inject, signal } from '@angular/core';
import { ActivatedRoute, Router } from '@angular/router';
import { LoginRequest } from '../../core/models/device.models';
import { ApiClientService } from '../../core/services/api-client.service';
import { normalizeCode } from './device-name';

const KIND_LABEL: Record<string, string> = {
  cli: 'syre CLI',
  mcp: 'MCP client',
  browser: 'browser',
  phone: 'phone',
};

/**
 * /approve/{code}: `syre login` on another machine asks to sign in. A signed-in user
 * checks the name and code match the terminal and approves (or denies) it.
 */
@Component({
  selector: 'sy-approve-login',
  standalone: true,
  changeDetection: ChangeDetectionStrategy.OnPush,
  host: { class: 'block min-h-dvh w-screen bg-[var(--sy-bg-canvas)]' },
  template: `
    <main class="min-h-dvh flex items-center justify-center px-4 py-8">
      <section
        class="w-full max-w-sm rounded-xl border border-[var(--sy-border)] bg-[#18191c] p-6 shadow-2xl space-y-5"
        aria-labelledby="approve-title"
      >
        <div class="flex items-center gap-3">
          <img src="logo.svg" alt="" class="h-9 w-9 rounded-lg" />
          <h1 id="approve-title" class="fs-15 font-semibold tracking-tight text-[var(--sy-text)]">
            Approve sign-in?
          </h1>
        </div>

        @if (error()) {
          <div
            role="alert"
            class="rounded-lg border border-[#e05d5d]/30 bg-[#e05d5d]/10 px-3 py-2 fs-12 text-[var(--sy-red)]"
          >
            {{ error() }}
          </div>
        }

        @if (req(); as r) {
          <dl class="grid grid-cols-[auto_1fr] gap-x-4 gap-y-2 fs-12.5 m-0">
            <dt class="text-[var(--sy-text-muted)]">Device</dt>
            <dd class="m-0 text-[var(--sy-text)] font-medium" data-testid="approve-name">{{ r.name }}</dd>
            <dt class="text-[var(--sy-text-muted)]">Kind</dt>
            <dd class="m-0 text-[#c4c5ca]">{{ kindLabel(r.kind) }}</dd>
            @if (r.created_ip) {
              <dt class="text-[var(--sy-text-muted)]">From</dt>
              <dd class="m-0 text-[#c4c5ca] font-mono-ide">{{ r.created_ip }}</dd>
            }
            <dt class="text-[var(--sy-text-muted)]">Code</dt>
            <dd class="m-0 text-[var(--sy-text)] font-mono-ide tracking-[0.15em]">{{ displayCode() }}</dd>
          </dl>

          @switch (r.status) {
            @case ('pending') {
              <p class="fs-12 leading-snug text-[var(--sy-text-secondary)]">
                Approve only if you just ran <code class="font-mono-ide">syre login</code> and
                the code above matches your terminal. The device gets its own credential, which you
                can revoke in Settings → Devices.
              </p>
              <div class="flex gap-2">
                <button
                  type="button"
                  class="flex-1 rounded-lg bg-[#ececed] hover:bg-white disabled:opacity-40 px-4 py-2 fs-13 font-medium text-[#111214] cursor-pointer"
                  [disabled]="busy()"
                  (click)="decide(true)"
                >
                  Approve
                </button>
                <button
                  type="button"
                  class="rounded-lg border border-[var(--sy-border)] hover:border-[#4a4d57] disabled:opacity-40 px-4 py-2 fs-13 text-[var(--sy-text)] cursor-pointer"
                  [disabled]="busy()"
                  (click)="decide(false)"
                >
                  Deny
                </button>
              </div>
            }
            @case ('approved') {
              <p role="status" class="fs-13 text-[var(--sy-green)]">
                Approved. The CLI is signed in; you can close this tab.
              </p>
            }
            @case ('redeemed') {
              <p role="status" class="fs-13 text-[var(--sy-green)]">
                Approved. The CLI is signed in; you can close this tab.
              </p>
            }
            @case ('denied') {
              <p role="status" class="fs-13 text-[var(--sy-red)]">
                Denied. The CLI was not signed in.
              </p>
            }
            @default {
              <p role="status" class="fs-13 text-[#f0c895]">
                This request expired. Run <code class="font-mono-ide">syre login</code> again.
              </p>
            }
          }
        } @else if (!error()) {
          <p class="fs-12.5 text-[var(--sy-text-muted)]" role="status">Loading…</p>
        }

        <button
          type="button"
          class="fs-12 text-[var(--sy-text-muted)] hover:text-[var(--sy-text)] cursor-pointer"
          (click)="home()"
        >
          Continue to Syre
        </button>
      </section>
    </main>
  `,
})
export class ApproveLoginComponent implements OnInit {
  private readonly api = inject(ApiClientService);
  private readonly router = inject(Router);
  /** The code from the route (/approve/{code}). */
  readonly code = signal(inject(ActivatedRoute).snapshot.paramMap.get('code') ?? '');

  readonly req = signal<LoginRequest | null>(null);
  readonly error = signal('');
  readonly busy = signal(false);

  displayCode(): string {
    return normalizeCode(this.code()) || this.code();
  }

  kindLabel(kind: string): string {
    return KIND_LABEL[kind] ?? kind;
  }

  async ngOnInit(): Promise<void> {
    try {
      this.req.set(await this.api.getLoginRequest(this.displayCode()));
    } catch (err) {
      this.error.set(err instanceof Error ? err.message : 'Unknown sign-in request');
    }
  }

  async decide(approve: boolean): Promise<void> {
    this.busy.set(true);
    this.error.set('');
    try {
      await this.api.decideLoginRequest(this.displayCode(), approve);
      this.req.update((r) => (r ? { ...r, status: approve ? 'approved' : 'denied' } : r));
    } catch (err) {
      this.error.set(err instanceof Error ? err.message : 'Could not record the decision');
      try {
        this.req.set(await this.api.getLoginRequest(this.displayCode()));
      } catch {
        // keep the error
      }
    } finally {
      this.busy.set(false);
    }
  }

  home(): void {
    void this.router.navigateByUrl('/');
  }
}
