import { ChangeDetectionStrategy, Component, computed, ElementRef, HostListener, inject, input, signal } from '@angular/core';
import { Worker } from '../core/models/syre.models';
import { ApiClientService } from '../core/services/api-client.service';
import { SHARE_PRESETS, SharePreset, sharePillLabel, sharePresetName } from './capacity-logic';
import { TooltipDirective } from './tooltip.directive';

export { SHARE_PRESETS, sharePillLabel, sharePresetName };
export type { SharePreset };

/**
 * Clickable Syre Share pill + inline popover for live availability tuning and
 * "Boost when I'm away" (SYR-6KKCC, SYR-330DM).
 */
@Component({
  selector: 'sy-share-dial',
  standalone: true,
  changeDetection: ChangeDetectionStrategy.OnPush,
  imports: [TooltipDirective],
  host: { class: 'relative inline-flex' },
  template: `
    <button
      type="button"
      class="inline-flex items-center gap-1 rounded-full px-2 py-0.5 fs-11 font-medium border transition-colors cursor-pointer"
      [class.border-[var(--sy-green)]]="boostActive()"
      [class.text-[var(--sy-green)]]="boostActive()"
      [class.bg-[var(--sy-green-soft)]]="boostActive()"
      [class.border-[var(--sy-hairline)]]="!boostActive()"
      [class.text-[var(--sy-text-secondary)]]="!boostActive() && sharePct() > 0"
      [class.text-[var(--sy-amber)]]="!boostActive() && sharePct() === 0"
      [class.bg-[var(--sy-surface-2)]]="!boostActive()"
      [syTooltip]="pillTooltip()"
      data-testid="share-dial-trigger"
      (click)="toggle($event)"
    >
      <span>{{ label() }}</span>
    </button>

    @if (open()) {
      <div
        class="absolute z-50 w-[264px] rounded-[var(--sy-radius-md)] bg-[var(--sy-surface-1)] border border-[var(--sy-hairline)] shadow-lg p-3 flex flex-col gap-2.5 fs-11.5 text-[var(--sy-text)]"
        [class.bottom-full]="dropUp()"
        [class.mb-1.5]="dropUp()"
        [class.top-full]="!dropUp()"
        [class.mt-1.5]="!dropUp()"
        [class.left-0]="align() === 'left'"
        [class.right-0]="align() === 'right'"
        data-testid="share-dial-popover"
        (click)="$event.stopPropagation()"
      >
        <div class="flex items-center justify-between">
          <span class="font-semibold text-[var(--sy-text)]">Syre Share · {{ worker().name }}</span>
          <span class="font-mono-ide text-[var(--sy-text-secondary)]">{{ draftPct() }}%</span>
        </div>

        <div class="flex flex-wrap gap-1">
          @for (p of presets; track p.id) {
            <button
              type="button"
              class="sy-btn sy-btn-sm !px-2"
              [class.sy-btn-soft]="draftPct() === p.pct"
              [class.!text-[var(--sy-blue)]]="draftPct() === p.pct"
              [syTooltip]="p.hint"
              [attr.data-testid]="'share-preset-' + p.id"
              [disabled]="saving()"
              (click)="applyShare(p.pct)"
            >
              {{ p.label }}
            </button>
          }
        </div>

        <label class="flex flex-col gap-1">
          <input
            type="range"
            min="0"
            max="100"
            step="5"
            class="w-full accent-[var(--sy-blue)]"
            data-testid="share-slider"
            [value]="draftPct()"
            [disabled]="saving()"
            (input)="draftPct.set(+$any($event.target).value)"
            (change)="applyShare(draftPct())"
          />
        </label>

        <div class="border-t border-[var(--sy-hairline)] pt-2 flex flex-col gap-1.5">
          <label class="flex items-center justify-between gap-2 cursor-pointer">
            <span class="font-medium">Boost when I'm away</span>
            <input
              type="checkbox"
              data-testid="share-boost-toggle"
              [checked]="draftBoost()"
              [disabled]="saving()"
              (change)="applyBoost($any($event.target).checked)"
            />
          </label>
          <p class="m-0 fs-10.5 text-[var(--sy-text-muted)]">
            Promotes to {{ draftAwayPct() }}% after {{ Math.round(draftAwayAfterS() / 60) }}m idle; holds smoothly when you return.
          </p>
          @if (draftBoost()) {
            <div class="flex items-center gap-2 pt-0.5">
              <label class="flex items-center gap-1 fs-10.5 text-[var(--sy-text-secondary)]">
                Away
                <select
                  class="sy-field sy-field-sm !py-0.5"
                  data-testid="share-away-pct"
                  [value]="draftAwayPct()"
                  [disabled]="saving()"
                  (change)="applyBoostOptions(+$any($event.target).value, draftAwayAfterS())"
                >
                  <option [value]="75">75%</option>
                  <option [value]="100">100%</option>
                </select>
              </label>
              <label class="flex items-center gap-1 fs-10.5 text-[var(--sy-text-secondary)]">
                After
                <select
                  class="sy-field sy-field-sm !py-0.5"
                  data-testid="share-away-after"
                  [value]="draftAwayAfterS()"
                  [disabled]="saving()"
                  (change)="applyBoostOptions(draftAwayPct(), +$any($event.target).value)"
                >
                  <option [value]="180">3m</option>
                  <option [value]="300">5m</option>
                  <option [value]="600">10m</option>
                  <option [value]="900">15m</option>
                </select>
              </label>
            </div>
          }
        </div>

        @if (error()) {
          <p class="m-0 fs-10.5 text-[var(--sy-red)]">{{ error() }}</p>
        }
      </div>
    }
  `,
})
export class ShareDialComponent {
  private readonly api = inject(ApiClientService);
  private readonly host = inject(ElementRef<HTMLElement>);

