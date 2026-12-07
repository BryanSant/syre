import { ChangeDetectionStrategy, Component, computed, effect, inject, input, output, signal, untracked } from '@angular/core';
import { NodeDetail, SessionActivity } from '../../../core/models/activity.models';
import { ApiClientService } from '../../../core/services/api-client.service';
import { askAvailability } from '../../../views/fleet/fleet-logic';
import { ConfirmDialogService } from '../../../shared/confirm-dialog/confirm-dialog.service';
import { IconComponent } from '../../../shared/icon.component';
import { spinnerStateOf } from '../../../shared/spinner-logic';
import { TooltipDirective } from '../../../shared/tooltip.directive';
import { JOB_DETAIL_REFRESH_MS, JOB_STEPS_SHOWN, JobRow, JobStep, elapsedText, isAgentRow, jobRows, jobSteps, jobsSummary, mergeJobs, procOf, visibleJobs } from './background-jobs-logic';

/**
 * The background-jobs dock (SYR-SWDVX): the shells and sub-agents a session runs beside
 * its main loop, as rows just above the composer. A row shows what it is, a moving
 * indicator while it runs, its state in words and how long it has run; it expands to the
 * details and, for a shell, Ask to stop and Kill. In a session started outside Syre an
 * expanded job also shows what its machine can read (SYR-MVBMN): a shell's output so far,
 * a sub-agent's prompt and steps, refreshed while it runs. A finished job shows its result
 * for a few seconds, then leaves. Nothing renders while nothing runs.
 */
