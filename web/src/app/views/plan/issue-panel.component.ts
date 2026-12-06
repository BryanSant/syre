import { ChangeDetectionStrategy, Component, computed, effect, inject, input, signal, untracked } from '@angular/core';
import { Attempt, ExternalRef, RunDigest, Issue, IssueComment, IssueRepoBinding, IssueStatus, repoBelongsToProject } from '../../core/models/syre.models';
import { ApiClientService } from '../../core/services/api-client.service';
import { FleetStore } from '../../core/state/fleet.store';
import { OrchestratorStore } from '../../core/state/orchestrator.store';
import { EndSessionButtonComponent, openIssueSession } from '../../features/control/end-session-button.component';
import { IssueStore } from '../../core/state/issue.store';
import { IconComponent } from '../../shared/icon.component';
import { IssueIdComponent } from '../../shared/issue-id.component';
import { PersonComponent } from '../../shared/person.component';
import { ALL_MACHINES, MachineTarget } from '../../shared/machines/machine-target';
import { MachineTargetPickerComponent } from '../../shared/machines/machine-target-picker.component';
import { compactDigest, isContainerKind } from './board-logic';
import { Router } from '@angular/router';
import { ViewUiStore } from '../view-ui.store';
import { issueContext } from '../session-entry';
import { issueInternalNote, issueLabel } from '../../core/models/issue-label';

const STATUSES: IssueStatus[] = ['backlog', 'ready', 'running', 'awaiting_decision', 'review', 'done', 'failed', 'canceled'];

function errText(err: unknown): string {
  return err instanceof Error ? err.message : 'Something went wrong';
}

/**
 * Work's side panel for an issue: the same shape as the review panel, with the issue's
 * body, acceptance, bindings, blockers, hints and the actions that move it.
 */