  readonly worker = input.required<Worker>();
  readonly dropUp = input<boolean>(false);
  readonly align = input<'left' | 'right'>('left');

  readonly presets = SHARE_PRESETS;
  readonly Math = Math;
  readonly open = signal(false);
  readonly saving = signal(false);
  readonly error = signal('');
  readonly draftPct = signal(100);
  readonly draftBoost = signal(false);
  readonly draftAwayPct = signal(100);
  readonly draftAwayAfterS = signal(300);

  readonly share = computed(() => this.worker().share);
  readonly sharePct = computed(() => this.share()?.share_pct ?? this.worker().policy?.share_pct ?? 100);
  readonly boostActive = computed(() => !!this.share()?.boost_active);
  readonly label = computed(() => sharePillLabel(this.share()));
  readonly pillTooltip = computed(() => {
    const s = this.share();
    if (s?.boost_active) {
      const mins = Math.max(1, Math.round((s.user_idle_s ?? 0) / 60));
      return `Boosted to ${s.effective_share_pct}% (away ${mins}m; normal share ${s.share_pct}%). Click to adjust.`;
    }
    if (s?.boost_when_away) {
      return `Syre Share ${s.share_pct}% · Boosts to ${s.away_share_pct}% after ${Math.round(s.away_after_s / 60)}m idle. Click to adjust.`;
    }
    return `Syre Share ${this.sharePct()}% of this machine. Click to adjust.`;
  });

  toggle(ev: MouseEvent): void {
    ev.preventDefault();
    ev.stopPropagation();
    if (!this.open()) {
      const s = this.share();
      const p = this.worker().policy;
      this.draftPct.set(s?.share_pct ?? p?.share_pct ?? 100);
      this.draftBoost.set(s?.boost_when_away ?? p?.boost_when_away ?? false);
      this.draftAwayPct.set(s?.away_share_pct ?? p?.away_share_pct ?? 100);
      this.draftAwayAfterS.set(s?.away_after_s ?? p?.away_after_s ?? 300);
      this.error.set('');
    }
    this.open.update((v) => !v);
  }

  @HostListener('document:click', ['$event'])
  onDocClick(ev: MouseEvent): void {
    if (this.open() && !this.host.nativeElement.contains(ev.target as Node)) {
      this.open.set(false);
    }
  }

  @HostListener('document:keydown.escape')
  onEsc(): void {
    this.open.set(false);
  }

  async applyShare(pct: number): Promise<void> {
    this.draftPct.set(pct);
    await this.patch({ share_pct: pct });
  }

  async applyBoost(on: boolean): Promise<void> {
    this.draftBoost.set(on);
    await this.patch({
      boost_when_away: on,
      away_share_pct: this.draftAwayPct(),
      away_after_s: this.draftAwayAfterS(),
    });
  }

  async applyBoostOptions(awayPct: number, awayAfterS: number): Promise<void> {
    this.draftAwayPct.set(awayPct);
    this.draftAwayAfterS.set(awayAfterS);
    await this.patch({
      boost_when_away: true,
      away_share_pct: awayPct,
      away_after_s: awayAfterS,
    });
  }

  private async patch(body: {
    share_pct?: number;
    boost_when_away?: boolean;
    away_share_pct?: number;
    away_after_s?: number;
  }): Promise<void> {
    this.saving.set(true);
    this.error.set('');
    try {
      await this.api.patchWorkerShare(this.worker().id, body);
    } catch (e) {
      this.error.set(e instanceof Error ? e.message : 'Failed to update share');
    } finally {
      this.saving.set(false);
    }
  }
}
