import { ChangeDetectionStrategy, Component, computed, inject, output, signal } from '@angular/core';
import { UpdateMachine } from '../../core/models/update.models';
import { UpdateStore, busyLine, clock } from '../../core/state/update.store';
import { IconComponent } from '../../shared/icon.component';
import { ModalDialogComponent } from '../../shared/modal-dialog.component';

/** One line for a machine's update state. */
export function machineLine(m: UpdateMachine, current: string): string {
  switch (m.state) {
    case 'current':
      return `On ${current}`;
    case 'offline':
      return m.version ? `Offline (${m.version}); updates when it reconnects` : 'Offline; updates when it reconnects';
    case 'waiting': {
      const busy = busyLine(m);
      return busy ? `Waiting to update: ${busy}` : 'Updates in a moment';
    }
    case 'updating':
      if (m.total && m.done) return `${m.detail || 'Downloading'} ${Math.min(100, Math.round((m.done / m.total) * 100))}%`;
      return m.detail || 'Updating';
    case 'restarting':
      return m.detail || 'Restarting on the new version';
    case 'failed':
      return m.detail || 'The update failed; it is tried again later';
    case 'unsupported':
      return m.detail || 'Cannot update itself';
  }
}

/**
 * Check for Updates… (SYR-AXR9K). Opening it checks syre.dev at once. Updates are
 * mandatory: there is no Skip, only Update now or letting busy machines finish first
 * (until the deadline). Reached from the Syre menu (macOS), the tray (Windows, Linux),
 * ⌘K, Settings and /updates.
 */
@Component({
  selector: 'sy-update-dialog',
  standalone: true,
  changeDetection: ChangeDetectionStrategy.OnPush,
  imports: [ModalDialogComponent, IconComponent],
  template: `
    <app-modal-dialog
      labelledBy="sy-update-title"
      panelClass="w-full max-w-lg rounded-[var(--sy-radius-xl)] bg-[var(--sy-surface-2)] p-5 space-y-4 shadow-[var(--sy-shadow-popover)]"
      (close)="close.emit()"
    >
      <div data-dialog-header class="flex items-start gap-3">
        <span class="mt-0.5 text-[var(--sy-blue)]"><app-icon name="release" [size]="16" /></span>
        <div class="flex-1 min-w-0">
          <h2 id="sy-update-title" class="fs-14 font-semibold text-[var(--sy-text)]">Software update</h2>
          <p class="fs-12 text-[var(--sy-text-secondary)]" data-testid="update-current">Syre {{ st()?.current || '…' }} is running.</p>
        </div>
        <button type="button" class="sy-icon-btn sy-icon-btn-sm" aria-label="Close" (click)="close.emit()">
          <app-icon name="close" [size]="13" />
        </button>
      </div>

      <div class="rounded-[var(--sy-radius-md)] bg-[var(--sy-surface-1)] p-3 space-y-2" role="status" aria-live="polite" data-testid="update-state">
        @switch (st()?.phase) {
          @case ('checking') {
            <div class="flex items-center gap-2.5 fs-12.5 text-[var(--sy-text-secondary)]">
              <span class="sy-spinner" style="width: 13px; height: 13px"></span>
              <span>Checking syre.dev for a newer version…</span>
            </div>
          }
          @case ('downloading') {
            <div class="space-y-1.5">
              <div class="fs-12.5 text-[var(--sy-text)]">{{ st()?.detail || 'Downloading Syre ' + st()?.latest }}</div>
              <div class="h-1.5 rounded-full bg-[var(--sy-surface-3)] overflow-hidden">
                <div class="h-full bg-[var(--sy-blue)] transition-[width]" [style.width.%]="downloadPct()"></div>
              </div>
            </div>
          }
          @case ('restarting') {
            <div class="flex items-center gap-2.5 fs-12.5 text-[var(--sy-text)]">
              <span class="sy-spinner" style="width: 13px; height: 13px"></span>
              <span>{{ st()?.detail || 'Restarting Syre on the new version' }}. This page reconnects by itself.</span>
            </div>
          }
          @case ('up_to_date') {
            <div class="flex items-center gap-2 fs-12.5 text-[var(--sy-text)]">
              <span class="text-[var(--sy-green)]"><app-icon name="check-circle" [size]="14" /></span>
              <span>Syre is up to date.</span>
            </div>
          }
          @case ('no_release') {
            <div class="fs-12.5 text-[var(--sy-text-secondary)]">No Syre release has been published on syre.dev yet.</div>
          }
          @case ('unsupported') {
            <div class="space-y-1">
              <div class="fs-12.5 text-[var(--sy-text)]">Syre {{ st()?.latest }} is available.</div>
              <div class="fs-12 text-[var(--sy-text-secondary)]">{{ st()?.detail }}</div>
            </div>
          }
          @case ('failed') {
            <div class="flex items-start gap-2 fs-12.5 text-[var(--sy-text)]">
              <span class="mt-0.5 text-[var(--sy-red)]"><app-icon name="alert" [size]="14" /></span>
              <span>{{ st()?.error }}</span>
            </div>
          }
          @default {
            <div class="fs-12.5 text-[var(--sy-text-secondary)]">Checking for updates…</div>
          }
        }
        @if (st()?.latest && st()?.available && st()?.notes_url) {
          <a class="fs-12 text-[var(--sy-blue)] hover:underline" [href]="st()?.notes_url" target="_blank" rel="noopener noreferrer">What's new in {{ st()?.latest }}</a>
        }
      </div>

      @if (machines().length) {
        <div class="space-y-1.5" data-testid="update-machines">
          <div class="fs-11.5 font-semibold uppercase tracking-wide text-[var(--sy-text-muted)]">Machines</div>
          <ul class="space-y-1">
            @for (m of machines(); track m.worker_id) {
              <li class="flex items-start gap-2 fs-12.5" [attr.data-state]="m.state">
                <span class="mt-1.5 h-2 w-2 rounded-full shrink-0" [class]="dot(m.state)"></span>
                <span class="font-medium text-[var(--sy-text)] shrink-0">{{ m.name }}</span>
                <span class="text-[var(--sy-text-secondary)] min-w-0">{{ line(m) }}@if (m.queued) {<span> · {{ m.queued }} message{{ m.queued === 1 ? '' : 's' }} waiting</span>}</span>
              </li>
            }
          </ul>
        </div>
      }

      @if (store.closed().length && st()?.deadline) {
        <p class="fs-12 text-[var(--sy-text-secondary)]" data-testid="update-deadline">
          Busy machines finish their current work first and update when idle, at the latest in {{ countdown() }}.
          New work for them waits until they are back.
        </p>
      }

      @if (settingsOpen()) {
        <div class="rounded-[var(--sy-radius-md)] border border-[var(--sy-hairline)] p-3 space-y-2.5 fs-12.5" data-testid="update-settings">
          <label class="flex items-center gap-2">
            <span class="flex-1">Update busy machines anyway after</span>
            <input type="number" min="0" max="1440" class="sy-field sy-field-sm w-20" [value]="deadline()" (input)="deadline.set(+$any($event.target).value)" />
            <span>minutes</span>
          </label>
          <label class="flex items-center gap-2">
            <input type="checkbox" [checked]="autoResume()" (change)="autoResume.set($any($event.target).checked)" />
            <span>Interrupted chats continue on their own after an update</span>
          </label>
          <div class="flex justify-end">
            <button type="button" class="sy-btn sy-btn-sm" [disabled]="store.busy()" (click)="saveSettings()">Save</button>
          </div>
        </div>
      }

      @if (store.error()) {
        <p class="fs-12 text-[var(--sy-red)]">{{ store.error() }}</p>
      }

      <div class="flex items-center gap-1.5 pt-1">
        <button type="button" class="sy-btn sy-btn-sm sy-btn-soft" data-testid="update-settings-toggle" (click)="toggleSettings()">Settings</button>
        <span class="flex-1"></span>
        <button type="button" class="sy-btn sy-btn-sm" data-testid="update-check" [disabled]="checking()" (click)="store.check()">Check again</button>
        @if (canUpdateNow()) {
          <button type="button" class="sy-btn sy-btn-sm sy-btn-primary" data-testid="update-now" [disabled]="store.busy()" (click)="store.updateNow()">Update now</button>
        } @else {
          <button type="button" class="sy-btn sy-btn-sm sy-btn-primary" (click)="close.emit()">Done</button>
        }
      </div>
    </app-modal-dialog>
  `,
})
export class UpdateDialogComponent {
  readonly store = inject(UpdateStore);
  readonly close = output<void>();

