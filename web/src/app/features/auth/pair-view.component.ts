import { Component, inject, input, OnInit, output, signal } from '@angular/core';
import { FormsModule } from '@angular/forms';
import { AuthService } from '../../core/services/auth.service';
import { defaultDeviceName } from './device-name';

/**
 * /pair/{code}: name this device and sign in with a one-time pairing code. On success
 * the hub sets this browser's own session cookie and the app opens.
 */
@Component({
  selector: 'app-pair-view',
  standalone: true,
  imports: [FormsModule],
  template: `
    <main class="min-h-dvh w-screen flex items-center justify-center bg-[var(--sy-bg-canvas)] px-4 py-8">
      <form
        (ngSubmit)="submit()"
        class="w-full max-w-sm rounded-xl border border-[var(--sy-border)] bg-[#18191c] p-6 shadow-2xl space-y-5"
        aria-labelledby="pair-title"
      >
        <div class="flex items-center gap-3">
          <img src="logo.svg" alt="" class="h-9 w-9 rounded-lg" />
          <div>
            <h1 id="pair-title" class="fs-15 font-semibold tracking-tight text-[var(--sy-text)]">
              Sign in to Syre
            </h1>
            <p class="fs-12 text-[var(--sy-text-muted)]">
              Code
              <span
                class="font-mono-ide tracking-[0.15em] text-[var(--sy-text)]"
                data-testid="pair-code"
                >{{ code() }}</span
              >
            </p>
          </div>
        </div>

        <div>
          <label for="device-name" class="block fs-11 font-medium text-[var(--sy-text-muted)] mb-1.5"
            >Name this device</label
          >
          <input
            id="device-name"
            name="name"
            [ngModel]="name()"
            (ngModelChange)="name.set($event)"
            maxlength="60"
            autocomplete="off"
            class="w-full rounded-lg border border-[var(--sy-border)] bg-[var(--sy-bg-canvas)] px-3 py-2 fs-14 text-[var(--sy-text)] focus:bg-[var(--sy-field-bg-focus)] focus:outline-none"
          />
          <p class="mt-1.5 fs-11 leading-snug text-[#7c7e86]">
            Shown in Settings → Devices, where you can revoke it. It stays signed in while you use
            it at least every few months.
          </p>
        </div>

        @if (auth.error()) {
          <div
            role="alert"
            class="rounded-lg border border-[#e05d5d]/30 bg-[#e05d5d]/10 px-3 py-2 fs-12 text-[var(--sy-red)]"
          >
            {{ auth.error() }}
          </div>
        }

        <div class="flex items-center gap-3">
          <button
            type="submit"
            [disabled]="submitting() || !name().trim()"
            class="flex-1 rounded-lg bg-[#ececed] hover:bg-white disabled:opacity-40 px-4 py-2 fs-13 font-medium text-[#111214] transition cursor-pointer"
          >
            {{ submitting() ? 'Signing in...' : 'Sign in' }}
          </button>
          <button
            type="button"
            (click)="cancel.emit()"
            class="fs-12 text-[var(--sy-text-muted)] hover:text-[var(--sy-text)] cursor-pointer"
          >
            Cancel
          </button>
        </div>
      </form>
    </main>
  `,
})
export class PairViewComponent implements OnInit {
  readonly auth = inject(AuthService);
  readonly code = input.required<string>();
  /** A local launcher link (`syre open`): sign in right away with the default name. */
  readonly launch = input(false);
  readonly paired = output<void>();
  readonly cancel = output<void>();

  readonly name = signal(defaultDeviceName());
  readonly submitting = signal(false);

  constructor() {
    this.auth.error.set('');
  }

  ngOnInit(): void {
    if (this.launch()) void this.submit();
  }

  async submit(): Promise<void> {
    if (!this.name().trim()) return;
    this.submitting.set(true);
    try {
      if (await this.auth.pair(this.code(), this.name().trim())) this.paired.emit();
    } finally {
      this.submitting.set(false);
    }
  }
}
