import { DOCUMENT } from '@angular/common';
import { ChangeDetectionStrategy, Component, DestroyRef, computed, effect, inject, signal, untracked } from '@angular/core';
import { toSignal } from '@angular/core/rxjs-interop';
import { ActivatedRoute, RouterLink } from '@angular/router';
import { map } from 'rxjs';
import { Issue, Project } from '../../core/models/syre.models';
import { parseSid, routeSid } from '../../core/routing/sid-links';
import { DecisionsStore, deployTitle } from '../../core/state/decisions.store';
import { FleetStore } from '../../core/state/fleet.store';
import { IssueStore } from '../../core/state/issue.store';
import { DisplayIdPipe } from '../../shared/display-id.pipe';
import { IssueIdComponent } from '../../shared/issue-id.component';
import { ViewUiStore } from '../../views/view-ui.store';
import { DeployState, DeployView, Environment, deployStateLabel, deployTone, deployTriggerLabel, shortDigest, shortSha } from '../deploy/deploy.models';
import { DeployStore } from '../deploy/deploy.store';
import { IncidentView, checkKindLabel, incidentDecisionLabel } from '../incident/incident.models';
import { IncidentStore } from '../incident/incident.store';
import { RECENT_DEPLOYS, absoluteTime, ago, decisionTimingLine } from './ship.models';
import { ShipStore } from './ship.store';

/** A glyph beside a deploy's state, so the state never rests on color alone. */
export function deployGlyph(state: DeployState): string {
  switch (state) {
    case 'succeeded':
      return '✓';
    case 'failed':
      return '✕';
    case 'rolled_back':
      return '↩';
    case 'awaiting_approval':
      return '⏸';
    case 'queued':
      return '…';
    case 'applying':
    case 'health_check':
      return '●';
    case 'canceled':
      return '–';
  }
}

/** Where an incident's issue opens in Plan, and the issue when the app holds it. */
export function incidentIssueLink(inc: Pick<IncidentView, 'issue_id' | 'issue_ref'>, issues: readonly Issue[]): { route: string[]; issue?: Issue } | null {
  if (!inc.issue_id && !inc.issue_ref) return null;
  const issue = inc.issue_id ? issues.find((i) => i.id === inc.issue_id) : undefined;
  if (issue) return { route: ['/plan', issue.sid], issue };
  const sid = routeSid(inc.issue_ref ?? '');
  return { route: parseSid(sid)?.prefix === 'i' ? ['/plan', sid] : ['/plan'] };
}

interface ShipProject {
  project: Project;
  envs: Environment[];
  deploys: DeployView[];
  incidents: IncidentView[];
  awaiting: DeployView[];
}

/**
 * Ship (docs/design/factory.md, "Deploys" and "Checks and incidents"): for each project with
 * environments, the deploys waiting for approval (each opens its card in Decisions), its open
 * incidents, its environments in promotion order with the release each runs, and its recent
 * deploys. One line on top says how fast and how often people approve. No charts. Live
 * through fleet.update (deploy, environment, incident).
 */