@Component({
  selector: 'sy-issue-panel',
  standalone: true,
  changeDetection: ChangeDetectionStrategy.OnPush,
  imports: [EndSessionButtonComponent, IconComponent, IssueIdComponent, MachineTargetPickerComponent, PersonComponent],
  host: { class: 'flex flex-col min-h-0' },
  template: `
    <div class="flex-1 min-h-0 overflow-y-auto px-4 py-3.5 flex flex-col gap-3" data-testid="issue-panel" [attr.data-issue]="issue().sid">
      <div class="flex items-center gap-2">
        @if (issue().ref?.url; as url) {
          <a class="fs-11 text-[var(--sy-text-muted)] hover:underline" data-testid="issue-label" [href]="url" target="_blank" rel="noopener noreferrer" [attr.title]="internalNote() || null"><sy-issue-id [issue]="issue()" /></a>
        } @else {
          <sy-issue-id class="fs-11 text-[var(--sy-text-muted)]" data-testid="issue-label" [issue]="issue()" />
        }
        <span class="fs-10.5 font-semibold text-[var(--sy-text-secondary)]">{{ issue().priority }}</span>
        <span class="fs-11 text-[var(--sy-text-muted)]">{{ issue().status.replace('_', ' ') }}</span>
        <span class="flex-1"></span>
        <button type="button" class="sy-icon-btn sy-icon-btn-sm" aria-label="Close panel" (click)="close()">
          <app-icon name="close" [size]="12" />
        </button>
      </div>
      @if (otherRefs().length || internalNote()) {
        <div class="-mt-2 flex flex-wrap gap-x-2 fs-11 text-[var(--sy-text-muted)]" data-testid="issue-refs">
          @if (internalNote(); as note) {
            <span data-testid="issue-internal-id">{{ note }}</span>
          }
          @for (r of otherRefs(); track r.tracker + r.external_id) {
            @if (r.url) {
              <a class="font-mono-ide hover:underline" [href]="r.url" target="_blank" rel="noopener noreferrer">{{ r.external_id }}</a>
            } @else {
              <span class="font-mono-ide">{{ r.external_id }}</span>
            }
            <span>({{ r.tracker }})</span>
          }
        </div>
      }
      <h2 class="m-0 fs-15 font-semibold leading-snug text-[var(--sy-text)]">{{ issue().title }}</h2>
      <div class="flex">
        <button type="button" class="sy-btn sy-btn-sm sy-btn-primary" data-testid="issue-work-on-it" (click)="workOnIt()">
          <app-icon name="sparkle" [size]="12" />
          Work on it
        </button>
      </div>
      @if (openSessions().length) {
        <section data-testid="issue-sessions">
          <h3 class="m-0 mb-1 fs-11.5 font-semibold uppercase tracking-wider text-[var(--sy-text-secondary)]">Sessions</h3>
          <ul class="m-0 p-0 list-none space-y-1">
            @for (o of openSessions(); track o.chat.id) {
              <li class="flex items-center gap-2 fs-12.5" [attr.data-session-chat]="o.chat.sid">
                <button type="button" class="sy-focusable flex-1 min-w-0 truncate text-left text-[var(--sy-text)] hover:underline rounded-sm" data-testid="issue-session-open" (click)="openChat(o.chat.sid)">{{ o.chat.title }}</button>
                <span class="shrink-0 fs-11 text-[var(--sy-text-muted)]">{{ o.task.status === 'idle' ? 'Waiting for you' : 'Working' }}</span>
                <sy-end-session-button [chatId]="o.chat.id" />
              </li>
            }
          </ul>
        </section>
      }

      <section class="grid grid-cols-2 gap-2" data-testid="issue-identity">
        <label class="block fs-11 text-[var(--sy-text-muted)]">Slug
          <div class="mt-0.5 flex gap-1">
            <input class="sy-field sy-field-sm flex-1 min-w-0 font-mono-ide" data-testid="issue-slug-input" maxlength="24" [value]="slugDraft()" (input)="slugDraft.set($any($event.target).value)" (keydown.enter)="saveIdentity()" />
          </div>
        </label>
        <label class="block fs-11 text-[var(--sy-text-muted)]">External ID
          <div class="mt-0.5 flex gap-1">
            <input class="sy-field sy-field-sm flex-1 min-w-0 font-mono-ide" data-testid="issue-external-id-input" placeholder="e.g. PLAT-1043" [value]="externalIdDraft()" (input)="externalIdDraft.set($any($event.target).value)" (keydown.enter)="saveIdentity()" />
            @if (identityDirty()) {
              <button type="button" class="sy-btn sy-btn-sm" data-testid="issue-identity-save" [disabled]="busy() || !slugDraft().trim()" (click)="saveIdentity()">Save</button>
            }
          </div>
        </label>
      </section>

      <section>
        <h3 class="m-0 mb-1 fs-11.5 font-semibold uppercase tracking-wider text-[var(--sy-text-secondary)]">Body</h3>
        <div class="rounded-[var(--sy-radius-md)] bg-[var(--sy-surface-2)] px-3 py-2.5 fs-12.5 leading-relaxed whitespace-pre-wrap break-words" data-testid="issue-body">{{ issue().body || 'No description yet.' }}</div>
      </section>

      <section>
        <h3 class="m-0 mb-1 fs-11.5 font-semibold uppercase tracking-wider text-[var(--sy-text-secondary)]">
          Acceptance
          @if (issue().acceptance.length) {
            <span class="font-normal normal-case tracking-normal text-[var(--sy-text-muted)]">{{ doneCount() }}/{{ issue().acceptance.length }}</span>
          }
        </h3>
        @if (issue().acceptance.length === 0) {
          <p class="m-0 fs-12 text-[var(--sy-text-muted)]">No acceptance items.</p>
        } @else {
          <ul class="m-0 p-0 list-none space-y-1" data-testid="issue-acceptance">
            @for (item of issue().acceptance; track $index) {
              <li>
                <label class="flex gap-2 fs-12.5 items-start">
                  <input type="checkbox" class="mt-0.5" [checked]="item.done" [disabled]="busy()" [attr.data-acceptance]=" $index " (change)="toggleAcceptance($index, $any($event.target).checked)" />
                  <span class="break-words" [class.line-through]="item.done" [class.text-[var(--sy-text-muted)]]="item.done">{{ item.text }}</span>
                </label>
              </li>
            }
          </ul>
        }
      </section>

      @if (!container()) {
        <section>
          <h3 class="m-0 mb-1 fs-11.5 font-semibold uppercase tracking-wider text-[var(--sy-text-secondary)]">Repos</h3>
          <ul class="m-0 p-0 list-none space-y-1" data-testid="issue-repos">
            @for (b of repos(); track b.repo_id) {
              <li class="flex items-center gap-2 fs-12.5">
                <span class="flex-1 truncate">{{ repoName(b.repo_id) }}</span>
                <button type="button" class="sy-btn sy-btn-sm" [attr.data-remove-repo]="b.repo_id" [disabled]="busy()" (click)="removeRepo(b.repo_id)">Remove</button>
              </li>
            }
          </ul>
          <div class="mt-1.5 flex flex-wrap gap-1.5">
            <select class="sy-field sy-field-sm flex-1 min-w-[8rem]" data-testid="add-repo" [value]="repoPick()" (change)="repoPick.set($any($event.target).value)">
              <option value="">Add a repo…</option>
              @for (r of unboundRepos(); track r.id) {
                <option [value]="r.id">{{ r.name }}</option>
              }
            </select>
            <button type="button" class="sy-btn sy-btn-sm" data-testid="add-repo-btn" [disabled]="!repoPick() || busy()" (click)="addRepo()">Add</button>
          </div>
        </section>

        <section>
          <h3 class="m-0 mb-1 fs-11.5 font-semibold uppercase tracking-wider text-[var(--sy-text-secondary)]">Blocked by</h3>
          <ul class="m-0 p-0 list-none flex flex-wrap gap-1.5" data-testid="issue-blockers">
            @for (b of blockerEdges(); track b.blocked_by_id) {
              <li class="inline-flex items-center gap-1 rounded-full bg-[var(--sy-surface-2)] px-2 py-0.5 fs-11">
                <span>blocked by {{ blockerSid(b.blocked_by_id) }}</span>
                <button type="button" class="sy-icon-btn sy-icon-btn-sm" [attr.aria-label]="'Remove blocker ' + blockerSid(b.blocked_by_id)" [attr.data-remove-blocker]="b.blocked_by_id" [disabled]="busy()" (click)="removeBlocker(b.blocked_by_id)">
                  <app-icon name="close" [size]="10" />
                </button>
              </li>
            }
          </ul>
          <div class="mt-1.5 flex flex-wrap gap-1.5">
            <select class="sy-field sy-field-sm flex-1 min-w-[8rem]" data-testid="add-blocker" [value]="blockerPick()" (change)="blockerPick.set($any($event.target).value)">
              <option value="">Add a blocker…</option>
              @for (t of blockerChoices(); track t.id) {
                <option [value]="t.id">{{ labelOf(t) }} {{ t.title }}</option>
              }
            </select>
            <button type="button" class="sy-btn sy-btn-sm" data-testid="add-blocker-btn" [disabled]="!blockerPick() || busy()" (click)="addBlocker()">Add</button>
          </div>
          @if (blockerError()) {
            <p class="m-0 mt-1 fs-12 text-[var(--sy-red)]" role="alert" data-testid="blocker-error">{{ blockerError() }}</p>
          }
        </section>
      }

      <section data-testid="issue-run-on">
        <h3 class="m-0 mb-1 fs-11.5 font-semibold uppercase tracking-wider text-[var(--sy-text-secondary)]">Run on</h3>
        <sy-machine-target-picker mode="scope" hint="Where this issue's work may run" [value]="runOn()" (valueChange)="setRunOn($event)" />
        @if (runOnError()) {
          <p class="m-0 mt-1 fs-12 text-[var(--sy-red)]" role="alert">{{ runOnError() }}</p>
        }
      </section>

      <section>
        <h3 class="m-0 mb-1 fs-11.5 font-semibold uppercase tracking-wider text-[var(--sy-text-secondary)]">Hints</h3>
        <div class="grid grid-cols-3 gap-1.5" data-testid="issue-hints">
          <label class="block fs-11 text-[var(--sy-text-muted)]">Agent
            <input class="sy-field sy-field-sm w-full mt-0.5" data-testid="hint-agent" [value]="hintAgent()" (input)="hintAgent.set($any($event.target).value)" />
          </label>
          <label class="block fs-11 text-[var(--sy-text-muted)]">Model
            <input class="sy-field sy-field-sm w-full mt-0.5" data-testid="hint-model" [value]="hintModel()" (input)="hintModel.set($any($event.target).value)" />
          </label>
          <label class="block fs-11 text-[var(--sy-text-muted)]">Machine
            <input class="sy-field sy-field-sm w-full mt-0.5" data-testid="hint-machine" [value]="hintMachine()" (input)="hintMachine.set($any($event.target).value)" />
          </label>
        </div>
        <button type="button" class="sy-btn sy-btn-sm mt-1.5" data-testid="save-hints" [disabled]="busy()" (click)="saveHints()">Save hints</button>
      </section>

      <section>
        <h3 class="m-0 mb-1 fs-11.5 font-semibold uppercase tracking-wider text-[var(--sy-text-secondary)]">Verify</h3>
        <div class="flex gap-1.5">
          <input class="sy-field sy-field-sm flex-1" data-testid="issue-verify" [value]="verify()" (input)="verify.set($any($event.target).value)" placeholder="Extra check, run before each repo's pipeline gate" />
          <button type="button" class="sy-btn sy-btn-sm" data-testid="save-verify" [disabled]="busy()" (click)="saveVerify()">Save</button>
        </div>
        @if (issue().syre_changed) {
          <p class="m-0 mt-1.5 fs-11.5 text-[var(--sy-amber)]" data-testid="issue-syre-changed">
            The latest run changed <span class="font-mono-ide">.syre/</span>. Its gate ran the pipeline from the base commit, and it needs your approval in Review before anything builds on it.
          </p>
        }
      </section>

      <section>
        <h3 class="m-0 mb-1 fs-11.5 font-semibold uppercase tracking-wider text-[var(--sy-text-secondary)]">Comments</h3>
        <ul class="m-0 p-0 list-none space-y-1.5" data-testid="issue-comments">
          @for (c of comments(); track c.id) {
            <li class="fs-12.5">
              <span class="fs-11 text-[var(--sy-text-muted)]"><sy-person [login]="c.author" /></span>
              <span class="block whitespace-pre-wrap break-words">{{ c.body }}</span>
            </li>
          }
        </ul>
        <form class="mt-1.5 flex gap-1.5" (submit)="$event.preventDefault(); postComment()">
          <input class="sy-field sy-field-sm flex-1" data-testid="comment-input" maxlength="500" placeholder="Note" [value]="comment()" (input)="comment.set($any($event.target).value)" />
          <button type="submit" class="sy-btn sy-btn-sm" data-testid="comment-send" [disabled]="!comment().trim() || busy()">Post</button>
        </form>
      </section>

      <section>
        <h3 class="m-0 mb-1 fs-11.5 font-semibold uppercase tracking-wider text-[var(--sy-text-secondary)]">Latest digest</h3>
        <div class="rounded-[var(--sy-radius-md)] bg-[var(--sy-surface-2)] px-3 py-2 fs-12 whitespace-pre-wrap break-words text-[var(--sy-text-secondary)]" data-testid="issue-digest">{{ digestText() || 'No digest yet.' }}</div>
        <div class="mt-1.5 flex flex-wrap items-center gap-1.5">
          @if (repos().length > 1) {
            <select class="sy-field sy-field-sm" data-testid="diff-repo" aria-label="Diff repo" [value]="diffRepo()" (change)="pickDiffRepo($any($event.target).value)">
              @for (b of repos(); track b.repo_id) {
                <option [value]="repoName(b.repo_id)">{{ repoName(b.repo_id) }}</option>
              }
            </select>
          }
          <button type="button" class="sy-btn sy-btn-sm" data-testid="view-diff" [disabled]="diffBusy()" (click)="viewDiff(0)">View diff</button>
          @if (diffTruncated()) {
            <button type="button" class="sy-btn sy-btn-sm" data-testid="diff-more" [disabled]="diffBusy()" (click)="viewDiff(diffNext())">More</button>
          }
        </div>
        @if (diffOpen()) {
          <pre class="m-0 mt-1.5 max-h-60 overflow-auto rounded-[var(--sy-radius-md)] bg-[var(--sy-surface-2)] px-3 py-2 fs-11 leading-relaxed whitespace-pre-wrap break-words" data-testid="issue-diff">{{ diffText() }}</pre>
          @if (diffNote()) {
            <p class="m-0 mt-1 fs-11 text-[var(--sy-text-muted)]" data-testid="diff-note">{{ diffNote() }}</p>
          }
        }
      </section>

      <section data-testid="issue-attempts">
        <h3 class="m-0 mb-1 fs-11.5 font-semibold uppercase tracking-wider text-[var(--sy-text-secondary)]">Attempts</h3>
        @if (attempts().length === 0) {
          <p class="m-0 fs-12 text-[var(--sy-text-muted)]">No attempts yet.</p>
        } @else {
          <div class="overflow-x-auto">
            <table class="w-full text-left fs-12">
              <thead>
                <tr class="fs-10.5 uppercase tracking-wider text-[var(--sy-text-muted)]">
                  <th class="py-1 pr-2 font-semibold">#</th>
                  <th class="py-1 pr-2 font-semibold">Machine</th>
                  <th class="py-1 pr-2 font-semibold">Agent</th>
                  <th class="py-1 pr-2 font-semibold">Duration</th>
                  <th class="py-1 pr-2 font-semibold">Status</th>
                  <th class="py-1 font-semibold">Verify</th>
                </tr>
              </thead>
              <tbody>
                @for (a of attempts(); track a.id) {
                  <tr>
                    <td class="py-0.5 pr-2 font-mono-ide">{{ a.attempt }}</td>
                    <td class="py-0.5 pr-2">{{ a.machine || a.worker_id || '—' }}</td>
                    <td class="py-0.5 pr-2">{{ attemptAgent(a) }}</td>
                    <td class="py-0.5 pr-2">{{ a.duration_s != null ? a.duration_s + 's' : '—' }}</td>
                    <td class="py-0.5 pr-2">{{ attemptStatus(a) }}</td>
                    <td class="py-0.5">{{ attemptVerify(a) }}</td>
                  </tr>
                }
              </tbody>
            </table>
          </div>
        }
      </section>

      <section>
        <h3 class="m-0 mb-1 fs-11.5 font-semibold uppercase tracking-wider text-[var(--sy-text-secondary)]">Packet</h3>
        <pre class="m-0 max-h-40 overflow-auto rounded-[var(--sy-radius-md)] bg-[var(--sy-surface-2)] px-3 py-2 fs-11 leading-relaxed whitespace-pre-wrap break-words" data-testid="issue-packet">{{ packetText() || packetNote() }}</pre>
      </section>

      @if (error()) {
        <p class="m-0 fs-12 text-[var(--sy-red)]" role="alert" data-testid="issue-error">{{ error() }}</p>
      }

      <div class="flex flex-wrap items-center gap-1.5 pt-2 border-t border-[var(--sy-hairline)]">
        <select class="sy-field sy-field-sm" data-testid="issue-status" aria-label="Move to status" [value]="statusPick()" (change)="statusPick.set($any($event.target).value)">
          @for (s of statuses; track s) {
            <option [value]="s">{{ s.replace('_', ' ') }}</option>
          }
        </select>
        <button type="button" class="sy-btn sy-btn-sm sy-btn-primary" data-testid="issue-move" [disabled]="busy() || statusPick() === issue().status" (click)="move()">Move</button>
        <button type="button" class="sy-btn sy-btn-sm" data-testid="issue-requeue" [disabled]="busy()" (click)="requeue()">Requeue</button>
        <button type="button" class="sy-btn sy-btn-sm" data-testid="issue-cancel" [disabled]="busy()" (click)="cancelIssue()">Cancel</button>
      </div>
    </div>
  `,
})
export class IssuePanelComponent {
  readonly issue = input.required<Issue>();
  private readonly api = inject(ApiClientService);
  private readonly fleet = inject(FleetStore);
  private readonly issues = inject(IssueStore);
  private readonly router = inject(Router);
  private readonly ui = inject(ViewUiStore);
  private readonly orch = inject(OrchestratorStore);

