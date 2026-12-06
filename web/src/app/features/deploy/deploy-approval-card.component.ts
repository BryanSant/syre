import { ChangeDetectionStrategy, Component, computed, inject, input, output, signal } from '@angular/core';
import { DisplayIdPipe } from '../../shared/display-id.pipe';
import { IconComponent } from '../../shared/icon.component';
import { DeployView, changedServices, commitRange } from './deploy.models';
import { DeployStore } from './deploy.store';

const CHANGE_LABEL: Record<string, string> = { added: 'new', changed: 'new build', removed: 'removed', unchanged: 'unchanged' };

/**
 * A deploy waiting for a person's approval, as a Decisions card (desktop and phone): where
 * it goes, the commits it brings per repo since what the environment runs and the pipeline
 * runs that passed them, and which services change. Approve and Deny are REST calls from
 * this session; the Orchestrator can ask for a deploy but never approve one.
 */
@Component({
  selector: 'sy-deploy-approval-card',
  standalone: true,
  changeDetection: ChangeDetectionStrategy.OnPush,
  imports: [DisplayIdPipe, IconComponent],
  template: `
    @let d = deploy();
    <article class="rounded-[var(--sy-radius-lg)] bg-[var(--sy-surface-2)] p-4 space-y-3" data-testid="decision-deploy" [attr.data-deploy]="d.sid">
      <div class="fs-10.5 font-semibold uppercase tracking-wide text-[var(--sy-amber)]">
        Deploy to {{ d.environment }} · {{ d.sid | displayId }}
      </div>
      <h3 class="m-0 fs-17 font-semibold leading-snug text-[var(--sy-text)]" data-testid="deploy-title">
        Release {{ d.release_sid | displayId }} of {{ d.project }} to {{ d.environment }}
      </h3>
      <dl class="sy-dec-facts m-0 fs-12.5">
        <dt>Replaces</dt>
        <dd data-testid="deploy-from">{{ d.from_release_sid ? 'Release ' + (d.from_release_sid | displayId) : 'Nothing yet: the first release here' }}</dd>
        <dt>Commits</dt>
        <dd>
          <ul class="m-0 p-0 list-none space-y-0.5" data-testid="deploy-commits">
            @for (c of d.commits; track c.repo_id) {
              <li>
                <span class="font-semibold">{{ c.repo }}</span>
                <span class="font-mono-ide fs-11.5"> {{ range(c) }}</span>
                <span class="text-[var(--sy-text-muted)]"> · pipeline {{ c.run_sid | displayId }} </span>
                <span class="text-[var(--sy-green)]" data-testid="deploy-pipeline">passed</span>
              </li>
            }
          </ul>
        </dd>
        <dt>Services</dt>
        <dd data-testid="deploy-services">
          @if (changes().length === 0) {
            None change (the same builds again).
          } @else {
            @for (s of changes(); track s.name; let last = $last) {
              <span>{{ s.name }} <span class="text-[var(--sy-text-muted)]">({{ changeLabel(s.change) }})</span></span>{{ last ? '' : ', ' }}
            }
          }
        </dd>
        <dt>Asked by</dt>
        <dd data-testid="deploy-requester">{{ requester() }}</dd>
      </dl>
      @if (pending()) {
        <input
          type="text"
          class="sy-field w-full fs-12.5"
          placeholder="Note if you deny (optional)"
          aria-label="Note if you deny (optional)"
          data-testid="deploy-note"
          [value]="note()"
          (input)="note.set($any($event.target).value)"
        />
        <div class="flex flex-wrap gap-2">
          <button type="button" class="sy-btn sy-btn-primary h-10" data-testid="deploy-approve" [disabled]="busy()" (click)="decide('approve')">
            <app-icon name="check" [size]="12" />
            Approve deploy to {{ d.environment }}
          </button>
          <button type="button" class="sy-btn sy-btn-soft h-10" data-testid="deploy-deny" [disabled]="busy()" (click)="decide('deny')">Deny</button>
        </div>
        @if (store.error()) {
          <p class="m-0 fs-12 text-[var(--sy-red)]" role="alert" data-testid="deploy-error">{{ store.error() }}</p>
        }
        <p class="m-0 fs-12 text-[var(--sy-text-muted)]">
          The target machines fetch the release, start it and check its health; one that fails goes back to the release it ran before, with no approval.
        </p>
      } @else {
        <p class="m-0 fs-12.5 text-[var(--sy-green)]" role="status" data-testid="deploy-decided">
          {{ decided() === 'deny' ? 'Denied: nothing was deployed.' : 'Approved: the deploy is on its way.' }}
        </p>
      }
    </article>
  `,
})
export class DeployApprovalCardComponent {
  readonly deploy = input.required<DeployView>();
  /** Still waiting for a decision (false shows the receipt). */
  readonly pending = input(true);
  /** The decision made here, for the receipt. */
  readonly decided = input<'approve' | 'deny' | undefined>(undefined);
  /** Emitted once a decision went through. */
  readonly decision = output<'approve' | 'deny'>();

  readonly store = inject(DeployStore);
  readonly note = signal('');
  readonly changes = computed(() => changedServices(this.deploy()));
  readonly busy = computed(() => !!this.store.busy()[this.deploy().id]);

  range = commitRange;

  changeLabel(change: string): string {
    return CHANGE_LABEL[change] ?? change;
  }

  requester(): string {
    const r = this.deploy().requester;
    if (r === 'syre') return this.deploy().trigger === 'promote' ? 'Syre: it succeeded in the environment before' : 'Syre: a new release';
    if (r === 'orchestrator') return 'The orchestrator';
    return r;
  }

  async decide(decision: 'approve' | 'deny'): Promise<void> {
    if (await this.store.decide(this.deploy(), decision, this.note().trim() || undefined)) this.decision.emit(decision);
  }
}
