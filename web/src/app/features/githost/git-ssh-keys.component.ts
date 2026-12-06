import { ChangeDetectionStrategy, Component, OnInit, inject, signal } from '@angular/core';
import { FormsModule } from '@angular/forms';
import { IconComponent } from '../../shared/icon.component';
import { ago } from '../auth/devices-logic';
import { GithostApiService } from './githost-api.service';
import { GitSsh, SshKey } from './githost.models';
import { SSH_KEY_HINT } from './githost';

/**
 * Settings → Devices, "Git over SSH": whether the hub serves its hosted repos over SSH
 * (and the host key's fingerprint to check on first connect), and the public keys people
 * sign git in with. Machines need none: they use their fleet identity.
 */
@Component({
  selector: 'sy-git-ssh-keys',
  standalone: true,
  changeDetection: ChangeDetectionStrategy.OnPush,
  imports: [FormsModule, IconComponent],
  template: `
    <section class="mt-5" data-testid="git-ssh-keys" aria-labelledby="git-ssh-title">
      <h3 id="git-ssh-title" class="m-0 mb-1 fs-13 font-semibold text-[var(--sy-text)]">Git over SSH</h3>
      @if (ssh(); as s) {
        @if (s.enabled) {
          <p class="m-0 mb-2 fs-11.5 text-[var(--sy-text-muted)]" data-testid="git-ssh-on">
            The hub serves its repos over SSH on port {{ s.port }}. Host key
            <code class="font-mono-ide select-all">{{ s.fingerprint }}</code>: check it the first time ssh asks.
          </p>
        } @else {
          <p class="m-0 mb-2 fs-11.5 text-[var(--sy-text-muted)]" data-testid="git-ssh-off">
            Off. Set <code class="font-mono-ide">ssh_listen</code> under <code class="font-mono-ide">[git]</code> in hub.toml
            (for example <code class="font-mono-ide">":2222"</code>) and restart the hub. Keys added here work once it is on.
          </p>
        }
      }
      @if (error()) {
        <p role="alert" class="m-0 mb-2 rounded-md bg-[#e05d5d]/10 px-3 py-2 text-[var(--sy-red)]">{{ error() }}</p>
      }
      <ul class="list-none m-0 p-0 divide-y divide-[var(--sy-hairline)]" aria-label="SSH keys">
        @for (k of keys(); track k.id) {
          <li class="flex items-center gap-3 py-2" [attr.data-ssh-key]="k.fingerprint">
            <span class="text-[var(--sy-text-muted)]"><app-icon name="key" [size]="14" /></span>
            <div class="flex-1 min-w-0">
              <div class="truncate font-medium text-[var(--sy-text)]">{{ k.name }}</div>
              <div class="fs-11 text-[var(--sy-text-muted)] truncate">
                <span class="font-mono-ide">{{ k.fingerprint }}</span> ·
                {{ k.last_used_at ? 'used ' + ago(k.last_used_at) : 'never used' }}
              </div>
            </div>
            <button type="button" class="sy-btn sy-btn-sm text-[var(--sy-red)]" [attr.aria-label]="'Remove SSH key ' + k.name"
              [disabled]="busy()" (click)="remove(k)">Remove</button>
          </li>
        } @empty {
          <li class="py-2 fs-11.5 text-[var(--sy-text-muted)]">No SSH keys yet.</li>
        }
      </ul>
      <form class="mt-2 flex flex-col gap-2" (ngSubmit)="add()" data-testid="add-ssh-key">
        <label class="flex flex-col gap-1 fs-11 text-[var(--sy-text-muted)]">Public key (one line, as <code class="font-mono-ide">{{ hint }}</code> prints it)
          <textarea name="public_key" rows="2" spellcheck="false" class="sy-field sy-field-sm font-mono-ide fs-11"
            placeholder="ssh-ed25519 AAAA… me@laptop" [ngModel]="draftKey()" (ngModelChange)="draftKey.set($event)"></textarea>
        </label>
        <div class="flex gap-2">
          <input name="name" class="sy-field sy-field-sm flex-1 min-w-0" maxlength="100" aria-label="Key name"
            placeholder="Name (defaults to the key's comment)" [ngModel]="draftName()" (ngModelChange)="draftName.set($event)" />
          <button type="submit" class="sy-btn sy-btn-sm sy-btn-primary" [disabled]="busy() || !draftKey().trim()">Add key</button>
        </div>
      </form>
    </section>
  `,
})
export class GitSshKeysComponent implements OnInit {
  private readonly api = inject(GithostApiService);
  readonly ssh = signal<GitSsh | null>(null);
  readonly keys = signal<SshKey[]>([]);
  readonly draftKey = signal('');
  readonly draftName = signal('');
  readonly busy = signal(false);
  readonly error = signal('');
  readonly hint = SSH_KEY_HINT;
  readonly ago = ago;

  ngOnInit(): void {
    void this.load();
  }

  async load(): Promise<void> {
    try {
      const [ssh, keys] = await Promise.all([this.api.ssh(), this.api.listKeys()]);
      this.ssh.set(ssh);
      this.keys.set(keys);
    } catch (err) {
      this.error.set(err instanceof Error ? err.message : String(err));
    }
  }

  async add(): Promise<void> {
    if (this.busy() || !this.draftKey().trim()) return;
    await this.run(async () => {
      const k = await this.api.addKey(this.draftName().trim(), this.draftKey().trim());
      this.keys.update((cur) => [...cur, k]);
      this.draftKey.set('');
      this.draftName.set('');
    });
  }

  async remove(k: SshKey): Promise<void> {
    await this.run(async () => {
      await this.api.deleteKey(k.id);
      this.keys.update((cur) => cur.filter((x) => x.id !== k.id));
    });
  }

  private async run(fn: () => Promise<void>): Promise<void> {
    this.busy.set(true);
    this.error.set('');
    try {
      await fn();
    } catch (err) {
      this.error.set(err instanceof Error ? err.message : String(err));
    } finally {
      this.busy.set(false);
    }
  }
}