  readonly statuses = STATUSES;
  readonly busy = signal(false);
  readonly error = signal('');
  readonly blockerError = signal('');
  readonly comments = signal<IssueComment[]>([]);
  readonly attempts = signal<Attempt[]>([]);
  readonly repos = signal<IssueRepoBinding[]>([]);
  readonly digest = signal<RunDigest | null>(null);
  readonly diffText = signal('');
  readonly diffNote = signal('');
  readonly diffRepo = signal('');
  readonly diffOpen = signal(false);
  readonly diffTruncated = signal(false);
  readonly diffNext = signal(0);
  readonly diffBusy = signal(false);
  readonly packetText = signal('');
  readonly packetNote = signal('No packet yet.');
  readonly statusPick = signal<IssueStatus>('ready');
  readonly slugDraft = signal('');
  readonly externalIdDraft = signal('');
  readonly verify = signal('');
  readonly hintAgent = signal('');
  readonly hintModel = signal('');
  readonly hintMachine = signal('');
  readonly comment = signal('');
  readonly repoPick = signal('');
  readonly blockerPick = signal('');
  /** Drafts reload only when a different issue is opened, so a live upsert does not wipe an edit. */
  private loadedFor = '';

  /** The chats the user started on this issue that hold an open session on it. */
  readonly openSessions = computed(() => {
    const id = this.issue().id;
    const tasks = this.fleet.tasksById();
    return this.orch
      .sessions()
      .filter((c) => c.issue_id === id)
      .flatMap((chat) => {
        const task = openIssueSession(chat, chat.task_id ? tasks[chat.task_id] : null);
        return task ? [{ chat, task }] : [];
      });
  });
  readonly container = computed(() => isContainerKind(this.issue().kind));
  readonly doneCount = computed(() => this.issue().acceptance.filter((a) => a.done).length);
  readonly digestText = computed(() => compactDigest(this.digest()));
  readonly blockerEdges = computed(() => this.issues.edges().filter((e) => e.issue_id === this.issue().id));
  readonly blockerChoices = computed(() => {
    const id = this.issue().id;
    const taken = new Set(this.blockerEdges().map((e) => e.blocked_by_id));
    return this.issues.issues().filter((t) => t.id !== id && t.project_id === this.issue().project_id && !isContainerKind(t.kind) && !taken.has(t.id));
  });
  readonly unboundRepos = computed(() => {
    const bound = new Set(this.repos().map((b) => b.repo_id));
    return this.fleet.repos().filter((r) => repoBelongsToProject(r, this.issue().project_id) && !bound.has(r.id));
  });

