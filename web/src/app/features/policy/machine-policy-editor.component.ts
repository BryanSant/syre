import { ChangeDetectionStrategy, Component, computed, effect, inject, input, signal, untracked } from '@angular/core';
import { MachinePolicy, WorkClass, Worker } from '../../core/models/syre.models';
import { ApiClientService } from '../../core/services/api-client.service';
import { CapacityBarComponent, formatGB } from '../../shared/capacity-bar.component';
import { SHARE_PRESETS } from '../../shared/share-dial.component';
import { DAYS, PolicyDraft, WORK_CLASSES, draftFromPolicy, policyFromDraft, roleAllows, roleWork, timeZones } from './machine-policy';

/**
 * A machine's policy (SYR-V4RER): every field of protocol.MachinePolicy but the role,
 * which machine detail edits on its own row. Saved with PUT /api/workers/{id}/policy;
 * the hub's validation errors show here.
 */
@Component({
  selector: 'sy-machine-policy-editor',
  standalone: true,
  changeDetection: ChangeDetectionStrategy.OnPush,
  imports: [CapacityBarComponent],
  host: { class: 'block' },
  template: `
    <form novalidate class="flex flex-col gap-3 fs-11.5" data-testid="machine-policy" (submit)="$event.preventDefault(); save()">
      <div class="rounded-[var(--sy-radius-md)] bg-[var(--sy-surface-2)] border border-[var(--sy-hairline)] p-3 flex flex-col gap-2.5" data-testid="policy-share-section">
        <div class="flex items-center justify-between gap-2">
          <div>
            <div class="font-semibold text-[var(--sy-text)]">Syre Share</div>
            <div class="fs-10.5 text-[var(--sy-text-muted)]">How much of {{ worker().name }} Syre may use for agents and builds</div>
          </div>
          <span class="font-mono-ide fs-13 font-semibold text-[var(--sy-text)]" data-testid="policy-share-value">{{ d().sharePct }}%</span>
        </div>

        <div class="flex flex-wrap gap-1.5">
          @for (p of sharePresets; track p.id) {
            <button
              type="button"
              class="sy-btn sy-btn-sm"
              [class.sy-btn-soft]="d().sharePct === p.pct"
              [class.!text-[var(--sy-blue)]]="d().sharePct === p.pct"
              [attr.data-testid]="'policy-share-preset-' + p.id"
              (click)="set('sharePct', p.pct)"
            >
              {{ p.label }} {{ p.pct }}%
            </button>
          }
        </div>

        <input
          type="range"
          min="0"
          max="100"
          step="5"
          class="w-full accent-[var(--sy-blue)]"
          data-testid="policy-share-slider"
          [value]="d().sharePct"
          (input)="set('sharePct', +$any($event.target).value)"
        />

        @if (previewTotalMB() > 0) {
          <div class="flex items-center gap-2.5">
            <sy-capacity-bar
              class="flex-1"
              [totalMB]="previewTotalMB()"
              [usedMB]="worker().metrics?.mem_used_mb ?? 0"
              [syreMB]="0"
              [reservedMB]="previewReservedMB()"
            />
            <span class="fs-10.5 font-mono-ide text-[var(--sy-text-muted)] shrink-0">
              {{ formatGB(previewReservedMB()) }} reserved
            </span>
          </div>
        }

        <div class="border-t border-[var(--sy-hairline)] pt-2 flex flex-col gap-1.5">
          <label class="flex items-center justify-between gap-2 cursor-pointer">
            <span class="font-medium text-[var(--sy-text)]">Boost when I'm away</span>
            <input
              type="checkbox"
              data-testid="policy-boost-away"
              [checked]="d().boostWhenAway"
              (change)="set('boostWhenAway', $any($event.target).checked)"
            />
          </label>
          <p class="m-0 fs-10.5 text-[var(--sy-text-muted)]">
            Automatically expands to {{ d().awaySharePct }}% after {{ Math.round(d().awayAfterS / 60) }}m without keyboard/mouse activity, and holds smoothly when you return.
          </p>
          @if (d().boostWhenAway) {
            <div class="flex flex-wrap items-center gap-3 pt-0.5">
              <label class="inline-flex items-center gap-1.5 text-[var(--sy-text-secondary)]">
                Away share
                <select class="sy-field sy-field-sm" data-testid="policy-away-share" [value]="d().awaySharePct" (change)="set('awaySharePct', +$any($event.target).value)">
                  <option [value]="75">75%</option>
                  <option [value]="100">100%</option>
                </select>
              </label>
              <label class="inline-flex items-center gap-1.5 text-[var(--sy-text-secondary)]">
                Idle delay
                <select class="sy-field sy-field-sm" data-testid="policy-away-after" [value]="d().awayAfterS" (change)="set('awayAfterS', +$any($event.target).value)">
                  <option [value]="180">3 minutes</option>
                  <option [value]="300">5 minutes</option>
                  <option [value]="600">10 minutes</option>
                  <option [value]="900">15 minutes</option>
                </select>
              </label>
            </div>
          }
        </div>
      </div>

      <details class="rounded-[var(--sy-radius-md)] border border-[var(--sy-hairline)] px-3 py-2" data-testid="policy-advanced">
        <summary class="cursor-pointer select-none font-medium text-[var(--sy-text-secondary)]">Advanced overrides (RAM, CPU, load, sessions, quiet hours)</summary>
        <div class="flex flex-col gap-2.5 pt-2.5">
      <div class="grid grid-cols-2 sm:grid-cols-3 gap-2">
        <label class="flex flex-col gap-0.5 text-[var(--sy-text-muted)]">
          <span>Max sessions</span>
          <input type="number" min="0" step="1" class="sy-field sy-field-sm" data-testid="policy-max-sessions" placeholder="no limit" [value]="d().maxSessions" (input)="set('maxSessions', $any($event.target).value)" />
        </label>
        <label class="flex flex-col gap-0.5 text-[var(--sy-text-muted)]">
          <span>Max load average</span>
          <input type="number" min="0" step="0.1" class="sy-field sy-field-sm" data-testid="policy-max-loadavg" placeholder="no limit" [value]="d().maxLoadAvg" (input)="set('maxLoadAvg', $any($event.target).value)" />
        </label>
        <label class="flex flex-col gap-0.5 text-[var(--sy-text-muted)]">
          <span>Cores kept for you</span>
          <input type="number" min="0" step="0.5" class="sy-field sy-field-sm" data-testid="policy-reserve-cpu" placeholder="none" [value]="d().reserveCpu" (input)="set('reserveCpu', $any($event.target).value)" />
        </label>
        <label class="flex flex-col gap-0.5 text-[var(--sy-text-muted)]">
          <span>Free RAM (MB)</span>
          <input type="number" min="0" step="256" class="sy-field sy-field-sm" data-testid="policy-min-free-ram" placeholder="none" [value]="d().minFreeRamMb" (input)="set('minFreeRamMb', $any($event.target).value)" />
        </label>
        <label class="flex flex-col gap-0.5 text-[var(--sy-text-muted)]">
          <span>Reserved RAM (MB)</span>
          <input type="number" min="0" step="256" class="sy-field sy-field-sm" data-testid="policy-reserve-ram" placeholder="none" [value]="d().reserveRamMb" (input)="set('reserveRamMb', $any($event.target).value)" />
        </label>
      </div>
      <p class="m-0 text-[var(--sy-text-muted)]">RAM kept free comes on top of the guardrails' survival reserve, never instead of it.</p>

      <fieldset class="flex flex-wrap items-center gap-3 m-0 p-0 border-0" data-testid="policy-work">
        <legend class="text-[var(--sy-text-muted)] mb-1">Runs</legend>
        @for (c of workClasses; track c.id) {
          <label class="inline-flex items-center gap-1.5" [class.text-[var(--sy-text)]]="canRun(c.id)" [class.text-[var(--sy-text-muted)]]="!canRun(c.id)">
            <input type="checkbox" [attr.data-testid]="'policy-work-' + c.id" [checked]="workOn(c.id)" [disabled]="!canRun(c.id)" (change)="toggleWork(c.id, $any($event.target).checked)" />
            {{ c.label }}
          </label>
        }
        @if (role() === 'serving') {
          <span class="basis-full fs-10.5 text-[var(--sy-text-muted)]" data-testid="policy-work-note">A serving machine takes deploys only.</span>
        } @else if (role() === 'control_only') {
          <span class="basis-full fs-10.5 text-[var(--sy-text-muted)]" data-testid="policy-work-note">A control-only machine runs no work.</span>
        }
      </fieldset>

      <fieldset class="flex flex-col gap-1.5 m-0 p-0 border-0" data-testid="policy-quiet-hours">
        <legend class="text-[var(--sy-text-muted)] mb-1">Quiet hours: no new work</legend>
        @for (w of d().quietHours; track $index; let i = $index) {
          <div class="flex flex-wrap items-center gap-1.5">
            <input type="time" class="sy-field sy-field-sm" [attr.aria-label]="'Quiet window ' + (i + 1) + ' start'" [attr.data-testid]="'quiet-start-' + i" [value]="w.start" (input)="setWindow(i, 'start', $any($event.target).value)" />
            <span class="text-[var(--sy-text-muted)]">to</span>
            <input type="time" class="sy-field sy-field-sm" [attr.aria-label]="'Quiet window ' + (i + 1) + ' end'" [attr.data-testid]="'quiet-end-' + i" [value]="w.end" (input)="setWindow(i, 'end', $any($event.target).value)" />
            <span class="flex gap-0.5" role="group" [attr.aria-label]="'Days of quiet window ' + (i + 1)">
              @for (day of days; track day) {
                <button type="button" class="sy-btn sy-btn-sm !px-1.5 capitalize" [attr.aria-pressed]="w.days.includes(day)" [class.sy-btn-soft]="w.days.includes(day)" (click)="toggleDay(i, day)">{{ day.slice(0, 2) }}</button>
              }
            </span>
            <button type="button" class="sy-btn sy-btn-sm" [attr.aria-label]="'Remove quiet window ' + (i + 1)" (click)="removeWindow(i)">Remove</button>
          </div>
        }
        <div class="flex flex-wrap items-center gap-2">
          <button type="button" class="sy-btn sy-btn-sm" data-testid="quiet-add" (click)="addWindow()">Add quiet hours</button>
          @if (d().quietHours.length) {
            <label class="inline-flex items-center gap-1.5 text-[var(--sy-text-muted)]">
              Time zone
              <select class="sy-field sy-field-sm max-w-[200px]" data-testid="policy-time-zone" [value]="d().timeZone" (change)="set('timeZone', $any($event.target).value)">
                @for (z of zones; track z) {
                  <option [value]="z" [selected]="z === d().timeZone">{{ z }}</option>
                }
              </select>
            </label>
            <span class="text-[var(--sy-text-muted)]">No days picked: every day.</span>
          }
        </div>
      </fieldset>
        </div>
      </details>

      <div class="flex items-center gap-2">
        <button type="submit" class="sy-btn sy-btn-sm sy-btn-soft" data-testid="policy-save" [disabled]="busy()">{{ busy() ? 'Saving…' : 'Save policy' }}</button>
        @if (saved()) {
          <span class="text-[var(--sy-green)]" role="status" data-testid="policy-saved">Saved</span>
        }
      </div>
      @if (error()) {
        <p role="alert" class="m-0 text-[var(--sy-red)]" data-testid="policy-error">{{ error() }}</p>
      }
    </form>
  `,
})
export class MachinePolicyEditorComponent {
  private readonly api = inject(ApiClientService);
  readonly worker = input.required<Worker>();

