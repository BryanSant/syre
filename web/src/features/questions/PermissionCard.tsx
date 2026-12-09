import { For, Match, Show, Switch, createMemo, createSignal } from 'solid-js';
import { type QuestionOption, type QuestionView, isPending } from '../../core/models/question.models';
import { elapsedSince } from '../../shared/duration';
import {
  graceCountdown,
  graceCountdownLabel,
  isAutoPermissionDelegation,
  isSnoozed,
  questionEscalationReason,
  sentMessage,
} from '../../core/state/questions-logic';
import { useApp } from '../../core/app-context';
import { Icon } from '../../shared/Icon';
import { Popover } from '../../shared/Popover';
import { Tooltip } from '../../shared/Tooltip';

const SNOOZE_CHOICES = [
  { minutes: 15, label: 'For 15 minutes' },
  { minutes: 60, label: 'For 1 hour' },
  { minutes: 240, label: 'For 4 hours' },
  { minutes: 0, label: 'Unsnooze' },
] as const;

let permCardSeq = 0;

function isAllowOnce(o: QuestionOption): boolean {
  return o.kind === 'allow_once';
}

function isReject(o: QuestionOption): boolean {
  return (o.kind ?? '').startsWith('reject') || /^(deny|reject)/i.test(o.label);
}

export interface PermissionCardProps {
  question: QuestionView;
  /** Inline in the asking chat: no asker header, no key hints. */
  compact?: boolean;
  class?: string;
}

/**
 * Compact, consistent permission approval card used both inline in chat (`compact`)
 * and in the Decisions dialog. Shows only what the user needs to decide: what action
 * the agent wants to take (command, file path, or URL), an optional short note, an
 * Auto-mode shrinking countdown (or calm HardStop manual-approval badge), and
 * a single horizontal Allow / Always allow / Deny bar. Secondary actions and raw
 * payload inspection live in the overflow menu.
 */