@Component({
  selector: 'sy-background-jobs',
  standalone: true,
  changeDetection: ChangeDetectionStrategy.OnPush,
  imports: [IconComponent, TooltipDirective],
  host: { class: 'block' },
  template: `
    @if (rows().length) {
      <section class="sy-jobs" [attr.aria-label]="'Running in the background: ' + summary()" data-testid="background-jobs">
        @if (waitingBanner(); as msg) {
          <div class="sy-jobs-banner" role="status" data-testid="background-agents-waiting">
            <span class="sy-job-ind" data-state="working" aria-hidden="true"></span>
            <span class="truncate">{{ msg }}</span>
          </div>
        }
        <ul class="m-0 p-0 list-none">
          @for (r of view().shown; track r.key) {
            <li
              class="sy-job"
              [class.sy-job-focused]="focusedJobId() === r.job.id"
              [attr.data-kind]="r.kind"
              [attr.data-depth]="r.depth"
              [style.margin-left.rem]="r.depth * 0.9"
              [attr.data-state]="r.state"
              [attr.data-failed]="r.failed ? 'true' : null"
              data-testid="background-job"
              [attr.data-key]="r.key"
            >
              <div class="sy-job-row-wrap">
                <button type="button" class="sy-job-head" [attr.aria-expanded]="open() === r.key" [attr.aria-controls]="detailId(r)" (click)="toggle(r.key)">
                  <span class="sy-job-ind" [attr.data-state]="r.state" [attr.data-failed]="r.failed ? 'true' : null" aria-hidden="true">
                    @if (r.state === 'ended') {
                      <app-icon [name]="r.failed ? 'x' : 'check'" [size]="9" />
                    }
                  </span>
                  <app-icon class="sy-job-icon" [name]="isAgentRow(r) ? 'sparkle' : 'shell'" [size]="12" />
                  <span class="sy-sr-only">{{ kindLabel(r) }}:</span>
                  <span class="sy-job-title" [class.sy-job-grow]="!r.line">{{ r.title }}</span>
                  @if (r.line) {
                    <span class="sy-job-line">{{ r.line }}</span>
                  }
                  <span class="sy-job-word" data-testid="background-job-state">{{ r.word }}</span>
                  @if (r.startKnown) {
                    <span class="sy-job-age" [attr.aria-label]="'for ' + age(r)">{{ age(r) }}</span>
                  }
                  <app-icon class="sy-job-chev" name="chevron-right" [size]="11" />
                </button>
                @if (isAgentRow(r) && sessionId() && canInspectTranscript()) {
                  <button
                    type="button"
                    class="sy-job-open-btn"
                    [class.sy-job-open-active]="focusedJobId() === r.job.id"
                    data-testid="background-job-open-transcript"
                    [syTooltip]="focusedJobId() === r.job.id ? 'Back to main conversation' : 'Open sub-agent transcript'"
                    (click)="inspectAgent(r.job.id)"
                  >
                    {{ focusedJobId() === r.job.id ? 'Main' : 'Inspect' }}
                  </button>
                }
              </div>
              @if (open() === r.key) {
                <div class="sy-job-detail" [id]="detailId(r)" data-testid="background-job-detail">
                  @let j = r.job;
                  @if ((j.kind === 'shell' || j.kind === 'server') && j.command) {
                    <pre class="sy-job-cmd">{{ j.command }}</pre>
                  }
                  <dl class="sy-job-facts">
                    @if ((j.kind === 'shell' || j.kind === 'server') && j.summary && j.summary !== j.command && j.summary !== r.title) {
                      <dt>Doing</dt>
                      <dd>{{ j.summary }}</dd>
                    }
                    @if (isAgentRow(r) && j.label) {
                      <dt>Doing</dt>
                      <dd class="sy-job-mono">{{ j.label }}</dd>
                    }
                    @if (j.agent_type) {
                      <dt>Type</dt>
                      <dd>{{ j.agent_type }}</dd>
                    }
                    <dt>State</dt>
                    <dd>{{ r.word }}{{ r.state !== 'ended' && j.since ? ' for ' + since(j.since) : '' }}</dd>
                    @if (r.startKnown) {
                    <dt>Started</dt>
                    <dd>{{ clockTime(r.startedAt) }} ({{ age(r) }} ago)</dd>
                    }
                    @if (j.pid) {
                      <dt>Process</dt>
                      <dd>pid {{ j.pid }}{{ j.dangling ? ', still running after the session ended' : '' }}</dd>
                    }
                  </dl>
                  @if (canRead(r)) {
                    @if (details()[r.key]; as d) {
                      @if (d.data; as dd) {
                        @if (!dd.available) {
                          <p class="m-0 fs-11.5 text-[var(--sy-text-muted)]" data-testid="background-job-unavailable">{{ dd.reason }}</p>
                        } @else if (j.kind === 'shell' || j.kind === 'server') {
                          <div class="sy-job-sub">Output{{ dd.output_truncated ? ' (latest part)' : '' }}</div>
                          <div class="sy-job-out" tabindex="0" [attr.aria-label]="'Output of ' + r.title"><pre data-testid="background-job-output">{{ dd.output || 'Nothing yet.' }}</pre></div>
                        } @else {
                          @if (dd.prompt) {
                            <details class="sy-job-prompt">
                              <summary>Prompt</summary>
                              <pre>{{ dd.prompt }}</pre>
                            </details>
                          }
                          @if (stepsOf(dd); as st) {
                            <div class="sy-job-sub">Steps{{ st.hidden ? ' (latest ' + st.steps.length + ')' : '' }}</div>
                            <ol class="sy-job-steps" data-testid="background-job-steps">
                              @for (x of st.steps; track x.key) {
                                <li [attr.data-status]="x.status">
                                  <span class="sy-job-step-mark" aria-hidden="true">{{ x.mark }}</span>
                                  <span class="sy-sr-only">{{ x.words }}:</span>
                                  <span class="sy-job-step-text" [class.sy-job-mono]="x.tool">{{ x.text }}</span>
                                </li>
                              } @empty {
                                <li class="text-[var(--sy-text-muted)]">No steps yet.</li>
                              }
                            </ol>
                          }
                        }
                      } @else if (d.error) {
                        <p class="m-0 fs-11.5 text-[var(--sy-red)]" role="alert">{{ d.error }}</p>
                      } @else {
                        <p class="m-0 fs-11.5 text-[var(--sy-text-muted)]" role="status">Reading it on its machine…</p>
                      }
                    }
                  }
                  @if ((j.kind === 'shell' || j.kind === 'server') && j.pid && r.state !== 'ended' && sessionId()) {
                    <div class="flex flex-wrap gap-1.5">
                      <button type="button" class="sy-btn sy-btn-sm" data-testid="background-job-ask" [disabled]="!ask().ok || pending()" [syTooltip]="ask().why" (click)="askStop(r)">Ask to stop</button>
                      <button type="button" class="sy-btn sy-btn-sm sy-job-kill" data-testid="background-job-kill" [disabled]="pending()" [syTooltip]="'Kill pid ' + j.pid + ' and everything it started'" (click)="kill(r)">Kill</button>
                    </div>
                  }
                  @if (note(); as n) {
                    <p class="m-0 fs-11.5" [class.text-[var(--sy-red)]]="n.error" [class.text-[var(--sy-text-secondary)]]="!n.error" role="status">{{ n.text }}</p>
                  }
                </div>
              }
            </li>
          }
        </ul>
        @if (view().hidden || showAll()) {
          <button type="button" class="sy-jobs-more" data-testid="background-jobs-more" [attr.aria-expanded]="showAll()" (click)="showAll.set(!showAll())">
            {{ showAll() ? 'Show fewer' : '+' + view().hidden + ' more' }}
          </button>
        }
      </section>
    }
  `,
  styles: `
    .sy-jobs {
      margin: 0 auto 6px;
      border: 1px solid var(--sy-hairline);
      border-radius: var(--sy-radius-lg);
      background: var(--sy-surface-1);
      overflow: hidden;
      font-size: calc(var(--sy-fs) * 12);
    }
    .sy-job + .sy-job {
      border-top: 1px solid var(--sy-hairline);
    }
    .sy-jobs-banner {
      display: flex;
      align-items: center;
      gap: 8px;
      padding: 5px 10px;
      border-bottom: 1px solid var(--sy-hairline);
      background: var(--sy-surface-2);
      color: var(--sy-text-secondary);
      font-size: calc(var(--sy-fs) * 11.5);
    }
    .sy-job-focused {
      background: var(--sy-raised);
    }
    .sy-job-row-wrap {
      display: flex;
      align-items: stretch;
      min-width: 0;
    }
    .sy-job-head {
      display: flex;
      align-items: center;
      gap: 8px;
      flex: 1;
      min-width: 0;
      min-height: max(30px, var(--sy-hit, 30px));
      padding: 4px 10px;
      background: none;
      border: 0;
      color: var(--sy-text);
      text-align: left;
      cursor: pointer;
    }
    .sy-job-open-btn {
      flex: none;
      padding: 0 10px;
      border: 0;
      border-left: 1px solid var(--sy-hairline);
      background: none;
      color: var(--sy-text-secondary);
      font-size: calc(var(--sy-fs) * 11);
      cursor: pointer;
    }
    .sy-job-open-btn:hover,
    .sy-job-open-active {
      background: var(--sy-raised);
      color: var(--sy-blue);
    }
    .sy-job-head:hover {
      background: var(--sy-raised);
    }
    .sy-job-head:focus-visible {
      outline: none;
      background-color: var(--sy-focus-bg);
      outline-offset: -1px;
    }
    .sy-job-ind {
      position: relative;
      flex: none;
      width: 10px;
      height: 10px;
      border-radius: 50%;
      border: 1.5px solid var(--sy-text-muted);
      opacity: 0.5;
      display: grid;
      place-items: center;
    }
    .sy-job-ind[data-state='busy'],
    .sy-job-ind[data-state='working'] {
      opacity: 1;
      border-color: rgba(230, 232, 238, 0.25);
      border-top-color: #e6e8ee;
      animation: sy-job-spin 0.9s linear infinite;
    }
    .sy-job-ind[data-state='thinking'] {
      opacity: 1;
      border-color: var(--sy-thinking-pink);
      animation: sy-job-breath 2s ease-in-out infinite;
    }
    .sy-job-ind[data-state='speaking'] {
      opacity: 1;
      border-color: #8fe0b0;
      background: rgba(143, 224, 176, 0.35);
    }
    .sy-job-ind[data-state='asking'] {
      opacity: 1;
      border-color: var(--sy-amber);
      background: var(--sy-amber);
    }
    .sy-job-ind[data-state='left'] {
      opacity: 1;
      border-color: var(--sy-amber);
      border-style: dashed;
    }
    .sy-job-ind[data-state='ended'] {
      opacity: 1;
      border-color: var(--sy-green);
      color: var(--sy-green);
    }
    .sy-job-icon {
      flex: none;
      color: var(--sy-text-secondary);
    }
    .sy-job-title {
      flex: 0 1 auto;
      min-width: 0;
      overflow: hidden;
      text-overflow: ellipsis;
      white-space: nowrap;
    }
    .sy-job-line {
      flex: 1 1 0;
      min-width: 0;
      overflow: hidden;
      text-overflow: ellipsis;
      white-space: nowrap;
      color: var(--sy-text-muted);
      font: calc(var(--sy-fs) * 11) 'JetBrains Mono', ui-monospace, monospace;
    }
    .sy-job-grow {
      flex: 1 1 auto;
    }
    .sy-job-word {
      flex: none;
      margin-left: auto;
      color: var(--sy-text-secondary);
      font-size: calc(var(--sy-fs) * 11.5);
    }
    .sy-job[data-state='ended'] .sy-job-word {
      color: var(--sy-green);
    }
    .sy-job[data-state='asking'] .sy-job-word {
      color: var(--sy-amber);
    }
    .sy-job-age {
      flex: none;
      min-width: 44px;
      text-align: right;
      color: var(--sy-text-muted);
      font: calc(var(--sy-fs) * 11) 'JetBrains Mono', ui-monospace, monospace;
      font-variant-numeric: tabular-nums;
    }
    .sy-job-chev {
      flex: none;
      color: var(--sy-text-muted);
      transition: transform 0.15s ease;
    }
    .sy-job-head[aria-expanded='true'] .sy-job-chev {
      transform: rotate(90deg);
    }
    .sy-job[data-state='ended'] .sy-job-title,
    .sy-job[data-state='idle'] .sy-job-title {
      color: var(--sy-text-secondary);
    }
    .sy-job-detail {
      display: grid;
      gap: 8px;
      padding: 2px 12px 10px 38px;
    }
    .sy-job-cmd {
      margin: 0;
      max-height: 9em;
      overflow: auto;
      padding: 6px 8px;
      border-radius: var(--sy-radius-sm);
      background: var(--sy-surface-0);
      color: var(--sy-text);
      font: calc(var(--sy-fs) * 11.5) / 1.45 'JetBrains Mono', ui-monospace, monospace;
      white-space: pre-wrap;
      word-break: break-word;
    }
    .sy-job-facts {
      display: grid;
      grid-template-columns: max-content 1fr;
      gap: 2px 12px;
      margin: 0;
    }
    .sy-job-facts dt {
      color: var(--sy-text-muted);
    }
    .sy-job-facts dd {
      margin: 0;
      min-width: 0;
      overflow-wrap: anywhere;
      color: var(--sy-text-secondary);
    }
    .sy-job-mono {
      font-family: 'JetBrains Mono', ui-monospace, monospace;
    }
    .sy-job-kill {
      color: #f3a3a3;
    }
    .sy-job-ind[data-failed='true'],
    .sy-job[data-failed='true'] .sy-job-word {
      border-color: var(--sy-red);
      color: var(--sy-red);
    }
    .sy-job-sub {
      margin-bottom: -4px;
      color: var(--sy-text-muted);
      font-size: calc(var(--sy-fs) * 11);
    }
    .sy-job-out {
      display: flex;
      flex-direction: column-reverse;
      max-height: 16em;
      overflow: auto;
      border-radius: var(--sy-radius-sm);
      background: var(--sy-surface-0);
    }
    .sy-job-out:focus-visible {
      outline: none;
      background-color: var(--sy-focus-bg);
    }
    .sy-job-out pre,
    .sy-job-prompt pre {
      margin: 0;
      padding: 6px 8px;
      color: var(--sy-text-secondary);
      font: calc(var(--sy-fs) * 11) / 1.45 'JetBrains Mono', ui-monospace, monospace;
      white-space: pre-wrap;
      word-break: break-word;
    }
    .sy-job-prompt summary {
      cursor: pointer;
      color: var(--sy-text-secondary);
    }
    .sy-job-prompt pre {
      max-height: 12em;
      overflow: auto;
      border-radius: var(--sy-radius-sm);
      background: var(--sy-surface-0);
    }
    .sy-job-steps {
      display: grid;
      gap: 2px;
      margin: 0;
      padding: 0;
      max-height: 14em;
      overflow: auto;
      list-style: none;
    }
    .sy-job-steps li {
      display: flex;
      gap: 6px;
      min-width: 0;
      color: var(--sy-text-secondary);
    }
    .sy-job-step-mark {
      flex: none;
      width: 12px;
      text-align: center;
      color: var(--sy-text-muted);
    }
    .sy-job-steps li[data-status='failed'] .sy-job-step-mark {
      color: var(--sy-red);
    }
    .sy-job-steps li[data-status='running'] .sy-job-step-mark {
      color: var(--sy-text);
    }
    .sy-job-step-text {
      min-width: 0;
      overflow: hidden;
      text-overflow: ellipsis;
      white-space: nowrap;
    }
    .sy-jobs-more {
      display: block;
      width: 100%;
      padding: 4px 10px;
      border: 0;
      border-top: 1px solid var(--sy-hairline);
      background: none;
      color: var(--sy-text-secondary);
      font-size: calc(var(--sy-fs) * 11.5);
      text-align: left;
      cursor: pointer;
    }
    .sy-jobs-more:hover {
      background: var(--sy-raised);
      color: var(--sy-text);
    }
    @keyframes sy-job-spin {
      to {
        transform: rotate(360deg);
      }
    }
    @keyframes sy-job-breath {
      0%,
      100% {
        opacity: 0.45;
      }
      50% {
        opacity: 1;
      }
    }
    @media (prefers-reduced-motion: reduce) {
      .sy-job-ind {
        animation: none !important;
      }
      .sy-job-chev {
        transition: none;
      }
    }
    @media (max-width: 480px) {
      .sy-job-line {
        display: none;
      }
    }
  `,
})
export class BackgroundJobsComponent {
  /** The session's live activity (ActivityStore.forChat / forTask). */
  readonly activity = input<SessionActivity | null | undefined>(null);
  /** The session, for Ask to stop, Kill and the node detail; without an id the dock is read-only. */
  readonly sessionKind = input<'task' | 'chat'>('chat');
  readonly sessionId = input('');
  /** Currently focused sub-agent job id (when the parent chat pane supports switching). */
  readonly focusedJobId = input<string | null>(null);
  /** True when the host supports opening a sub-agent's full transcript view. */
  readonly canInspectTranscript = input(false);
  /** Emits the sub-agent job id to inspect (or null to return to main). */
  readonly openSubagent = output<string | null>();

