import { Component, OnDestroy, OnInit, computed, inject, signal } from '@angular/core';
import { FormsModule } from '@angular/forms';
import {
  CredentialProfileMeta,
  CredentialProviderId,
  VAULT_PROVIDERS,
} from '../core/models/credential.models';
import { AgentLoginEvent } from '../core/models/agent-chat.models';
import { SyreSocketService } from '../core/services/syre-socket.service';
import { CredentialVaultStore } from '../core/state/credential-vault.store';
import { FleetStore } from '../core/state/fleet.store';

@Component({
  selector: 'sy-credential-vault-settings',
  standalone: true,
  imports: [FormsModule],
  template: `
    <div id="settings-credentials" class="rounded-[var(--sy-radius-lg)] bg-[var(--sy-surface-card)] p-4 space-y-4" data-testid="settings-credentials">
      <div class="flex flex-wrap items-center justify-between gap-2">
        <div>
          <div class="fs-11 font-semibold uppercase tracking-wider text-[var(--sy-text-muted)]">
            Credential Vault
          </div>
          <p class="m-0 mt-1 fs-12 text-[var(--sy-text-secondary)]">
            Authenticate once per subscription or API key. Syre injects credentials ephemerally into isolated worker slots and automatically fails over on rate limits.
          </p>
        </div>
        <div class="flex items-center gap-1.5">
          <button type="button" class="sy-btn sy-btn-secondary fs-11.5" (click)="toggleMode('api_key')">
            {{ mode() === 'api_key' ? 'Close' : '+ API Key' }}
          </button>
          <button type="button" class="sy-btn sy-btn-secondary fs-11.5" (click)="toggleMode('oauth')">
            {{ mode() === 'oauth' ? 'Close' : '+ Subscription Login' }}
          </button>
          <button type="button" class="sy-btn sy-btn-secondary fs-11.5" (click)="toggleMode('import')">
            {{ mode() === 'import' ? 'Close' : 'Import from Worker' }}
          </button>
        </div>
      </div>

      @if (errorMsg()) {
        <div class="rounded-[var(--sy-radius-md)] bg-[var(--sy-danger-bg)] text-[var(--sy-danger)] px-3 py-2 fs-12">
          {{ errorMsg() }}
        </div>
      }

      @if (mode() === 'api_key') {
        <div class="rounded-[var(--sy-radius-md)] bg-[var(--sy-surface-well)] p-3 space-y-2.5">
          <div class="grid grid-cols-1 md:grid-cols-3 gap-2">
            <label class="space-y-1">
              <span class="fs-11 text-[var(--sy-text-muted)]">Provider</span>
              <select class="sy-input w-full" [ngModel]="formProvider()" (ngModelChange)="formProvider.set($event)" name="vault_api_provider">
                @for (p of providers; track p.id) {
                  <option [value]="p.id">{{ p.label }}</option>
                }
              </select>
            </label>
            <label class="space-y-1">
              <span class="fs-11 text-[var(--sy-text-muted)]">Profile name</span>
              <input class="sy-input w-full" type="text" placeholder="e.g. claude-work" [ngModel]="formName()" (ngModelChange)="formName.set($event)" name="vault_api_name" />
            </label>
            <label class="space-y-1">
              <span class="fs-11 text-[var(--sy-text-muted)]">Max concurrent slots</span>
              <input class="sy-input w-full" type="number" min="1" max="32" [ngModel]="formSlots()" (ngModelChange)="formSlots.set(+$event || 2)" name="vault_api_slots" />
            </label>
          </div>
          <label class="block space-y-1">
            <span class="fs-11 text-[var(--sy-text-muted)]">API Key (encrypted at rest with AES-256-GCM; never shown again)</span>
            <input class="sy-input w-full font-mono" type="password" autocomplete="off" placeholder="sk-..." [ngModel]="formApiKey()" (ngModelChange)="formApiKey.set($event)" name="vault_api_key" />
          </label>
          <div class="flex justify-end">
            <button type="button" class="sy-btn sy-btn-primary fs-12" [disabled]="busy()" (click)="saveApiKey()">
              {{ busy() ? 'Saving…' : 'Save to Vault' }}
            </button>
          </div>
        </div>
      }

      @if (mode() === 'oauth') {
        <div class="rounded-[var(--sy-radius-md)] bg-[var(--sy-surface-well)] p-3 space-y-2.5">
          <div class="grid grid-cols-1 md:grid-cols-3 gap-2">
            <label class="space-y-1">
              <span class="fs-11 text-[var(--sy-text-muted)]">Provider</span>
              <select class="sy-input w-full" [ngModel]="formProvider()" (ngModelChange)="formProvider.set($event)" name="vault_oauth_provider">
                @for (p of providers; track p.id) {
                  <option [value]="p.id">{{ p.label }}</option>
                }
              </select>
            </label>
            <label class="space-y-1">
              <span class="fs-11 text-[var(--sy-text-muted)]">Profile name</span>
              <input class="sy-input w-full" type="text" placeholder="e.g. codex-pro-1" [ngModel]="formName()" (ngModelChange)="formName.set($event)" name="vault_oauth_name" />
            </label>
            <label class="space-y-1">
              <span class="fs-11 text-[var(--sy-text-muted)]">Staging worker (optional)</span>
              <select class="sy-input w-full" [ngModel]="formWorkerId()" (ngModelChange)="formWorkerId.set($event)" name="vault_oauth_worker">
                <option value="">Any online worker</option>
                @for (w of onlineWorkers(); track w.id) {
                  <option [value]="w.id">{{ w.name }}</option>
                }
              </select>
            </label>
          </div>
          <div class="flex items-center justify-between gap-2">
            <span class="fs-11.5 text-[var(--sy-text-secondary)]">
              Runs the official CLI login in an isolated temporary directory, harvests credentials into the vault, and wipes the worker staging directory.
            </span>
            <button type="button" class="sy-btn sy-btn-primary fs-12 shrink-0" [disabled]="!!activeLoginId()" (click)="startRelayedLogin()">
              Start Sign-In
            </button>
          </div>

          @if (activeLoginId()) {
            <div class="rounded-[var(--sy-radius-md)] border border-[var(--sy-hairline)] bg-[var(--sy-surface-card)] p-3 space-y-2.5">
              <div class="flex items-center justify-between">
                <span class="fs-12 font-medium text-[var(--sy-text)]">Sign-in in progress…</span>
                <button type="button" class="sy-btn sy-btn-secondary fs-11" (click)="cancelRelayedLogin()">Cancel</button>
              </div>
              @if (loginUserCode()) {
                <div class="flex items-center gap-2">
                  <code class="px-2 py-1 rounded bg-[var(--sy-surface-well)] fs-13 font-semibold tracking-widest">{{ loginUserCode() }}</code>
                  <button type="button" class="sy-btn sy-btn-primary fs-11.5" (click)="copyCodeAndOpen()">Copy Code &amp; Open Login</button>
                </div>
              } @else if (loginUrl()) {
                <a class="sy-btn sy-btn-primary fs-11.5 inline-flex" [href]="loginUrl()" target="_blank" rel="noopener noreferrer">Open Login Page</a>
              }
              @if (loginNeedsCode()) {
                <div class="flex gap-2">
                  <input class="sy-input flex-1 font-mono" type="text" placeholder="Paste authorization code" [ngModel]="pastedCode()" (ngModelChange)="pastedCode.set($event)" name="vault_paste_code" />
                  <button type="button" class="sy-btn sy-btn-primary fs-11.5" (click)="submitCode()">Submit Code</button>
                </div>
              }
              @if (loginUrl()) {
                <div class="flex gap-2">
                  <input class="sy-input flex-1 font-mono fs-11.5" type="text" placeholder="Remote browser? Paste http://localhost:.../callback?code=... URL here" [ngModel]="pastedCallbackUrl()" (ngModelChange)="pastedCallbackUrl.set($event)" name="vault_paste_cb" />
                  <button type="button" class="sy-btn sy-btn-secondary fs-11.5" (click)="submitCallbackUrl()">Relay Callback</button>
                </div>
              }
            </div>
          }
        </div>
      }

      @if (mode() === 'import') {
        <div class="rounded-[var(--sy-radius-md)] bg-[var(--sy-surface-well)] p-3 space-y-2.5">
          <div class="grid grid-cols-1 md:grid-cols-3 gap-2">
            <label class="space-y-1">
              <span class="fs-11 text-[var(--sy-text-muted)]">Source worker</span>
              <select class="sy-input w-full" [ngModel]="formWorkerId()" (ngModelChange)="formWorkerId.set($event)" name="vault_imp_worker">
                <option value="">First online worker</option>
                @for (w of onlineWorkers(); track w.id) {
                  <option [value]="w.id">{{ w.name }}</option>
                }
              </select>
            </label>
            <label class="space-y-1">
              <span class="fs-11 text-[var(--sy-text-muted)]">Provider</span>
              <select class="sy-input w-full" [ngModel]="formProvider()" (ngModelChange)="formProvider.set($event)" name="vault_imp_provider">
                @for (p of providers; track p.id) {
                  <option [value]="p.id">{{ p.label }}</option>
                }
              </select>
            </label>
            <label class="space-y-1">
              <span class="fs-11 text-[var(--sy-text-muted)]">Profile name</span>
              <input class="sy-input w-full" type="text" placeholder="e.g. claude-personal" [ngModel]="formName()" (ngModelChange)="formName.set($event)" name="vault_imp_name" />
            </label>
          </div>
          <div class="flex justify-end">
            <button type="button" class="sy-btn sy-btn-primary fs-12" [disabled]="busy()" (click)="importFromWorker()">
              {{ busy() ? 'Harvesting…' : 'Harvest & Import' }}
            </button>
          </div>
        </div>
      }

      @if (vault.profiles().length === 0) {
        <p class="m-0 fs-12 text-[var(--sy-text-muted)]">
          No vaulted credential profiles yet. Add an API key, run a relayed subscription login, or import from an online worker.
        </p>
      } @else {
        <div class="divide-y divide-[var(--sy-hairline)] rounded-[var(--sy-radius-md)] border border-[var(--sy-hairline)]">
          @for (p of vault.profiles(); track p.id) {
            <div class="flex flex-wrap items-center justify-between gap-2 px-3 py-2.5">
              <div class="min-w-0">
                <div class="flex items-center gap-2">
                  <span class="fs-12.5 font-medium text-[var(--sy-text)]">{{ p.name }}</span>
                  <span class="px-1.5 py-0.5 rounded bg-[var(--sy-surface-well)] fs-10.5 uppercase tracking-wide text-[var(--sy-text-secondary)]">{{ p.provider }}</span>
                  <span class="px-1.5 py-0.5 rounded fs-10.5 font-medium" [class]="statusClass(p.status)">{{ p.status }}</span>
                  <span class="fs-11 text-[var(--sy-text-muted)]">{{ p.active_slots }}/{{ p.max_concurrent_slots }} slots</span>
                </div>
                @if (p.cooldown_reason) {
                  <div class="fs-11 text-[var(--sy-text-muted)] mt-0.5">
                    {{ p.cooldown_reason }}
                    @if (p.cooldown_until) {
                      · until {{ p.cooldown_until }}
                    }
                  </div>
                }
              </div>
              <div class="flex items-center gap-1.5">
                @if (p.status === 'cooling_down') {
                  <button type="button" class="sy-btn sy-btn-secondary fs-11" (click)="clearCooldown(p)">Clear Cooldown</button>
                }
                @if (p.status === 'disabled') {
                  <button type="button" class="sy-btn sy-btn-secondary fs-11" (click)="toggleDisabled(p, false)">Enable</button>
                } @else {
                  <button type="button" class="sy-btn sy-btn-secondary fs-11" (click)="toggleDisabled(p, true)">Pause</button>
                }
                <button type="button" class="sy-btn sy-btn-secondary fs-11 text-[var(--sy-danger)]" (click)="deleteProfile(p)">Delete</button>
              </div>
            </div>
          }
        </div>
      }
    </div>
  `,
})
export class CredentialVaultSettingsComponent implements OnInit, OnDestroy {
  readonly vault = inject(CredentialVaultStore);
  private readonly fleet = inject(FleetStore);
  private readonly socket = inject(SyreSocketService);

