import { ChangeDetectionStrategy, Component, OnInit, inject, signal } from '@angular/core';
import { StallSettings } from '../core/models/syre.models';
import { ApiClientService } from '../core/services/api-client.service';

/** The ladder's minute thresholds, in the order they apply. */
export const STALL_FIELDS: ReadonlyArray<{ key: Exclude<keyof StallSettings, 'note_user_sessions'>; label: string; hint: string }> = [
  { key: 'quiet_minutes', label: 'Quiet before the first note', hint: 'No progress this long: Syre sends the session the facts.' },
  { key: 'interrupt_minutes', label: 'Interrupt an inert command after', hint: 'Automatic work only, and never a command that still does I/O.' },
  { key: 'second_note_minutes', label: 'Second note after', hint: 'Minutes after the first note, still with no progress.' },
  { key: 'third_note_minutes', label: 'Third note after', hint: 'Minutes after the second note.' },
  { key: 'orchestrator_minutes', label: 'Wake the Orchestrator after', hint: 'Automatic work: minutes after the third note.' },
  { key: 'end_minutes', label: 'End as stalled after', hint: 'Automatic work: minutes after the Orchestrator was woken.' },
  { key: 'max_wait_minutes', label: 'Declared waiting per attempt', hint: 'Automatic work: the cap on wait_for / waiting_on per attempt.' },
];

/**
 * Settings → Stalled sessions (docs/design/stall-handling.md): when Syre notes, interrupts,
 * wakes the Orchestrator about and ends a session that makes no progress.
 */
@Component({
  selector: 'sy-stall-settings',
  standalone: true,
  changeDetection: ChangeDetectionStrategy.OnPush,
  template: `
    <section class="rounded-[var(--sy-radius-lg)] bg-[var(--sy-surface-card)] p-4 space-y-3 fs-12" data-testid="settings-stall" aria-labelledby="sy-stall-title">
      <div id="sy-stall-title" class="fs-11 font-semibold uppercase tracking-wider text-[var(--sy-text-muted)]">Stalled sessions</div>
      <p class="m-0 fs-11.5 text-[var(--sy-text-muted)]">
        A session that shows no progress gets notes with the facts. Automatic work also gets an interrupt of an inert command, one Orchestrator wake, and then ends as stalled. Sessions that declare a wait are left alone until its deadline.
      </p>
      @if (draft(); as d) {
        <div class="grid grid-cols-[1fr_auto] items-center gap-x-2 gap-y-1.5">
          @for (f of fields; track f.key) {
            <label [for]="'sy-stall-' + f.key" class="text-[var(--sy-text)]" [title]="f.hint">{{ f.label }}</label>
            <span class="flex items-center gap-1.5">
              <input [id]="'sy-stall-' + f.key" type="number" min="1" class="sy-field sy-field-sm w-20 font-mono-ide" [attr.data-testid]="'stall-' + f.key" [value]="d[f.key]" (input)="set(f.key, $any($event.target).value)" />
              <span class="fs-10.5 text-[var(--sy-text-muted)]">min</span>
            </span>
          }
        </div>
        <label class="flex items-center gap-2 text-[var(--sy-text)]">
          <input type="checkbox" data-testid="stall-note-user" [checked]="d.note_user_sessions" (change)="setNoteUser($any($event.target).checked)" />
          Also send notes to the sessions I drive myself
        </label>
        <div class="flex items-center gap-2">
          <button type="button" class="sy-btn sy-btn-sm sy-btn-primary" data-testid="stall-save" [disabled]="saving()" (click)="save()">Save</button>
          @if (note()) {
            <span class="fs-11 text-[#9ece6a]" role="status">{{ note() }}</span>
          }
        </div>
      } @else if (!error()) {
        <p class="m-0 text-[var(--sy-text-muted)]">Loading…</p>
      }
      @if (error()) {
        <p class="m-0 fs-11.5 text-[var(--sy-red)]" role="alert">{{ error() }}</p>
      }
    </section>
  `,
})
export class StallSettingsComponent implements OnInit {
  private readonly api = inject(ApiClientService);

  readonly fields = STALL_FIELDS;
  readonly draft = signal<StallSettings | null>(null);
  readonly saving = signal(false);
  readonly note = signal('');
  readonly error = signal('');

  async ngOnInit(): Promise<void> {
    try {
      const s = await this.api.getSettings();
      if (s.stall) this.draft.set({ ...s.stall });
    } catch (e) {
      this.error.set(e instanceof Error ? e.message : 'Could not load the stall settings');
    }
  }

  set(key: Exclude<keyof StallSettings, 'note_user_sessions'>, v: string): void {
    this.draft.update((d) => (d ? { ...d, [key]: Math.round(Number(v)) || 0 } : d));
    this.note.set('');
  }

  setNoteUser(on: boolean): void {
    this.draft.update((d) => (d ? { ...d, note_user_sessions: on } : d));
    this.note.set('');
  }

  async save(): Promise<void> {
    const d = this.draft();
    if (!d) return;
    this.saving.set(true);
    this.error.set('');
    try {
      const saved = await this.api.updateSettings({ stall: d });
      if (saved.stall) this.draft.set({ ...saved.stall });
      this.note.set('Saved');
    } catch (e) {
      this.error.set(e instanceof Error ? e.message : 'Could not save the stall settings');
    } finally {
      this.saving.set(false);
    }
  }
}