@Component({
  selector: 'sy-ship-view',
  standalone: true,
  changeDetection: ChangeDetectionStrategy.OnPush,
  imports: [RouterLink, DisplayIdPipe, IssueIdComponent],
  host: { class: 'block h-full overflow-y-auto' },
  template: `
    <div class="px-4 py-3 flex flex-col gap-5 max-w-[1500px]">
      <header class="flex flex-col gap-1">
        <h1 class="m-0 fs-15 font-semibold text-[var(--sy-text)]">Ship</h1>
        @if (timing()) {
          <p class="m-0 fs-12.5 text-[var(--sy-text-secondary)]" data-testid="ship-decision-timing">{{ timing() }}</p>
        }
      </header>

      @if (error()) {
        <p class="m-0 fs-12.5 text-[var(--sy-danger-fg)]" role="alert" data-testid="ship-error">{{ error() }}</p>
      }

      @for (p of shipping(); track p.project.id) {
        <section class="flex flex-col gap-3" [attr.aria-labelledby]="'sy-ship-' + p.project.id" data-testid="ship-project" [attr.data-project]="p.project.name">
          <h2 [id]="'sy-ship-' + p.project.id" class="m-0 fs-14 font-semibold text-[var(--sy-text)]">{{ p.project.name }}</h2>

          @if (p.awaiting.length) {
            <div class="flex flex-col gap-1">
              <h3 class="sy-ship-h3">Waiting for approval · {{ p.awaiting.length }}</h3>
              <ul class="m-0 p-0 list-none flex flex-col gap-1" data-testid="ship-awaiting">
                @for (d of p.awaiting; track d.id) {
                  <li class="flex flex-wrap items-center gap-x-3 gap-y-1 rounded-[var(--sy-radius-md)] bg-[var(--sy-amber-soft)] px-3 py-2 fs-12.5" [attr.data-deploy]="d.sid">
                    <span class="font-semibold text-[var(--sy-text)]">{{ title(d) }}</span>&ngsp;
                    <span class="text-[var(--sy-text-secondary)]">{{ d.requester === 'syre' ? 'by Syre' : 'asked by ' + d.requester }}</span>&ngsp;
                    <time class="text-[var(--sy-text-muted)]" [attr.datetime]="d.created_at" [title]="full(d.created_at)">{{ when(d.created_at) }}</time>
                    <span class="flex-1"></span>
                    <button type="button" class="sy-btn sy-btn-sm sy-btn-soft" [attr.aria-label]="'Open the approval of deploy ' + (d.sid | displayId) + ' in Decisions'" (click)="openApproval(d)">
                      Open in Decisions
                    </button>
                  </li>
                }
              </ul>
            </div>
          }

          @if (p.incidents.length) {
            <div class="flex flex-col gap-1">
              <h3 class="sy-ship-h3">Open incidents · {{ p.incidents.length }}</h3>
              <ul class="m-0 p-0 list-none flex flex-col gap-1" data-testid="ship-incidents">
                @for (inc of p.incidents; track inc.id) {
                  <li class="sy-ship-incident flex flex-col gap-1 rounded-[var(--sy-radius-md)] bg-[var(--sy-surface-card)] px-3 py-2 fs-12.5" [class.sy-ship-selected]="selectedSid() === inc.sid" [attr.data-incident]="inc.sid">
                    <div class="flex flex-wrap items-center gap-x-3 gap-y-1">
                      <span class="sy-ship-badge sy-ship-bad">✕ Failing</span>&ngsp;
                      <span class="font-semibold text-[var(--sy-text)]">{{ inc.service }} {{ kindLabel(inc) }}</span>&ngsp;
                      <span class="text-[var(--sy-text-secondary)]">in {{ inc.environment }}</span>&ngsp;
                      @if (inc.count > 1) {
                        <span class="font-mono-ide text-[var(--sy-text-secondary)]">×{{ inc.count }}<span class="sr-only"> failing reports</span></span>&ngsp;
                      }
                      @if (inc.flapping) {
                        <span class="text-[var(--sy-amber)]">flapping</span>&ngsp;
                      }
                      <span class="text-[var(--sy-text-muted)]">last seen <time [attr.datetime]="inc.last_seen" [title]="full(inc.last_seen)">{{ when(inc.last_seen) }}</time></span>&ngsp;
                      <span class="font-mono-ide fs-11 text-[var(--sy-text-muted)]">{{ inc.sid | displayId }}</span>
                    </div>
                    @if (inc.detail) {
                      <div class="font-mono-ide fs-11.5 text-[var(--sy-text-secondary)] truncate" [title]="inc.detail">{{ inc.detail }}</div>
                    }
                    <div class="flex flex-wrap items-center gap-x-3 gap-y-1 text-[var(--sy-text-secondary)]">
                      @if (inc.rolled_back_sid) {
                        <span data-testid="incident-rolled-back">Rolled back deploy <span class="font-mono-ide">{{ inc.rolled_back_sid | displayId }}</span></span>&ngsp;
                      }
                      @if (issueLink(inc); as link) {
                        <a class="sy-focusable inline-flex items-center gap-1 text-[var(--sy-text)] hover:underline" [routerLink]="link.route" data-testid="incident-issue">
                          Issue
                          @if (link.issue) {
                            <sy-issue-id [issue]="link.issue" />
                          } @else {
                            <sy-issue-id [label]="inc.issue_ref" />
                          }
                        </a>&ngsp;
                      }
                      @if (decisionLabel(inc); as label) {
                        <span class="text-[var(--sy-amber)]" data-testid="incident-decision">{{ label }}</span>&ngsp;
                      }
                      @if (inc.decision === 'capped') {
                        <button
                          type="button"
                          class="sy-btn sy-btn-sm sy-btn-soft"
                          data-testid="incident-file"
                          [disabled]="!!incidents.busy()[inc.id]"
                          [attr.aria-label]="'File an issue for incident ' + (inc.sid | displayId)"
                          (click)="fileIssue(inc)"
                        >
                          File issue
                        </button>
                      }
                    </div>
                  </li>
                }
              </ul>
            </div>
          }

          <div class="flex flex-col gap-1">
            <h3 class="sy-ship-h3">Environments</h3>
            <ul class="m-0 p-0 list-none grid gap-2 sm:grid-cols-2 xl:grid-cols-3" data-testid="ship-environments">
              @for (env of p.envs; track env.id) {
                <li class="rounded-[var(--sy-radius-lg)] bg-[var(--sy-surface-card)] p-3 flex flex-col gap-2 fs-12.5 min-w-0" [class.sy-ship-selected]="selectedSid() === env.sid" [attr.data-env]="env.name" [attr.data-env-sid]="env.sid">
                  <div class="flex flex-wrap items-center gap-2">
                    <h4 class="m-0 fs-13 font-semibold text-[var(--sy-text)]">{{ env.name }}</h4>&ngsp;
                    <span class="rounded-full px-2 py-0.5 fs-10.5 font-semibold uppercase tracking-wide" [class]="env.kind === 'production' ? 'bg-[var(--sy-amber-soft)] text-[var(--sy-amber)]' : 'bg-[var(--sy-raised)] text-[var(--sy-text-secondary)]'" [attr.data-kind]="env.kind">{{ env.kind === 'production' ? 'Production' : 'Staging' }}</span>&ngsp;
                    <span class="fs-11.5 text-[var(--sy-text-secondary)]" data-testid="env-approval">{{ env.requires_approval ? 'Approval required' : 'Deploys by itself' }}</span>
                  </div>
                  <div class="text-[var(--sy-text-secondary)]" data-testid="env-machines">
                    @if (env.targets.length) {
                      On {{ targetNames(env) }}
                    } @else {
                      No machines yet
                    }
                  </div>
                  @if (env.current_release_sid) {
                    <div class="flex flex-col gap-1" data-testid="env-release">
                      <div class="text-[var(--sy-text)]">Runs <span class="font-mono-ide">{{ env.current_release_sid | displayId }}</span></div>
                      @if (release(env); as rel) {
                        <ul class="m-0 p-0 list-none flex flex-col gap-0.5" aria-label="Services">
                          @for (s of rel.services; track s.name) {
                            <li class="break-words text-[var(--sy-text-secondary)]" [attr.data-service]="s.name">
                              <span class="text-[var(--sy-text)]">{{ s.name }}</span> · {{ s.repo }} at <span class="font-mono-ide" [title]="s.sha">{{ sha(s.sha) }}</span>
                              · <span class="font-mono-ide" [title]="s.artifact.digest">{{ s.artifact.name }} {{ digest(s.artifact.digest) }}</span>
                            </li>
                          }
                        </ul>
                        <ul class="m-0 p-0 list-none flex flex-wrap gap-x-3 text-[var(--sy-text-muted)]" aria-label="Commits">
                          @for (r of rel.repos; track r.repo_id) {
                            <li [attr.data-repo]="r.repo">{{ r.repo }} <span class="font-mono-ide" [title]="r.sha">{{ sha(r.sha) }}</span></li>
                          }
                        </ul>
                      }
                    </div>
                  } @else {
                    <div class="text-[var(--sy-text-muted)]" data-testid="env-release">Runs nothing yet</div>
                  }
                  @if (env.last_deploy; as d) {
                    <div class="text-[var(--sy-text-muted)]">
                      Last deploy <span class="font-mono-ide">{{ d.sid | displayId }}</span>
                      <span class="sy-ship-state" [attr.data-tone]="tone(d.state)">{{ glyph(d.state) }} {{ stateLabel(d.state) }}</span>
                      <time [attr.datetime]="d.finished_at ?? d.created_at" [title]="full(d.finished_at ?? d.created_at)">{{ when(d.finished_at ?? d.created_at) }}</time>
                    </div>
                  }
                </li>
              }
            </ul>
          </div>

          <div class="flex flex-col gap-1">
            <h3 class="sy-ship-h3">Recent deploys</h3>
            <ul class="m-0 p-0 list-none flex flex-col" data-testid="ship-deploys">
              @for (d of p.deploys; track d.id) {
                <li class="flex flex-wrap items-center gap-x-3 gap-y-0.5 py-1.5 border-b border-[var(--sy-hairline)] fs-12.5" [attr.data-deploy]="d.sid" [attr.data-state]="d.state">
                  <span class="sy-ship-state min-w-[8.5rem]" [attr.data-tone]="tone(d.state)">{{ glyph(d.state) }} {{ stateLabel(d.state) }}</span>&ngsp;
                  <span class="font-mono-ide text-[var(--sy-text-muted)]">{{ d.sid | displayId }}</span>&ngsp;
                  <span class="text-[var(--sy-text)]"><span class="font-mono-ide">{{ d.release_sid | displayId }}</span> → {{ d.environment }}</span>&ngsp;
                  <span class="text-[var(--sy-text-secondary)]">{{ triggerLabel(d) }}</span>&ngsp;
                  <span class="text-[var(--sy-text-secondary)]">{{ d.requester === 'syre' ? 'by Syre' : 'by ' + d.requester }}{{ d.approver ? ', approved by ' + d.approver : '' }}</span>&ngsp;
                  <span class="flex-1"></span>
                  <span class="text-[var(--sy-text-muted)]">
                    <time [attr.datetime]="d.created_at" [title]="'Asked ' + full(d.created_at)">{{ when(d.created_at) }}</time>
                    @if (d.finished_at) {
                      · ended <time [attr.datetime]="d.finished_at" [title]="'Ended ' + full(d.finished_at)">{{ when(d.finished_at) }}</time>
                    }
                  </span>
                </li>
              } @empty {
                <li class="py-1.5 fs-12.5 text-[var(--sy-text-muted)]">No deploys yet.</li>
              }
            </ul>
          </div>
        </section>
      } @empty {
        @if (ship.loaded()) {
          <p class="m-0 fs-13 text-[var(--sy-text-secondary)]" data-testid="ship-empty">
            No project has environments yet. Add them in
            <button type="button" class="sy-focusable font-semibold text-[var(--sy-text)] hover:underline" (click)="ui.openSettings('environments')">Settings → Environments</button>,
            and each project's releases, deploys and incidents show here.
          </p>
        } @else {
          <p class="m-0 fs-13 text-[var(--sy-text-muted)]" role="status">Loading…</p>
        }
      }
    </div>
  `,
  styles: `
    .sy-ship-h3 {
      margin: 0;
      font-size: calc(var(--sy-fs) * 11.5);
      font-weight: 600;
      text-transform: uppercase;
      letter-spacing: 0.05em;
      color: var(--sy-text-secondary);
    }
    .sy-ship-state {
      font-weight: 600;
      white-space: nowrap;
    }
    .sy-ship-state[data-tone='ok'] {
      color: var(--sy-green);
    }
    .sy-ship-state[data-tone='bad'] {
      color: var(--sy-red);
    }
    .sy-ship-state[data-tone='waiting'] {
      color: var(--sy-amber);
    }
    .sy-ship-state[data-tone='active'] {
      color: var(--sy-blue);
    }
    .sy-ship-state[data-tone='muted'] {
      color: var(--sy-text-muted);
      font-weight: 400;
    }
    .sy-ship-badge {
      border-radius: var(--sy-radius-pill);
      padding: 1px 8px;
      font-size: calc(var(--sy-fs) * 11);
      font-weight: 600;
      white-space: nowrap;
    }
    .sy-ship-bad {
      color: var(--sy-red);
      background: var(--sy-red-soft);
    }
    .sy-ship-selected {
      box-shadow: inset 0 0 0 1px var(--sy-accent-tab);
    }
  `,
})
export class ShipViewComponent {
  readonly ship = inject(ShipStore);
  readonly incidents = inject(IncidentStore);
  readonly ui = inject(ViewUiStore);
  private readonly deploys = inject(DeployStore);
  private readonly fleet = inject(FleetStore);
  private readonly issues = inject(IssueStore);
  private readonly decisions = inject(DecisionsStore);