  readonly workClasses = WORK_CLASSES;
  readonly sharePresets = SHARE_PRESETS;
  readonly days = DAYS;
  readonly zones = timeZones();
  readonly formatGB = formatGB;
  readonly Math = Math;
  readonly d = signal<PolicyDraft>(draftFromPolicy(null));
  /** The role (edited on machine detail's own row): it sets the default work. */
  readonly role = computed(() => this.worker().policy?.role || 'dedicated');
  readonly previewTotalMB = computed(() => this.worker().metrics?.mem_total_mb ?? this.worker().facts?.ram_total_mb ?? 0);
  readonly previewReservedMB = computed(() => {
    const total = this.previewTotalMB();
    const surv = this.worker().facts?.survival_reserve_mb ?? Math.min(2048, Math.round(total * 0.06));
    const usable = Math.max(0, total - surv);
    return surv + Math.round(usable * (1 - this.d().sharePct / 100));
  });
  readonly busy = signal(false);
  readonly error = signal('');
  readonly saved = signal(false);
  private loadedFor = '';

  constructor() {
    // Seed from the machine's policy when it changes machine (not on every heartbeat).
    effect(() => {
      const w = this.worker();
      untracked(() => {
        if (w.id === this.loadedFor) return;
        this.loadedFor = w.id;
        this.d.set(draftFromPolicy(w.policy));
        this.error.set('');
      });
    });
    // A role change resets the allowed work (machine detail drops it): show the new
    // role's defaults rather than the old role's list.
    effect(() => {
      this.role();
      untracked(() => {
        const work = this.worker().policy?.allowed_work ?? [];
        this.d.update((d) => ({ ...d, allowedWork: [...work] }));
      });
    });
  }