  private readonly api = inject(ApiClientService);
  private readonly confirmDialog = inject(ConfirmDialogService);
  private static seq = 0;
  private readonly uid = ++BackgroundJobsComponent.seq;

  readonly now = signal(Date.now());
  readonly rows = signal<JobRow[]>([]);
  readonly open = signal<string | null>(null);
  readonly showAll = signal(false);
  readonly pending = signal(false);
  readonly note = signal<{ text: string; error: boolean } | null>(null);
  /** Detail read on the job's machine, by row key. */
  readonly details = signal<Record<string, { data?: NodeDetail; error?: string }>>({});

  readonly view = computed(() => visibleJobs(this.rows(), this.showAll()));
  readonly summary = computed(() => jobsSummary(this.rows()));
  /** Shown when background sub-agents are running so the chat never looks falsely idle. */
  readonly waitingBanner = computed(() => {
    const liveAgents = this.rows().filter((r) => isAgentRow(r) && r.state !== 'ended');
    if (!liveAgents.length) return '';
    return liveAgents.length === 1
      ? 'Waiting for 1 background sub-agent to finish'
      : `Waiting for ${liveAgents.length} background sub-agents to finish`;
  });
  readonly ask = computed(() => {
    const a = this.activity();
    const state = spinnerStateOf(a ?? undefined);
    return askAvailability({ kind: this.sessionKind(), done: !a || a.state === 'done', state });
  });
  /** Rows to time (live or lingering); a boolean, so the clock isn't restarted every tick. */
  private readonly ticking = computed(() => this.rows().length > 0);