  /** An incident's or environment's sid from /ship/<sid>: it is outlined and scrolled to. */
  readonly selectedSid = toSignal(inject(ActivatedRoute).paramMap.pipe(map((p) => routeSid(p.get('sid') ?? ''))), { initialValue: '' });

  /** Relative times move on by themselves. */
  private readonly now = signal(Date.now());

  readonly error = computed(() => this.incidents.error() || this.deploys.error());

  readonly timing = computed(() => decisionTimingLine(this.ship.reviewSummary(), this.ship.deploySummary()));

  private readonly projectIds = computed(() => this.fleet.projects().map((p) => p.id).join(','));

  readonly shipping = computed<ShipProject[]>(() => {
    const awaiting = this.deploys.awaiting();
    return this.fleet
      .projects()
      .map((project) => ({
        project,
        envs: this.deploys.environmentsFor(project.id),
        deploys: this.deploys.deploysFor(project.id, RECENT_DEPLOYS),
        incidents: this.incidents.openFor(project.id),
        awaiting: awaiting.filter((d) => d.project_id === project.id),
      }))
      .filter((p) => p.envs.length > 0)
      .sort((a, b) => a.project.name.localeCompare(b.project.name));
  });

  constructor() {
    const destroy = inject(DestroyRef);
    const doc = inject(DOCUMENT);
    destroy.onDestroy(this.ship.watch());
    void this.ship.loadSummaries();
    const tick = setInterval(() => this.now.set(Date.now()), 30_000);
    destroy.onDestroy(() => clearInterval(tick));

    effect(() => {
      const ids = this.projectIds();
      untracked(() => void this.ship.load(ids ? ids.split(',') : []));
    });
    // Each environment's current release, fetched once.
    effect(() => {
      const ids = this.shipping().flatMap((p) => p.envs.map((e) => e.current_release_id ?? '')).filter(Boolean);
      untracked(() => ids.forEach((id) => void this.deploys.ensureRelease(id)));
    });
    // /ship/<sid>: bring the incident or environment into view once it is shown.
    effect(() => {
      const sid = this.selectedSid();
      if (!sid || !this.shipping().length) return;
      setTimeout(() => doc.querySelector(`[data-incident="${sid}"], [data-env-sid="${sid}"]`)?.scrollIntoView({ block: 'nearest' }));
    });
  }

  release(env: Environment) {
    return env.current_release_id ? this.deploys.release(env.current_release_id) : undefined;
  }

  targetNames(env: Environment): string {
    return env.targets.map((t) => t.name).join(', ');
  }

  issueLink(inc: IncidentView) {
    return incidentIssueLink(inc, this.issues.issues());
  }

  title(d: DeployView): string {
    return deployTitle(d);
  }

  openApproval(d: DeployView): void {
    this.decisions.open(`d:${d.id}`);
  }

  fileIssue(inc: IncidentView): void {
    void this.incidents.fileIssue(inc.id);
  }

  when(iso: string | undefined): string {
    return ago(iso, this.now());
  }

  full(iso: string | undefined): string {
    return absoluteTime(iso);
  }

  readonly sha = shortSha;
  readonly digest = shortDigest;
  readonly tone = deployTone;
  readonly glyph = deployGlyph;
  readonly stateLabel = deployStateLabel;
  readonly decisionLabel = (inc: IncidentView) => incidentDecisionLabel(inc.decision);
  readonly kindLabel = (inc: IncidentView) => checkKindLabel(inc.kind);
  readonly triggerLabel = (d: DeployView) => deployTriggerLabel(d.trigger);
}