  set<K extends keyof PolicyDraft>(key: K, value: PolicyDraft[K]): void {
    this.d.update((d) => ({ ...d, [key]: value }));
    this.saved.set(false);
  }

  /** Whether the role lets the machine run id at all. */
  canRun(id: WorkClass): boolean {
    return roleAllows(this.role(), id);
  }

  /** No class picked means the role's defaults. */
  workOn(id: WorkClass): boolean {
    if (!this.canRun(id)) return false;
    const w = this.d().allowedWork;
    return (w.length ? w : roleWork(this.role())).includes(id);
  }

  toggleWork(id: WorkClass, on: boolean): void {
    const defaults = roleWork(this.role());
    const cur = this.d().allowedWork.length ? this.d().allowedWork : defaults;
    const next = WORK_CLASSES.map((c) => c.id).filter((x) => (x === id ? on : cur.includes(x)) && this.canRun(x));
    const same = next.length === defaults.length && next.every((x) => defaults.includes(x));
    this.set('allowedWork', same ? [] : next);
  }

  addWindow(): void {
    this.set('quietHours', [...this.d().quietHours, { start: '22:00', end: '07:00', days: [] }]);
  }

  removeWindow(i: number): void {
    this.set(
      'quietHours',
      this.d().quietHours.filter((_, j) => j !== i),
    );
  }

  setWindow(i: number, key: 'start' | 'end', value: string): void {
    this.set(
      'quietHours',
      this.d().quietHours.map((w, j) => (j === i ? { ...w, [key]: value } : w)),
    );
  }

  toggleDay(i: number, day: string): void {
    this.set(
      'quietHours',
      this.d().quietHours.map((w, j) => (j === i ? { ...w, days: w.days.includes(day) ? w.days.filter((x) => x !== day) : [...w.days, day] } : w)),
    );
  }

  async save(): Promise<void> {
    this.error.set('');
    this.saved.set(false);
    this.busy.set(true);
    try {
      // The role and anything else the hub has: read fresh so a role change isn't undone.
      const { policy: current } = await this.api.getWorkerPolicy(this.worker().id);
      const res = policyFromDraft(this.d(), current as MachinePolicy);
      if (res.error || !res.policy) {
        this.error.set(res.error ?? 'Could not build the policy');
        return;
      }
      await this.api.setWorkerPolicy(this.worker().id, res.policy);
      this.saved.set(true);
    } catch (err) {
      this.error.set(err instanceof Error ? err.message : 'Could not save the policy');
    } finally {
      this.busy.set(false);
    }
  }
}