  constructor() {
    effect(() => {
      const current = jobRows(this.activity(), untracked(this.now));
      const now = this.now();
      this.rows.set(mergeJobs(untracked(this.rows), current, now));
    });
    effect((onCleanup) => {
      if (!this.ticking()) return;
      const t = setInterval(() => this.now.set(Date.now()), 1000);
      onCleanup(() => clearInterval(t));
    });
    // An open job's detail: read now, and again every few seconds while it runs.
    effect((onCleanup) => {
      const key = this.open();
      const row = untracked(this.rows).find((r) => r.key === key);
      if (!key || !row || !this.canRead(row)) return;
      void this.loadDetail(row);
      const t = setInterval(() => {
        const cur = this.rows().find((r) => r.key === key);
        if (cur && cur.state !== 'ended') void this.loadDetail(cur);
      }, JOB_DETAIL_REFRESH_MS);
      onCleanup(() => clearInterval(t));
    });
    // A row that left the dock can't stay open; a short list needs no "show fewer".
    effect(() => {
      const keys = new Set(this.rows().map((r) => r.key));
      const o = untracked(this.open);
      if (o && !keys.has(o)) this.open.set(null);
      if (this.rows().length === 0) untracked(() => this.showAll.set(false));
    });
  }

  toggle(key: string): void {
    this.note.set(null);
    this.open.set(this.open() === key ? null : key);
  }