  readonly providers = VAULT_PROVIDERS;
  readonly onlineWorkers = computed(() => this.fleet.workers().filter((w) => w.status === 'online'));

  readonly mode = signal<'none' | 'api_key' | 'oauth' | 'import'>('none');
  readonly busy = signal(false);
  readonly errorMsg = signal<string | null>(null);

  readonly formProvider = signal<CredentialProviderId>('claude');
  readonly formName = signal('');
  readonly formApiKey = signal('');
  readonly formSlots = signal(2);
  readonly formWorkerId = signal('');

  readonly activeLoginId = signal<string | null>(null);
  readonly loginUrl = signal<string | null>(null);
  readonly loginUserCode = signal<string | null>(null);
  readonly loginNeedsCode = signal(false);
  readonly pastedCode = signal('');
  readonly pastedCallbackUrl = signal('');

  private unsubLogin: (() => void) | null = null;

  ngOnInit(): void {
    void this.vault.refresh();
    this.unsubLogin = this.socket.onAgentLoginEvent((ev: AgentLoginEvent) => {
      if (!this.activeLoginId() || ev.login_id !== this.activeLoginId()) return;
      if (ev.url) this.loginUrl.set(ev.url);
      if (ev.user_code) this.loginUserCode.set(ev.user_code);
      if (ev.needs_code || ev.kind === 'needs_code') this.loginNeedsCode.set(true);
      if (ev.kind === 'done') {
        this.resetLoginState();
        this.mode.set('none');
        void this.vault.refresh();
      } else if (ev.kind === 'error') {
        this.errorMsg.set(ev.message || 'Sign-in failed');
        this.resetLoginState();
      }
    });
  }