  /** Where this issue's work may run (SYR-0M4QQ). */
  readonly runOn = signal<MachineTarget>(ALL_MACHINES);
  readonly runOnError = signal('');

  private async loadRunOn(id: string): Promise<void> {
    try {
      const v = await this.api.getIssueScope(id);
      if (this.issue().id === id) this.runOn.set(v.scope);
    } catch {
      // Keep All machines; the hub is the source of truth on the next open.
    }
  }

  async setRunOn(t: MachineTarget): Promise<void> {
    const id = this.issue().id;
    this.runOnError.set('');
    try {
      const v = await this.api.setIssueScope(id, t);
      if (this.issue().id === id) this.runOn.set(v.scope);
    } catch (err) {
      this.runOnError.set(errText(err));
    }
  }

  constructor() {
    effect(() => {
      const id = this.issue().id;
      untracked(() => {
        if (this.loadedFor === id) return;
        this.loadedFor = id;
        const t = this.issue();
        this.statusPick.set(t.status);
        this.slugDraft.set(t.slug ?? '');
        this.externalIdDraft.set(t.external_id ?? '');
        this.verify.set(t.verify_cmd ?? '');
        this.hintAgent.set(t.hints?.agent ?? '');
        this.hintModel.set(t.hints?.model ?? '');
        this.hintMachine.set(t.hints?.machine ?? '');
        this.runOn.set(ALL_MACHINES);
        this.runOnError.set('');
        void this.loadRunOn(id);
        this.error.set('');
        this.blockerError.set('');
        this.diffText.set('');
        this.diffNote.set('');
        this.diffRepo.set('');
        this.diffOpen.set(false);
        this.diffTruncated.set(false);
        this.diffNext.set(0);
        this.attempts.set([]);
        this.refs.set([]);
        void this.reload(id);
      });
    });
  }