  detailId(r: JobRow): string {
    return `sy-job-${this.uid}-${r.key.replace(/[^a-zA-Z0-9_-]/g, '-')}`;
  }

  age(r: JobRow): string {
    return elapsedText((r.endedAt ?? this.now()) - r.startedAt);
  }

  readonly isAgentRow = isAgentRow;

  kindLabel(r: JobRow): string {
    switch (r.kind) {
      case 'shell':
        return 'Shell';
      case 'server':
        return 'Server';
      case 'subagent':
        return 'Sub-agent';
      case 'agent':
        return 'Agent';
    }
  }

  since(iso: string): string {
    return elapsedText(this.now() - (Date.parse(iso) || this.now()));
  }

  clockTime(ms: number): string {
    return new Date(ms).toLocaleTimeString([], { hour: 'numeric', minute: '2-digit', second: '2-digit' });
  }

  inspectAgent(jobId: string): void {
    this.openSubagent.emit(this.focusedJobId() === jobId ? null : jobId);
  }

  /** The job's machine can show more of it (both managed chats and observed sessions). */
  canRead(r: JobRow): boolean {
    if (!this.sessionId()) return false;
    return !!r.job.has_output || isAgentRow(r);
  }

  private async loadDetail(r: JobRow): Promise<void> {
    try {
      const data = await this.api.nodeDetail(this.sessionKind(), this.sessionId(), r.job.id);
      this.details.update((d) => ({ ...d, [r.key]: { data } }));
    } catch (e) {
      const error = e instanceof Error ? e.message : String(e);
      this.details.update((d) => (d[r.key]?.data ? d : { ...d, [r.key]: { error } }));
    }
  }

