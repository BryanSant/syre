import { ChangeDetectionStrategy, Component, inject, input } from '@angular/core';
import { DecisionEntry, DecisionsStore, decisionOwnershipLabel } from '../../core/state/decisions.store';
import { IconComponent } from '../../shared/icon.component';

/**
 * One decision item, identical wherever decisions are listed (Work's Decisions rail, the
 * phone inbox, Observe, Plan): priority tag, ownership badge, what is asked, who and how
 * long. Activating it opens the Decisions dialog on it.
 */
@Component({
  selector: 'sy-decision-item',
  standalone: true,
  changeDetection: ChangeDetectionStrategy.OnPush,
  imports: [IconComponent],
  host: { class: 'block' },
  template: `
    @let e = entry();
    <button
      type="button"
      class="sy-dec-item"
      [class.sy-dec-dim]="!e.pending"
      [class.sy-dec-arrived]="e.arrived && !e.escalated"
      [class.sy-dec-escalated]="e.escalated"
      [attr.data-attention]="e.escalated ? 'escalated' : e.arrived ? 'arrived' : null"
      [attr.data-decision]="e.key"
      [attr.data-ownership]="e.ownership"
      [attr.data-kind]="e.kind"
      [attr.data-impact]="e.impact ?? null"
      [attr.data-question]="e.kind === 'question' ? e.sid : null"
      [attr.data-request]="e.kind === 'request' ? e.sid : null"
      [attr.data-override]="e.kind === 'override' ? e.sid : null"
      [attr.data-policy]="e.kind === 'policy' ? e.sid : null"
      [attr.data-veto]="e.kind === 'veto' ? e.sid : null"
      [attr.data-shells]="e.kind === 'shells' ? e.sid : null"
      [attr.data-deploy]="e.kind === 'deploy' ? e.sid : null"
      [attr.aria-label]="label()"
      (click)="store.open(e.key)"
    >
      <span class="sy-dec-tag" [attr.data-tag]="e.tag" aria-hidden="true">{{ e.tag }}</span>
      <span class="flex-1 min-w-0">
        <span class="block line-clamp-2 [overflow-wrap:anywhere] text-[var(--sy-text)]">{{ e.title }}</span>
        <span class="block truncate fs-11.5 text-[var(--sy-text-muted)] mt-0.5">{{ e.meta }}</span>
        <span class="flex flex-wrap items-center gap-1.5 mt-1.5">
          <span
            class="sy-dec-ownership"
            [attr.data-ownership]="e.ownership"
            [class.sy-dec-ownership-held]="e.graceHeld"
            data-testid="decision-ownership-badge"
          >
            {{ ownershipLabel(e.ownership) }}
          </span>
          @if (e.questionImpact === 'high') {
            <span class="sy-dec-pill sy-dec-pill-impact" data-testid="decision-impact-badge">High impact</span>
          }
          @if (e.reversibility === 'hard_to_reverse') {
            <span class="sy-dec-pill sy-dec-pill-reversibility" data-testid="decision-reversibility-badge">Hard to reverse</span>
          }
          @if ((e.blocksCount ?? 0) > 0) {
            <span class="sy-dec-pill sy-dec-pill-blocks" data-testid="decision-blocks-badge">Blocks {{ e.blocksCount }}</span>
          }
          @if (e.hardStop) {
            <span
              class="sy-hard-stop-badge"
              data-testid="decision-hard-stop"
              [attr.title]="e.hardStopReason ? 'Manual approval required · ' + e.hardStopReason : 'Manual approval required'"
            >
              <app-icon name="lock" [size]="10" />
              <span class="truncate">Manual approval required@if (e.hardStopReason) { · {{ e.hardStopReason }} }</span>
            </span>
          }
        </span>
        @if (e.proposalChoice) {
          <span
            class="sy-dec-proposal-preview mt-1.5"
            data-testid="decision-proposal-preview"
            [attr.title]="(e.proposalSource === 'recommendation' ? 'Autopilot proposes: ' : 'Orchestrator proposes: ') + e.proposalChoice"
          >
            <app-icon name="orchestrator" [size]="11" />
            <span class="truncate">
              <span class="font-medium">{{ e.proposalSource === 'recommendation' ? 'Autopilot proposes:' : 'Orchestrator proposes:' }}</span>
              {{ e.proposalChoice }}
            </span>
          </span>
        }
        @if (e.orchestratorEscalated) {
          <span
            class="sy-dec-proposal-preview mt-1.5"
            data-testid="decision-escalated-reason"
            [attr.title]="e.orchestratorEscalationReason ? 'Orchestrator escalated to you: ' + e.orchestratorEscalationReason : 'Orchestrator escalated to you'"
          >
            <app-icon name="orchestrator" [size]="11" />
            <span class="truncate">
              <span class="font-medium">Escalated:</span>
              {{ e.orchestratorEscalationReason || 'Needs your decision' }}
            </span>
          </span>
        }
        @if (!e.hardStop && e.gracePercent !== undefined) {
          @if (e.graceLabel) {
            <span
              class="block truncate font-mono-ide fs-10.5 mt-1"
              [class.text-[var(--sy-red)]]="e.graceUrgent"
              [class.text-[var(--sy-violet)]]="e.graceHeld"
              [class.text-[var(--sy-amber)]]="!e.graceUrgent && !e.graceHeld"
              data-testid="decision-grace-label"
            >{{ e.graceLabel }}</span>
          }
          <span
            class="sy-grace-bar block mt-1"
            [class.sy-grace-bar-track-held]="e.graceHeld"
            data-testid="decision-grace-bar"
            aria-hidden="true"
          >
            <span
              class="sy-grace-bar-fill block"
              [class.sy-grace-bar-urgent]="e.graceUrgent"
              [class.sy-grace-bar-held]="e.graceHeld"
              [style.width.%]="e.gracePercent"
            ></span>
          </span>
        }
      </span>
      <span class="shrink-0 text-[var(--sy-text-muted)]" aria-hidden="true"><app-icon name="chevron-right" [size]="13" /></span>
    </button>
  `,
  styles: `
    .sy-dec-item {
      display: flex;
      align-items: flex-start;
      gap: 10px;
      width: 100%;
      min-height: 44px;
      padding: 9px 10px;
      border: 0;
      border-radius: var(--sy-radius-md);
      background: var(--sy-surface-2);
      color: inherit;
      font: inherit;
      font-size: calc(var(--sy-fs) * 12.5);
      line-height: 1.4;
      text-align: left;
      cursor: pointer;
      transition: background-color var(--sy-dur-fast) var(--sy-ease-out);
    }
    .sy-dec-item:hover {
      background: var(--sy-surface-3);
    }
    .sy-dec-item:focus-visible {
      outline: none;
      background-color: var(--sy-focus-bg);
    }
    .sy-dec-dim {
      opacity: 0.72;
    }
    .sy-dec-tag {
      flex-shrink: 0;
      margin-top: 1px;
      padding: 1px 6px;
      border-radius: 4px;
      font-family: 'JetBrains Mono', ui-monospace, monospace;
      font-size: calc(var(--sy-fs) * 10);
      font-weight: 600;
      background: var(--sy-amber-soft);
      color: var(--sy-amber-fg);
      box-shadow: inset 0 0 0 1px var(--sy-amber-border);
    }
    .sy-dec-tag[data-tag='P1'] {
      background: var(--sy-red);
      color: #1e0b0b;
      box-shadow: none;
    }
    .sy-dec-tag[data-tag='P3'] {
      background: var(--sy-raised-strong);
      color: var(--sy-text-secondary);
      box-shadow: none;
    }
    .sy-dec-ownership {
      display: inline-flex;
      align-items: center;
      padding: 1px 6px;
      border-radius: var(--sy-radius-pill);
      font-size: calc(var(--sy-fs) * 10);
      font-weight: 600;
      line-height: 1.4;
      letter-spacing: 0.01em;
    }
    .sy-dec-ownership[data-ownership='waiting_on_you'] {
      background: var(--sy-raised);
      color: var(--sy-text-secondary);
    }
    .sy-dec-ownership[data-ownership='auto_approving'],
    .sy-dec-ownership[data-ownership='auto_deciding'] {
      background: var(--sy-amber-soft);
      color: var(--sy-amber);
    }
    .sy-dec-ownership.sy-dec-ownership-held {
      background: var(--sy-violet-soft);
      color: var(--sy-violet);
    }
    .sy-dec-ownership[data-ownership='decided'] {
      background: var(--sy-green-soft);
      color: var(--sy-green);
    }
    .sy-dec-pill {
      display: inline-flex;
      align-items: center;
      padding: 1px 6px;
      border-radius: var(--sy-radius-pill);
      font-size: calc(var(--sy-fs) * 10);
      font-weight: 500;
      line-height: 1.4;
      background: var(--sy-raised);
      color: var(--sy-text-secondary);
    }
    .sy-dec-pill-impact {
      background: var(--sy-amber-soft);
      color: var(--sy-amber);
    }
    .sy-dec-pill-reversibility {
      background: var(--sy-red-soft);
      color: var(--sy-red);
    }
    .sy-dec-proposal-preview {
      display: flex;
      align-items: center;
      gap: 5px;
      min-width: 0;
      padding: 3px 7px;
      border-radius: var(--sy-radius-sm);
      background: var(--sy-violet-soft);
      box-shadow: inset 0 0 0 1px color-mix(in srgb, var(--sy-violet) 28%, transparent);
      color: var(--sy-violet);
      font-size: calc(var(--sy-fs) * 11);
      line-height: 1.35;
    }
    @media (prefers-reduced-motion: reduce) {
      .sy-dec-item {
        transition: none;
      }
    }
  `,
})
export class DecisionItemComponent {
  readonly entry = input.required<DecisionEntry>();
  readonly store = inject(DecisionsStore);
  readonly ownershipLabel = decisionOwnershipLabel;

  label(): string {
    const e = this.entry();
    const veto = e.tag === 'P1' ? 'Veto not acknowledged' : 'Veto awaiting acknowledgement';
    const kind = { question: 'Question', request: 'Request', veto, review: 'Ready for review', override: 'Override request', policy: 'Policy change', shells: 'Shells left running', deploy: 'Deploy awaiting approval' }[e.kind];
    return `${kind} (${decisionOwnershipLabel(e.ownership)}): ${e.title}. ${e.meta}`;
  }
}
