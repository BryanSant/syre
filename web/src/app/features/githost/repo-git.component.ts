import { ChangeDetectionStrategy, Component, inject, input, signal } from '@angular/core';
import { FormsModule } from '@angular/forms';
import { Repo } from '../../core/models/syre.models';
import { FleetStore } from '../../core/state/fleet.store';
import { GithostApiService } from './githost-api.service';
import { mirrorSummary } from './githost';

/**
 * A hosted repo's git line in Projects and repos: its SSH URL when the hub serves SSH, and
 * its mirror on a machine (which one, how far behind the hub it is).
 */
@Component({
  selector: 'sy-repo-git',
  standalone: true,
  changeDetection: ChangeDetectionStrategy.OnPush,
  imports: [FormsModule],
  template: `
    @let r = repo();
    @if (r.ssh_url) {
      <p class="m-0 fs-11 text-[var(--sy-text-muted)]" [attr.data-testid]="'repo-ssh-url-' + r.sid">
        Over SSH: <span class="font-mono-ide select-all">git clone {{ r.ssh_url }}</span> (add your key under Settings → Devices)
      </p>
    }
    <div class="mt-0.5 flex flex-wrap items-center gap-2 fs-11 text-[var(--sy-text-muted)]">
      <label class="flex items-center gap-1">Mirror on
        <select class="sy-field sy-field-sm fs-11 py-0.5" [attr.aria-label]="'Mirror of repo ' + r.name"
          [attr.data-testid]="'repo-mirror-' + r.sid" [disabled]="busy()"
          [ngModel]="r.mirror?.machine_id ?? ''" (ngModelChange)="setMirror($event)">
          <option value="">No mirror</option>
          @for (w of fleet.workers(); track w.id) {
            <option [value]="w.id">{{ w.name }}</option>
          }
        </select>
      </label>
      @if (r.mirror; as m) {
        <span [style.color]="m.state === 'failed' ? 'var(--sy-red)' : null" [attr.data-testid]="'repo-mirror-state-' + r.sid"
          [attr.title]="m.path ?? ''">{{ summary(m) }}</span>
      }
      @if (error()) {
        <span role="alert" class="text-[var(--sy-red)]">{{ error() }}</span>
      }
    </div>
  `,
})
export class RepoGitComponent {
  readonly repo = input.required<Repo>();
  readonly fleet = inject(FleetStore);
  private readonly api = inject(GithostApiService);
  readonly busy = signal(false);
  readonly error = signal('');
  readonly summary = mirrorSummary;

  async setMirror(machine: string): Promise<void> {
    const r = this.repo();
    this.busy.set(true);
    this.error.set('');
    try {
      const mirror = await this.api.setMirror(r.id, machine);
      this.fleet.upsertRepo({ ...r, mirror: mirror ?? undefined });
    } catch (err) {
      this.error.set(err instanceof Error ? err.message : String(err));
    } finally {
      this.busy.set(false);
    }
  }
}