  /** A sub-agent's latest steps for the list: its tool calls (with their state) and replies. */
  stepsOf(d: NodeDetail): { steps: JobStep[]; hidden: boolean } {
    return jobSteps(d.events ?? [], JOB_STEPS_SHOWN, !!d.events_truncated);
  }

  async askStop(r: JobRow): Promise<void> {
    const res = await this.act('ask', r);
    if (res) this.note.set({ text: res.delivery === 'after_turn' ? 'The agent will be asked to stop it when its turn ends.' : 'Asked the agent to stop it.', error: false });
  }

  async kill(r: JobRow): Promise<void> {
    const p = procOf(r);
    if (!p) return;
    const confirmed = await this.confirmDialog.confirm({
      title: 'Kill process?',
      message: `Kill “${p.command}” (pid ${p.pid}) and every process it started?`,
      confirmLabel: 'Kill',
      danger: true,
    });
    if (!confirmed) return;
    if (await this.act('kill', r)) this.note.set({ text: 'Killing it…', error: false });
  }

  private async act(action: 'ask' | 'kill', r: JobRow) {
    const p = procOf(r);
    if (!p || !this.sessionId()) return null;
    this.pending.set(true);
    try {
      return await this.api.shellAction(this.sessionKind(), this.sessionId(), action, [{ pid: p.pid, started_at: p.startedAt }]);
    } catch (e) {
      this.note.set({ text: e instanceof Error ? e.message : String(e), error: true });
      return null;
    } finally {
      this.pending.set(false);
    }
  }
}