  readonly st = this.store.status;
  readonly settingsOpen = signal(false);
  readonly deadline = signal(10);
  readonly autoResume = signal(true);

  readonly machines = computed(() => {
    const ms = this.st()?.machines ?? [];
    // Machines an update concerns first, then the rest by name.
    const rank = (m: UpdateMachine) => (m.state === 'current' ? 2 : m.state === 'offline' ? 1 : 0);
    return [...ms].sort((a, b) => rank(a) - rank(b) || a.name.localeCompare(b.name));
  });
  readonly checking = computed(() => this.st()?.phase === 'checking' || this.st()?.phase === 'downloading');
  readonly downloadPct = computed(() => {
    const s = this.st();
    return s?.total ? Math.min(100, Math.round(((s.done ?? 0) / s.total) * 100)) : 5;
  });
  readonly countdown = computed(() => clock(this.store.secondsLeft()));
  /** Update now does something: the hub is behind and can update, or machines wait. */
  readonly canUpdateNow = computed(() => {
    const s = this.st();
    if (!s) return false;
    if (s.phase === 'restarting' || s.phase === 'downloading' || s.phase === 'checking') return false;
    const hubBehind = s.available && s.updatable && s.phase !== 'unsupported';
    return hubBehind || this.store.pending().some((m) => m.state === 'waiting' || m.state === 'failed');
  });

  constructor() {
    // Opening the dialog checks at once.
    void this.store.load().then(() => this.store.check());
  }

  line(m: UpdateMachine): string {
    return machineLine(m, this.st()?.current ?? '');
  }

  dot(state: string): string {
    switch (state) {
      case 'current':
        return 'bg-[var(--sy-green)]';
      case 'failed':
        return 'bg-[var(--sy-red)]';
      case 'offline':
      case 'unsupported':
        return 'bg-[var(--sy-text-muted)]';
      default:
        return 'bg-[var(--sy-amber)]';
    }
  }

  toggleSettings(): void {
    const s = this.st()?.settings;
    if (s) {
      this.deadline.set(s.deadline_minutes);
      this.autoResume.set(s.auto_resume);
    }
    this.settingsOpen.update((v) => !v);
  }

  async saveSettings(): Promise<void> {
    await this.store.saveSettings({ deadline_minutes: Math.max(0, Math.round(this.deadline() || 0)), auto_resume: this.autoResume() });
    if (!this.store.error()) this.settingsOpen.set(false);
  }
}
