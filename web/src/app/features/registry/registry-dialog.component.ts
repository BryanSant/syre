import { ChangeDetectionStrategy, Component, OnInit, inject, input, output, signal } from '@angular/core';
import { Project } from '../../core/models/syre.models';
import { ConfirmDialogService } from '../../shared/confirm-dialog/confirm-dialog.service';
import { IconComponent } from '../../shared/icon.component';
import { ModalDialogComponent } from '../../shared/modal-dialog.component';
import { formatBytes } from '../../shared/machines/machine-specs';
import { RegistryApiService } from './registry-api.service';
import { RegistryProject, RegistryRepository, RegistryTag, pullCommand, registryHost, shortDigest } from './registry.models';

/**
 * A project's images in the hub's OCI registry (docs/design/registry.md): each repository
 * with its tags, the digest and size each names, the command that pulls it, and a way to
 * delete a tag. Pushing is done by builds and container tools (`docker login <hub>` with a
 * Syre token as the password).
 */
@Component({
  selector: 'sy-registry-dialog',
  standalone: true,
  changeDetection: ChangeDetectionStrategy.OnPush,
  imports: [ModalDialogComponent, IconComponent],
  template: `
    <app-modal-dialog labelledBy="sy-registry-title" panelClass="w-full max-w-3xl rounded-[var(--sy-radius-xl)] bg-[var(--sy-surface-2)] p-5 max-h-[86vh] overflow-y-auto" (close)="close.emit()">
      <div data-dialog-header class="flex items-start gap-3 mb-3">
        <div class="flex-1 min-w-0">
          <h2 id="sy-registry-title" class="m-0 fs-15 font-semibold">Registry</h2>
          <p class="m-0 mt-1 fs-12 text-[var(--sy-text-secondary)] truncate">{{ project().name }}: images named <span class="font-mono-ide">{{ host }}/{{ view()?.key ?? '…' }}/&lt;name&gt;</span></p>
        </div>
        <button type="button" class="sy-icon-btn" aria-label="Close" (click)="close.emit()"><app-icon name="close" [size]="15" /></button>
      </div>

      @if (error()) {
        <p role="alert" class="m-0 mb-3 rounded-[var(--sy-radius-md)] bg-[var(--sy-red-soft)] px-3 py-2 fs-12 text-[var(--sy-red)]">{{ error() }}</p>
      }

      @if (view(); as v) {
        @if (v.repositories.length === 0) {
          <div class="fs-12.5 text-[var(--sy-text-muted)]" data-testid="registry-empty">
            <p class="m-0">No images yet. Sign a container tool in with a Syre token as the password, then push:</p>
            <p class="m-0 mt-1 font-mono-ide select-all">docker login {{ host }}</p>
            <p class="m-0 mt-1 font-mono-ide select-all">docker push {{ host }}/{{ v.key }}/api:v1</p>
          </div>
        } @else {
          <ul class="m-0 p-0 list-none flex flex-col gap-2" data-testid="registry-repositories">
            @for (r of v.repositories; track r.id) {
              <li class="rounded-[var(--sy-radius-lg)] bg-[var(--sy-surface-1)] p-3" [attr.data-testid]="'registry-repo-' + r.name">
                <h3 class="m-0 fs-13 font-semibold font-mono-ide truncate">{{ r.name }}</h3>
                @if (r.tags.length === 0) {
                  <p class="m-0 mt-1 fs-11.5 text-[var(--sy-text-muted)]">No tags (untagged images go a day after they were pushed).</p>
                }
                <ul class="m-0 mt-1.5 p-0 list-none flex flex-col gap-1">
                  @for (t of r.tags; track t.name) {
                    <li class="flex flex-wrap items-center gap-2 fs-11.5" [attr.data-testid]="'registry-tag-' + r.name + ':' + t.name">
                      <span class="font-mono-ide font-semibold">{{ t.name }}</span>
                      <span class="font-mono-ide text-[var(--sy-text-muted)]" [attr.title]="t.digest">{{ short(t.digest) }}</span>
                      <span class="text-[var(--sy-text-muted)]">{{ size(t.size) }}</span>
                      <span class="flex-1 min-w-0 font-mono-ide text-[var(--sy-text-secondary)] select-all truncate" [attr.title]="pull(r, t)">{{ pull(r, t) }}</span>
                      <button type="button" class="sy-icon-btn sy-icon-btn-sm" [disabled]="busy()" [attr.aria-label]="'Delete tag ' + r.name + ':' + t.name"
                        [attr.data-testid]="'registry-delete-' + r.name + ':' + t.name" (click)="deleteTag(r, t)"><app-icon name="trash" [size]="12" /></button>
                    </li>
                  }
                </ul>
              </li>
            }
          </ul>
        }
        <p class="m-0 mt-3 fs-11 text-[var(--sy-text-muted)]">
          Docker and podman need HTTPS for a registry that is not on this machine: pull from elsewhere once the hub has HTTPS (Tailscale Serve, a reverse proxy), or tell them the hub is an insecure registry. Machines of the fleet need neither: syred speaks to the hub itself.
        </p>
      } @else if (!error()) {
        <p class="m-0 fs-12.5 text-[var(--sy-text-muted)]">Loading…</p>
      }
    </app-modal-dialog>
  `,
})
export class RegistryDialogComponent implements OnInit {
  readonly project = input.required<Project>();
  readonly close = output<void>();
  private readonly api = inject(RegistryApiService);
  private readonly confirmDialog = inject(ConfirmDialogService);
  readonly view = signal<RegistryProject | null>(null);
  readonly error = signal('');
  readonly busy = signal(false);
  readonly host = registryHost();
  readonly short = shortDigest;
  readonly size = formatBytes;

  ngOnInit(): void {
    void this.load();
  }

  pull(r: RegistryRepository, t: RegistryTag): string {
    return pullCommand(this.host, r, t);
  }

  async load(): Promise<void> {
    try {
      this.view.set(await this.api.project(this.project().id));
      this.error.set('');
    } catch (err) {
      this.error.set(err instanceof Error ? err.message : String(err));
    }
  }

  async deleteTag(r: RegistryRepository, t: RegistryTag): Promise<void> {
    const ok = await this.confirmDialog.confirm({
      title: 'Delete tag?',
      message: `Delete ${r.name}:${t.name}? The image goes once no other tag or index names it.`,
      confirmLabel: 'Delete tag',
      danger: true,
    });
    if (!ok) return;
    this.busy.set(true);
    try {
      await this.api.deleteTag(r.id, t.name);
      await this.load();
    } catch (err) {
      this.error.set(err instanceof Error ? err.message : String(err));
    } finally {
      this.busy.set(false);
    }
  }
}