  attemptAgent(a: Attempt): string {
    const parts = [a.agent, a.model].filter((p) => !!p);
    return parts.join('/') || '—';
  }

  attemptStatus(a: Attempt): string {
    if (!a.status) return '—';
    return a.failure_category ? `${a.status}/${a.failure_category}` : a.status;
  }

  attemptVerify(a: Attempt): string {
    if (a.verify_exit == null && !a.verify_cmd) return '—';
    if (a.verify_exit === 0) return 'pass';
    const n = a.verify_failed ?? 0;
    return n > 0 ? `fail ${n}` : 'fail';
  }

  repoName(id: string): string {
    return this.fleet.repos().find((r) => r.id === id)?.name || id;
  }

  blockerSid(id: string): string {
    return issueLabel(this.issues.issues().find((t) => t.id === id)) || id;
  }

  /** Every external ref (GET /api/issues/{id}); the primary one is the label. */
  readonly refs = signal<ExternalRef[]>([]);
  /** The refs besides the primary one, shown under the header. */
  readonly otherRefs = computed(() => {
    const primary = this.issue().ref;
    return this.refs().filter((r) => !(primary && r.tracker === primary.tracker && r.external_id === primary.external_id));
  });

  /** The issue's ID as people know it (SYR-0Q9FS). */
  label(): string {
    return issueLabel(this.issue());
  }