export function PermissionCard(props: PermissionCardProps) {
  const app = useApp();
  const titleId = `sy-perm-title-${++permCardSeq}`;

  const [showRaw, setShowRaw] = createSignal(false);
  const [revertConfirm, setRevertConfirm] = createSignal(false);
  const [menuOpen, setMenuOpen] = createSignal(false);

  const pending = createMemo(() => isPending(props.question));
  const canAnswer = createMemo(() => app.questions.canAnswer(props.question));
  const snoozed = createMemo(() => isSnoozed(props.question, app.questions.now()));
  const blockedFor = createMemo(() => elapsedSince(props.question.blocked_since, app.questions.now()));
  const arrived = createMemo(() => app.questions.isRecentlyArrived(props.question.id));
  const isAutoPerm = createMemo(() => isAutoPermissionDelegation(props.question));
  const graceHeld = createMemo(() => app.questions.isGraceHeld(props.question.id));
  const grace = createMemo(() => graceCountdown(props.question, app.questions.now()));
  const graceLabel = createMemo(() => {
    const g = grace();
    return g ? graceCountdownLabel(props.question, g) : '';
  });
  const gracePercentRounded = createMemo(() => Math.round(grace()?.percent ?? 0));
  const canRevert = createMemo(() => {
    const q = props.question;
    return !pending() && !!q.checkpoint_ref && !!q.answer && !q.answer.reverted;
  });
  const escalated = createMemo(
    () => questionEscalationReason(props.question, app.questions.now(), graceHeld()) !== null,
  );
  const agentName = createMemo(() => {
    const a = props.question.agent || 'agent';
    return a.charAt(0).toUpperCase() + a.slice(1);
  });

  const actionIcon = createMemo(() => {
    switch (props.question.permission?.action) {
      case 'run':
        return 'shell';
      case 'edit':
        return 'file-edit';
      case 'read':
        return 'file';
      case 'fetch':
        return 'globe';
      default:
        return 'hand';
    }
  });

  const actionLabel = createMemo(() => {
    switch (props.question.permission?.action) {
      case 'run':
        return 'Allow command';
      case 'edit':
        return 'Allow file edit';
      case 'read':
        return 'Allow file read';
      case 'fetch':
        return 'Allow request';
      default:
        return 'Allow tool';
    }
  });

  const receipt = createMemo(() => {
    const q = props.question;
    const base = sentMessage(q);
    if (
      (q.answer?.by?.actor === 'orchestrator' || q.answer?.by?.actor === 'system') &&
      q.delegation?.rationale
    ) {
      return `${base}. Reason: ${q.delegation.rationale}`;
    }
    return base;
  });

  const closedText = createMemo(() => {
    switch (props.question.status) {
      case 'cancelled':
        return 'Cancelled: the turn was stopped.';
      case 'expired':
        return 'No longer needed: the agent moved on.';
      case 'dismissed':
        return 'Dismissed.';
    }
    return '';
  });

  const delegationText = createMemo(() => {
    const q = props.question;
    const d = q.delegation;
    if (!d) return '';
    const choice = d.label || d.text;
    switch (d.state) {
      case 'pending':
        return d.sent_at
          ? 'The orchestrator is deciding…'
          : 'Waiting for the orchestrator to finish its current turn…';
      case 'decided': {
        if (isAutoPermissionDelegation(q)) {
          return graceHeld()
            ? `Auto-approval paused for “${choice}” (resume to continue or deny now).`
            : `Auto mode will approve “${choice}” when the timer expires (deny or hold to stop).`;
        }
        const secs = d.deliver_at
          ? Math.max(0, Math.round((Date.parse(d.deliver_at) - app.questions.now()) / 1000))
          : 0;
        const who =
          d.source === 'recommendation' ? 'Autopilot picked' : 'The orchestrator chose';
        return `${who} “${choice}”${d.rationale ? `: ${d.rationale}` : ''} (${secs ? `${secs}s` : 'shortly'}; click another option to override).`;
      }
      case 'failed':
        return d.note || 'The orchestrator could not decide; back with you.';
      case 'overridden':
        return `You overrode the choice${choice ? ` (“${choice}”)` : ''}.`;
    }
    return '';
  });

  const choose = (o: QuestionOption) => {
    void app.questions.answer(props.question, { option_id: o.id });
  };

  const askAbout = () => {
    setMenuOpen(false);
    const q = props.question;
    if (!app.questions.panelOpen() || app.questions.selectedId() !== q.id) {
      app.questions.open(q.id);
    }
    app.questions.threadOpen.set(true);
  };

  const delegate = () => {
    setMenuOpen(false);
    void app.questions.delegate(props.question);
  };

  const openQueue = () => {
    setMenuOpen(false);
    app.questions.open(props.question.id);
  };

  const snooze = (minutes: number) => {
    setMenuOpen(false);
    void app.questions.snooze(props.question, minutes);
  };

  const confirmRevert = () => {
    const q = props.question;
    const reject = q.options?.find((o) => isReject(o));
    setRevertConfirm(false);
    void app.questions.revert(
      q,
      reject ? { option_id: reject.id } : { text: 'Reverted auto-approval; do not run this action.' },
    );
  };

  const toggleRaw = () => {
    setMenuOpen(false);
    setShowRaw((v) => !v);
  };

  return (
    <article
      class={[
        'block rounded-[var(--sy-radius-lg)] bg-[var(--sy-surface-2)] px-3.5 py-3 space-y-2.5',
        {
          'ring-1 ring-[var(--sy-amber-border)]': pending(),
          'sy-dec-arrived': arrived() && !escalated(),
          'sy-dec-escalated': escalated(),
        },
        props.class,
      ]}
      data-attention={escalated() ? 'escalated' : arrived() ? 'arrived' : undefined}
      data-testid="permission-card"
      data-question={props.question.sid}
      data-status={props.question.status}
      aria-labelledby={titleId}
    >
      <Show when={!props.compact}>
        <header class="flex flex-wrap items-center gap-x-2 gap-y-1 fs-11.5 text-[var(--sy-text-muted)]">
          <span class="inline-flex items-center gap-1.5 text-[var(--sy-text-secondary)]">
            <Icon
              name={props.question.orchestrator ? 'orchestrator' : props.question.agent || 'hand'}
              size={13}
            />
            <span class="font-medium">
              {props.question.orchestrator ? 'Orchestrator' : agentName()}
            </span>
          </span>
          <Show when={props.question.chat_title}>
            {(title) => (
              <>
                <span>·</span>
                <Tooltip text={props.question.chat_sid || ''}>
                  <span class="truncate max-w-[220px]">{title()}</span>
                </Tooltip>
              </>
            )}
          </Show>
          <Show when={props.question.machine_name}>
            {(m) => (
              <>
                <span>·</span>
                <span>{m()}</span>
              </>
            )}
          </Show>
          <Show
            when={
              props.question.account_label &&
              props.question.account_label !== props.question.agent
            }
          >
            <span>·</span>
            <span>{props.question.account_label}</span>
          </Show>
          <span class="flex-1" />
          <Show when={pending()}>
            <span
              class="inline-flex items-center gap-1 text-[var(--sy-amber)]"
              data-testid="question-blocked"
            >
              <Icon name="clock" size={11} />
              blocked {blockedFor()}
            </span>
          </Show>
        </header>
      </Show>

      <div class="flex flex-wrap items-center gap-x-2 gap-y-1 min-w-0">
        <span class="inline-flex items-center gap-1.5 fs-12 font-semibold text-[var(--sy-amber)] shrink-0">
          <Icon name={actionIcon()} size={13} />
          <span id={titleId} data-testid="permission-action">
            {actionLabel()}
          </span>
        </span>
        <Show when={props.question.permission?.summary} fallback={<span class="flex-1" />}>
          {(summary) => (
            <>
              <span class="text-[var(--sy-text-muted)]">·</span>
              <span
                class="fs-12 text-[var(--sy-text-secondary)] truncate min-w-0 flex-1"
                data-testid="permission-summary"
                title={summary()}
              >
                {summary()}
              </span>
            </>
          )}
        </Show>
        <Show when={props.question.permission?.note}>
          {(note) => (
            <span
              class="rounded-full bg-[var(--sy-amber-soft)] px-2 py-0.5 fs-10.5 font-medium text-[var(--sy-amber)] shrink-0"
              data-testid="permission-note"
            >
              {note()}
            </span>
          )}
        </Show>
        <Show when={snoozed()}>
          <span class="fs-10.5 text-[var(--sy-text-muted)] shrink-0">snoozed</span>
        </Show>
      </div>

      <Switch
        fallback={
          <div
            class="fs-13 font-medium text-[var(--sy-text)] break-words"
            data-testid="question-title"
          >
            {props.question.prompt}
          </div>
        }
      >
        <Match when={props.question.permission?.command}>
          {(cmd) => (
            <div
              class="bg-[#0d0e11] text-[#e4e4e7] rounded-[var(--sy-radius-md)] px-3 py-2 font-mono-ide fs-12 leading-relaxed overflow-x-auto select-text"
              data-testid="permission-command"
            >
              <span class="select-none text-[#7a7d87]">$ </span>
              <span class="whitespace-pre-wrap break-all">{cmd()}</span>
              <Show when={props.question.permission?.cwd}>
                {(cwd) => (
                  <Tooltip text={cwd()}>
                    <div
                      class="mt-1 fs-10.5 text-[var(--sy-text-muted)] truncate"
                      data-testid="permission-cwd"
                    >
                      {cwd()}
                    </div>
                  </Tooltip>
                )}
              </Show>
            </div>
          )}
        </Match>
        <Match
          when={
            props.question.permission?.paths?.length ? props.question.permission.paths : undefined
          }
        >
          {(paths) => (
            <div
              class="rounded-[var(--sy-radius-md)] bg-[var(--sy-surface-card)] px-3 py-2 space-y-0.5 font-mono-ide fs-12 text-[var(--sy-text)] select-text"
              data-testid="permission-paths"
            >
              <For each={paths()}>{(path) => <div class="break-all">{path}</div>}</For>
            </div>
          )}
        </Match>
        <Match when={props.question.permission?.url}>
          {(url) => (
            <div
              class="rounded-[var(--sy-radius-md)] bg-[var(--sy-surface-card)] px-3 py-2 font-mono-ide fs-12 text-[var(--sy-text)] break-all select-text"
              data-testid="permission-url"
            >
              {url()}
            </div>
          )}
        </Match>
      </Switch>

      <Show when={props.question.hard_stop && pending()}>
        <div
          class="sy-hard-stop-badge rounded-[var(--sy-radius-md)] px-3 py-2 flex items-start gap-2 fs-12"
          data-testid="question-hard-stop"
          role="status"
        >
          <Icon name="shield" size={13} class="shrink-0 mt-0.5" />
          <span>
            <strong class="font-medium">Manual approval required</strong>
            <Show when={props.question.hard_stop_reason}>
              {(reason) => <span> · {reason()}</span>}
            </Show>
          </span>
        </div>
      </Show>

      <Show when={delegationText()}>
        {(d) => (
          <div
            class={[
              'rounded-[var(--sy-radius-md)] px-3 py-2 space-y-1.5 fs-12 text-[var(--sy-text)]',
              {
                'bg-[var(--sy-amber-soft)]': isAutoPerm(),
                'bg-[var(--sy-violet-soft)]': !isAutoPerm(),
              },
            ]}
            data-testid="question-delegation"
            role="status"
          >
            <p class="m-0 flex items-start gap-1.5">
              <Icon name={isAutoPerm() ? 'clock' : 'orchestrator'} size={13} />
              <span>{d()}</span>
            </p>
            <Show when={grace()}>
              {(g) => (
                <div class="space-y-1" data-testid="question-grace-countdown">
                  <div class="flex items-center justify-between gap-2 fs-11.5">
                    <span
                      class={[
                        'font-mono-ide font-medium',
                        {
                          'text-[var(--sy-red)]': g().urgent && !graceHeld(),
                          'text-[var(--sy-violet)]': graceHeld(),
                          'text-[var(--sy-amber)]': !g().urgent && !graceHeld(),
                        },
                      ]}
                      data-testid="question-grace-label"
                    >
                      {graceLabel()}
                    </span>
                    <div class="flex items-center gap-1.5">
                      <Tooltip
                        text={
                          isAutoPerm()
                            ? 'Pause or resume the auto-approval countdown while you review'
                            : 'Pause or resume the auto-answer countdown while you review'
                        }
                      >
                        <button
                          type="button"
                          class="sy-btn sy-btn-sm sy-btn-soft"
                          data-testid="question-hold"
                          aria-pressed={graceHeld() ? 'true' : 'false'}
                          disabled={app.questions.busy.has(props.question.id)}
                          onClick={() => void app.questions.toggleGraceHold(props.question.id)}
                        >
                          {graceHeld() ? 'Resume' : 'Hold'}
                        </button>
                      </Tooltip>
                    </div>
                  </div>
                  <div
                    class={['sy-grace-bar', { 'sy-grace-bar-track-held': graceHeld() }]}
                    role="progressbar"
                    aria-label={
                      isAutoPerm()
                        ? 'Time remaining before auto-approval'
                        : 'Time remaining before auto-answer'
                    }
                    aria-valuemin={0}
                    aria-valuemax={100}
                    aria-valuenow={gracePercentRounded()}
                    data-testid="question-grace-bar"
                  >
                    <div
                      class={[
                        'sy-grace-bar-fill',
                        {
                          'sy-grace-bar-urgent': g().urgent && !graceHeld(),
                          'sy-grace-bar-held': graceHeld(),
                        },
                      ]}
                      style={{ width: `${g().percent}%` }}
                    />
                  </div>
                </div>
              )}
            </Show>
          </div>
        )}
      </Show>

      <Show when={pending() || canAnswer()}>
        <div class="flex flex-wrap items-center gap-1.5 pt-0.5" data-testid="permission-actions">
          <Show when={props.question.options?.length}>
            <div
              class="flex flex-wrap items-center gap-1.5"
              role="group"
              aria-label={`Permission: ${props.question.prompt}`}
            >
              <For each={props.question.options ?? []}>
                {(o, i) => (
                  <button
                    type="button"
                    class={[
                      'sy-btn sy-btn-sm',
                      {
                        'sy-btn-primary': isAllowOnce(o),
                        'sy-btn-soft': !isAllowOnce(o) && !isReject(o),
                        'sy-btn-danger': isReject(o),
                      },
                    ]}
                    disabled={!canAnswer() || app.questions.busy.has(props.question.id)}
                    data-option={o.id}
                    data-testid={`question-option-${o.id}`}
                    onClick={() => choose(o)}
                  >
                    <Show when={!props.compact && i() < 9}>
                      <span class="sy-kbd opacity-75">{i() + 1}</span>
                    </Show>
                    {o.label}
                  </button>
                )}
              </For>
            </div>
          </Show>

          <span class="flex-1" />

          <Popover
            label="More actions"
            role="menu"
            placement="bottom-end"
            open={menuOpen()}
            onOpenChange={(next) => setMenuOpen(next)}
            trigger="···"
            triggerClass="sy-btn sy-btn-sm px-2 text-[var(--sy-text-muted)]"
            triggerAriaLabel="More actions"
            triggerTestId="permission-more"
          >
            <button
              role="menuitem"
              type="button"
              class="sy-menu-item"
              data-testid="question-ask"
              onClick={askAbout}
            >
              <Icon name="question" size={12} />
              Ask about this
            </button>
            <Show when={props.question.status === 'open'}>
              <button
                role="menuitem"
                type="button"
                class="sy-menu-item"
                data-testid="question-delegate"
                disabled={app.questions.busy.has(props.question.id)}
                onClick={delegate}
              >
                <Icon name="orchestrator" size={12} />
                Let the Orchestrator decide
              </button>
            </Show>
            <Show when={props.compact}>
              <button
                role="menuitem"
                type="button"
                class="sy-menu-item"
                data-testid="question-open-queue"
                onClick={openQueue}
              >
                Open in Decisions
              </button>
            </Show>
            <Show when={pending()}>
              <div class="my-1 border-t border-[var(--sy-hairline)]" />
              <For each={SNOOZE_CHOICES}>
                {(s) => (
                  <button
                    role="menuitem"
                    type="button"
                    class="sy-menu-item"
                    data-snooze={s.minutes}
                    onClick={() => snooze(s.minutes)}
                  >
                    <Icon name="clock" size={12} />
                    {s.minutes ? `Snooze ${s.label.toLowerCase()}` : s.label}
                  </button>
                )}
              </For>
            </Show>
            <Show when={props.question.permission?.raw}>
              <div class="my-1 border-t border-[var(--sy-hairline)]" />
              <button
                role="menuitem"
                type="button"
                class="sy-menu-item"
                data-testid="permission-toggle-raw"
                onClick={toggleRaw}
              >
                {showRaw() ? 'Hide raw details' : 'Show raw details'}
              </button>
            </Show>
          </Popover>
        </div>
      </Show>

      <Show when={showRaw() && props.question.permission?.raw}>
        {(raw) => (
          <pre
            class="m-0 rounded-[var(--sy-radius-md)] bg-[var(--sy-surface-card)] px-2.5 py-2 font-mono-ide fs-11 text-[var(--sy-text-muted)] overflow-x-auto whitespace-pre-wrap break-all"
            data-testid="permission-raw"
          >
            {raw()}
          </pre>
        )}
      </Show>

      <Show
        when={props.question.answer && !pending()}
        fallback={
          <Show when={!pending()}>
            <p class="m-0 fs-12 text-[var(--sy-text-muted)]" data-testid="question-receipt">
              {closedText()}
            </p>
          </Show>
        }
      >
        <p
          class="m-0 flex items-center gap-1.5 fs-12 text-[var(--sy-green)]"
          data-testid="question-receipt"
          role="status"
        >
          <Icon name="check" size={13} />
          <span>{receipt()}</span>
        </p>
        <Show when={canRevert()}>
          <div class="pt-1 flex flex-wrap items-center gap-2" data-testid="permission-checkpoint-actions">
            <Show
              when={!revertConfirm()}
              fallback={
                <>
                  <span class="fs-11.5 text-[var(--sy-amber)]">
                    Reset the checkout to the pre-approval checkpoint?
                  </span>
                  <button
                    type="button"
                    class="sy-btn sy-btn-sm sy-btn-danger"
                    data-testid="question-revert-confirm"
                    disabled={app.questions.busy.has(props.question.id)}
                    onClick={confirmRevert}
                  >
                    Confirm revert
                  </button>
                  <button
                    type="button"
                    class="sy-btn sy-btn-sm sy-btn-soft"
                    onClick={() => setRevertConfirm(false)}
                  >
                    Cancel
                  </button>
                </>
              }
            >
              <Tooltip text="Reset the checkout to the pre-decision checkpoint and re-run with a different decision">
                <button
                  type="button"
                  class="sy-btn sy-btn-sm sy-btn-soft"
                  data-testid="question-revert-open"
                  disabled={app.questions.busy.has(props.question.id)}
                  onClick={() => setRevertConfirm(true)}
                >
                  Revert to checkpoint &amp; re-run
                </button>
              </Tooltip>
            </Show>
          </div>
        </Show>
      </Show>
    </article>
  );
}

export default PermissionCard;