  ngOnDestroy(): void {
    this.unsubLogin?.();
  }

  toggleMode(next: 'api_key' | 'oauth' | 'import'): void {
    this.errorMsg.set(null);
    this.mode.set(this.mode() === next ? 'none' : next);
  }

  async saveApiKey(): Promise<void> {
    this.errorMsg.set(null);
    const name = this.formName().trim();
    const apiKey = this.formApiKey().trim();
    if (!name || !apiKey) {
      this.errorMsg.set('Profile name and API key are required.');
      return;
    }
    this.busy.set(true);
    try {
      await this.vault.create({
        name,
        provider: this.formProvider(),
        auth_type: 'api_key',
        api_key: apiKey,
        max_concurrent_slots: this.formSlots(),
      });
      this.formName.set('');
      this.formApiKey.set('');
      this.mode.set('none');
    } catch (err) {
      this.errorMsg.set(err instanceof Error ? err.message : String(err));
    } finally {
      this.busy.set(false);
    }
  }

  async importFromWorker(): Promise<void> {
    this.errorMsg.set(null);
    const name = this.formName().trim();
    if (!name) {
      this.errorMsg.set('Profile name is required.');
      return;
    }
    this.busy.set(true);
    try {
      await this.vault.importFromWorker({
        worker_id: this.formWorkerId() || undefined,
        provider: this.formProvider(),
        name,
        max_concurrent_slots: this.formSlots(),
      });
      this.formName.set('');
      this.mode.set('none');
    } catch (err) {
      this.errorMsg.set(err instanceof Error ? err.message : String(err));
    } finally {
      this.busy.set(false);
    }
  }