  internalNote(): string {
    return issueInternalNote(this.issue());
  }

  labelOf(t: Issue): string {
    return issueLabel(t);
  }

  close(): void {
    void this.router.navigate(['/plan']);
  }

  openChat(sid: string): void {
    void this.router.navigate(['/work', sid]);
  }

  /** Work on it: a New session for this issue, its project and its repos; asks where and which agent. */
  workOnIt(): void {
    this.ui.newSession('chat', null, issueContext(this.issue(), this.repos()));
  }

  async toggleAcceptance(index: number, done: boolean): Promise<void> {
    const acceptance = this.issue().acceptance.map((item, i) => (i === index ? { ...item, done } : item));
    await this.save({ acceptance });
  }

  async saveHints(): Promise<void> {
    const hints = {
      ...(this.issue().hints ?? {}),
      agent: this.hintAgent().trim(),
      model: this.hintModel().trim(),
      machine: this.hintMachine().trim(),
    };
    await this.save({ hints });
  }

  identityDirty(): boolean {
    const t = this.issue();
    return this.slugDraft().trim() !== (t.slug ?? '') || this.externalIdDraft().trim() !== (t.external_id ?? '');
  }

  async saveIdentity(): Promise<void> {
    const slug = this.slugDraft().trim();
    if (!slug) {
      this.error.set('Slug is required');
      return;
    }
    const patch: Partial<Issue> = {};
    const t = this.issue();
    if (slug !== (t.slug ?? '')) patch.slug = slug;
    const ext = this.externalIdDraft().trim();
    if (ext !== (t.external_id ?? '')) patch.external_id = ext;
    if (Object.keys(patch).length === 0) return;
    const saved = await this.save(patch);
    if (!saved) return; // keep what was typed next to the hub's error (e.g. a taken external ID)
    this.slugDraft.set(saved.slug);
    this.externalIdDraft.set(saved.external_id ?? '');
  }

  async saveVerify(): Promise<void> {
    await this.save({ verify_cmd: this.verify().trim() });
  }

  async move(): Promise<void> {
    await this.save({ status: this.statusPick() });
  }

  async requeue(): Promise<void> {
    this.busy.set(true);
    this.error.set('');
    try {
      const issue = await this.issues.requeue(this.issue().id);
      this.statusPick.set(issue.status);
    } catch (err) {
      this.error.set(errText(err));
    } finally {
      this.busy.set(false);
    }
  }

  async cancelIssue(): Promise<void> {
    this.busy.set(true);
    this.error.set('');
    try {
      const issue = await this.issues.cancel(this.issue().id);
      this.statusPick.set(issue.status);
    } catch (err) {
      this.error.set(errText(err));
    } finally {
      this.busy.set(false);
    }
  }

  async addRepo(): Promise<void> {
    const repoId = this.repoPick();
    if (!repoId) return;
    this.busy.set(true);
    this.error.set('');
    try {
      const binding = await this.api.putIssueRepo(this.issue().id, repoId);
      this.repos.update((list) => [...list.filter((b) => b.repo_id !== repoId), binding]);
      this.repoPick.set('');
    } catch (err) {
      this.error.set(errText(err));
    } finally {
      this.busy.set(false);
    }
  }

  async removeRepo(repoId: string): Promise<void> {
    this.busy.set(true);
    this.error.set('');
    try {
      await this.api.removeIssueRepo(this.issue().id, repoId);
      this.repos.update((list) => list.filter((b) => b.repo_id !== repoId));
    } catch (err) {
      this.error.set(errText(err));
    } finally {
      this.busy.set(false);
    }
  }