  startRelayedLogin(): void {
    this.errorMsg.set(null);
    const name = this.formName().trim();
    if (!name) {
      this.errorMsg.set('Profile name is required.');
      return;
    }
    const loginId = `vault-${Date.now()}-${Math.random().toString(36).slice(2, 8)}`;
    this.activeLoginId.set(loginId);
    this.loginUrl.set(null);
    this.loginUserCode.set(null);
    this.loginNeedsCode.set(false);
    this.socket.startAgentLogin({
      login_id: loginId,
      worker_id: this.formWorkerId() || undefined,
      provider: this.formProvider(),
      profile_name: name,
    });
  }

  copyCodeAndOpen(): void {
    const code = this.loginUserCode();
    if (code && navigator.clipboard) {
      void navigator.clipboard.writeText(code);
    }
    const url = this.loginUrl();
    if (url) window.open(url, '_blank', 'noopener,noreferrer');
  }

  submitCode(): void {
    const id = this.activeLoginId();
    const code = this.pastedCode().trim();
    if (!id || !code) return;
    this.socket.submitAgentLoginCode({ login_id: id, code });
    this.pastedCode.set('');
  }

  submitCallbackUrl(): void {
    const id = this.activeLoginId();
    const cb = this.pastedCallbackUrl().trim();
    if (!id || !cb) return;
    this.socket.submitAgentLoginCallback({ login_id: id, callback_url: cb });
    this.pastedCallbackUrl.set('');
  }

  cancelRelayedLogin(): void {
    const id = this.activeLoginId();
    if (id) this.socket.cancelAgentLogin({ login_id: id });
    this.resetLoginState();
  }

  private resetLoginState(): void {
    this.activeLoginId.set(null);
    this.loginUrl.set(null);
    this.loginUserCode.set(null);
    this.loginNeedsCode.set(false);
    this.pastedCode.set('');
    this.pastedCallbackUrl.set('');
  }

  async clearCooldown(p: CredentialProfileMeta): Promise<void> {
    await this.vault.update(p.id, { clear_cooldown: true });
  }

  async toggleDisabled(p: CredentialProfileMeta, disable: boolean): Promise<void> {
    await this.vault.update(p.id, { status: disable ? 'disabled' : 'active' });
  }

  async deleteProfile(p: CredentialProfileMeta): Promise<void> {
    await this.vault.remove(p.id);
  }

  statusClass(status: string): string {
    switch (status) {
      case 'active':
        return 'bg-emerald-500/15 text-emerald-400';
      case 'cooling_down':
        return 'bg-amber-500/15 text-amber-400';
      case 'expired':
        return 'bg-rose-500/15 text-rose-400';
      default:
        return 'bg-[var(--sy-surface-well)] text-[var(--sy-text-muted)]';
    }
  }
}