  async addBlocker(): Promise<void> {
    const blockerId = this.blockerPick();
    if (!blockerId) return;
    this.busy.set(true);
    this.blockerError.set('');
    try {
      await this.issues.addEdge(this.issue().id, blockerId);
      this.blockerPick.set('');
    } catch (err) {
      this.blockerError.set(errText(err));
    } finally {
      this.busy.set(false);
    }
  }

  async removeBlocker(blockerId: string): Promise<void> {
    this.busy.set(true);
    this.blockerError.set('');
    try {
      await this.issues.removeEdge(this.issue().id, blockerId);
    } catch (err) {
      this.blockerError.set(errText(err));
    } finally {
      this.busy.set(false);
    }
  }

  pickDiffRepo(name: string): void {
    this.diffRepo.set(name);
    this.diffText.set('');
    this.diffNote.set('');
    this.diffOpen.set(false);
    this.diffTruncated.set(false);
    this.diffNext.set(0);
  }

  async viewDiff(offset: number): Promise<void> {
    this.diffBusy.set(true);
    this.error.set('');
    try {
      const bindings = this.repos();
      const repo = bindings.length > 1 ? this.diffRepo() || this.repoName(bindings[0].repo_id) : undefined;
      const res = await this.api.inspectIssue(this.issue().id, { kind: 'diff', repo, max_lines: 200, offset });
      const text = res.text ?? '';
      this.diffText.set(offset > 0 ? this.diffText() + text : text);
      this.diffTruncated.set(!!res.truncated);
      this.diffNext.set(res.next_offset ?? 0);
      this.diffNote.set(res.note ?? '');
      this.diffOpen.set(true);
    } catch (err) {
      this.error.set(errText(err));
    } finally {
      this.diffBusy.set(false);
    }
  }

  async postComment(): Promise<void> {
    const body = this.comment().trim();
    if (!body) return;
    this.busy.set(true);
    this.error.set('');
    try {
      const created = await this.issues.comment(this.issue().id, body);
      this.comments.update((list) => [...list, created]);
      this.comment.set('');
    } catch (err) {
      this.error.set(errText(err));
    } finally {
      this.busy.set(false);
    }
  }

  /** Saves patch; the updated issue, or null with the hub's error shown. */
  private async save(patch: Partial<Issue>): Promise<Issue | null> {
    this.busy.set(true);
    this.error.set('');
    try {
      const updated = await this.issues.update(this.issue().id, patch);
      this.statusPick.set(updated.status);
      return updated;
    } catch (err) {
      this.error.set(errText(err));
      return null;
    } finally {
      this.busy.set(false);
    }
  }

  private async reload(id: string): Promise<void> {
    try {
      const [detail, comments, packet, attempts] = await Promise.all([
        this.api.getIssue(id),
        this.api.listIssueComments(id).catch(() => ({ comments: [] as IssueComment[] })),
        this.api.getIssuePacket(id).catch((err: unknown) => ({ text: '', note: errText(err) })),
        this.api.listIssueAttempts(id).catch(() => ({ attempts: [] as Attempt[] })),
      ]);
      if (this.issue().id !== id) return;
      // A save that landed while this request was in flight is newer than the snapshot.
      const local = this.issues.issues().find((t) => t.id === detail.issue.id);
      if (!local || local.updated_at <= detail.issue.updated_at) this.issues.upsert(detail.issue);
      for (const edge of detail.blocked_by ?? []) this.issues.upsertEdge(edge);
      this.repos.set(detail.repo_bindings ?? []);
      this.refs.set(detail.external_refs ?? []);
      if (!this.diffRepo() && this.repos().length > 0) this.diffRepo.set(this.repoName(this.repos()[0].repo_id));
      this.digest.set(detail.digest ?? null);
      this.comments.set(comments.comments ?? []);
      this.attempts.set(attempts.attempts ?? []);
      this.packetText.set(packet.text ?? '');
      this.packetNote.set('note' in packet && packet.note ? packet.note : 'No packet yet.');
    } catch (err) {
      if (this.issue().id === id) this.error.set(errText(err));
    }
  }
}
