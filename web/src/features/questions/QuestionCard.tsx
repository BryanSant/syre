import { For, Show, createMemo, createSignal } from 'solid-js';
import {
  type QuestionAdoptResult,
  type QuestionOption,
  type QuestionRef,
  type QuestionView,
  isPending,
} from '../../core/models/question.models';
import { observedClientLabel } from '../../core/state/work-logic';
import { elapsedSince } from '../../shared/duration';
import {
  graceCountdown,
  graceCountdownLabel,
  hasProposalReview,
  isAutoPermissionDelegation,
  isOrchestratorEscalated,
  isQuestionDismissible,
  isSnoozed,
  orchestratorEscalationReason,
  proposalChoiceLabel,
  questionEscalationReason,
  sentMessage,
} from '../../core/state/questions-logic';
import { useApp } from '../../core/app-context';
import { displayId } from '../../shared/DisplayId';
import { Icon } from '../../shared/Icon';
import { MarkdownView } from '../../shared/MarkdownView';
import { Popover } from '../../shared/Popover';
import { Tooltip } from '../../shared/Tooltip';
import './QuestionCard.css';
import { safeHttpUrl } from '../../shared/safe-url';
import { shortSha } from '../../shared/digest';

const SNOOZE_CHOICES = [
  { minutes: 15, label: 'For 15 minutes' },
  { minutes: 60, label: 'For 1 hour' },
  { minutes: 240, label: 'For 4 hours' },
  { minutes: 0, label: 'Unsnooze' },
] as const;

let questionCardSeq = 0;

function refIcon(r: QuestionRef): string {
  switch (r.kind) {
    case 'issue':
      return 'list-todo';
    case 'pr':
      return 'git-branch';
    case 'file':
      return 'file';
    case 'machine':
      return 'server';
    case 'question':
      return 'question';
    default:
      return 'tasks';
  }
}

export interface QuestionCardProps {
  question: QuestionView;
  /** Inline in the asking chat: no asker header, no key hints. */
  compact?: boolean;
  class?: string;
}

/**
 * One question (PRD §5.8b): who asks and what is waiting, the question, its CONTEXT · WHY
 * NOW, reference cards, the options with what each one does (the recommendation marked),
 * Other… free text, Ask about this, Let the orchestrator decide and Snooze. Answering
 * shows the receipt; nothing is dismissed until it is answered. Used in the Questions
 * panel and inline in the asking chat (`compact`).
 */
export function QuestionCard(props: QuestionCardProps) {
  const app = useApp();
  const uid = ++questionCardSeq;
  const titleId = `sy-question-title-${uid}`;
  const textId = `sy-question-text-${uid}`;
  let articleEl: HTMLElement | undefined;

  const [text, setText] = createSignal('');
  const [otherOpen, setOtherOpen] = createSignal(false);
  const [vetoQuestionId, setVetoQuestionId] = createSignal<string | null>(null);
  const [revertConfirmOpen, setRevertConfirmOpen] = createSignal(false);
  const [revertText, setRevertText] = createSignal('');
  const [openRef, setOpenRef] = createSignal('');
  const [snoozeOpen, setSnoozeOpen] = createSignal(false);
  const [adoptConflict, setAdoptConflict] = createSignal<{
    questionId: string;
    adopt: QuestionAdoptResult;
    error?: string;
    /** The option whose click hit the conflict: "Stop CLI & reply" sends it again. */
    optionId?: string;
  } | null>(null);

  const pending = createMemo(() => isPending(props.question));
  const isObserved = createMemo(() => !!props.question.observed);
  const adoptEligible = createMemo(() => isObserved() && !!props.question.adopt_eligible);
  const observedClient = createMemo(() => observedClientLabel(props.question.observed_client));
  const sessionTitle = createMemo(() => props.question.chat_title || props.question.task_title || '');
  const sessionSid = createMemo(() => props.question.chat_sid || props.question.task_sid || '');
  const activeAdoptConflict = createMemo(() => {
    const c = adoptConflict();
    return c && c.questionId === props.question.id ? c : null;
  });
  const canAnswer = createMemo(() => app.questions.canAnswer(props.question));
  // An observed session's question is answered by adopting the session: its options
  // click through "Adopt & reply".
  const canAdoptAnswer = createMemo(() => pending() && adoptEligible());
  const canRevert = createMemo(
    () => !pending() && canAnswer() && !!props.question.checkpoint_ref,
  );
  const checkpointShortSha = createMemo(() => shortSha(props.question.checkpoint_sha?.trim()));
  const snoozed = createMemo(() => isSnoozed(props.question, app.questions.now()));
  const blockedFor = createMemo(() => elapsedSince(props.question.blocked_since, app.questions.now()));
  const arrived = createMemo(() => app.questions.isRecentlyArrived(props.question.id));
  const graceHeld = createMemo(() => !!props.question.delegation?.held_at);
  const grace = createMemo(() => graceCountdown(props.question, app.questions.now()));
  const isAutoPermission = createMemo(() => isAutoPermissionDelegation(props.question));
  const hasProposal = createMemo(() => hasProposalReview(props.question));
  const vetoOpen = createMemo(() => vetoQuestionId() === props.question.id);
  const showOptionsSection = createMemo(() => !hasProposal() || vetoOpen());
  const proposalChoice = createMemo(() => proposalChoiceLabel(props.question.delegation));
  const proposalSource = createMemo<'orchestrator' | 'recommendation'>(() =>
    props.question.delegation?.source === 'recommendation' ? 'recommendation' : 'orchestrator',
  );
  const proposalHeading = createMemo(() =>
    proposalSource() === 'recommendation'
      ? "Autopilot's Proposed Answer"
      : "Orchestrator's Proposed Answer",
  );
  const proposalOptionBadge = createMemo(() =>
    proposalSource() === 'recommendation' ? 'Proposed' : "Orchestrator's choice",
  );
  const orchestratorEscalated = createMemo(() => isOrchestratorEscalated(props.question));
  const orchestratorEscalationReasonText = createMemo(() =>
    orchestratorEscalationReason(props.question),
  );
  const graceLabel = createMemo(() => {
    const g = grace();
    return g ? graceCountdownLabel(props.question, g) : '';
  });
  const gracePercentRounded = createMemo(() => Math.round(grace()?.percent ?? 0));
  const escalated = createMemo(
    () => questionEscalationReason(props.question, app.questions.now(), graceHeld()) !== null,
  );
  const refs = createMemo(() => props.question.refs ?? []);
  const agentName = createMemo(() => {
    const a = props.question.agent || 'agent';
    return a.charAt(0).toUpperCase() + a.slice(1);
  });
  const waiting = createMemo(() => props.question.blocks ?? []);
  const isHighImpact = createMemo(
    () => (props.question.impact ?? '').trim().toLowerCase() === 'high',
  );
  const isHardToReverse = createMemo(
    () => (props.question.reversibility ?? '').trim().toLowerCase() === 'hard_to_reverse',
  );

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
      case 'canceled':
        return 'Cancelled: the turn was stopped.';
      case 'expired':
        return 'No longer needed: the agent moved on.';
      case 'dismissed':
        return 'Dismissed: not waiting on you.';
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
        const g = grace();
        const secs = g ? g.remainingSeconds : 0;
        const who =
          d.source === 'auto_permission'
            ? 'Auto mode will approve'
            : d.source === 'recommendation'
              ? 'Autopilot picked the recommended option'
              : 'The orchestrator chose';
        if (d.held_at) {
          return `${who} “${choice}” (timer held with ${secs}s left); pick another option or Resume.`;
        }
        return `${who} “${choice}”${d.rationale ? `: ${d.rationale}` : ''} It goes to the agent${secs ? ` in about ${secs}s` : ' shortly'}; pick another option to override.`;
      }
      case 'failed':
        return d.note || 'The orchestrator could not decide; the question is back with you.';
      case 'overridden': {
        const whose =
          d.source === 'auto_permission'
            ? 'the auto-approval'
            : d.source === 'recommendation'
              ? 'the auto-selected choice'
              : "the orchestrator's choice";
        return `You overrode ${whose}${choice ? ` (“${choice}”)` : ''}.`;
      }
    }
    return '';
  });

  const chosen = (o: QuestionOption): boolean => {
    const a = props.question.answer;
    return !!a && a.option_id === o.id && !isPending(props.question);
  };

  const proposedOption = (o: QuestionOption): boolean => {
    const d = props.question.delegation;
    if (!hasProposal() || !d) return false;
    if (d.option_id && d.option_id === o.id) return true;
    return !d.option_id && !!d.label && d.label.toLowerCase() === o.label.toLowerCase();
  };

  const acceptProposal = () => {
    void app.questions.accept(props.question);
  };

  const toggleVeto = () => {
    const q = props.question;
    if (vetoOpen()) {
      setVetoQuestionId(null);
      return;
    }
    setVetoQuestionId(q.id);
    if (q.allow_text) setOtherOpen(true);
    queueMicrotask(() => {
      const el = articleEl;
      if (!el) return;
      const altOption = el.querySelector<HTMLButtonElement>(
        '[data-testid^="question-option-"]:not([data-proposed="true"]):not(:disabled)',
      );
      if (altOption) {
        altOption.focus();
        return;
      }
      const input = el.querySelector<HTMLInputElement>(
        '[data-testid="question-other-input"]:not(:disabled)',
      );
      if (input) {
        input.focus();
        return;
      }
      const anyOption = el.querySelector<HTMLButtonElement>(
        '[data-testid^="question-option-"]:not(:disabled)',
      );
      anyOption?.focus();
    });
  };

  const choose = (o: QuestionOption) => {
    if (isObserved()) {
      sendAdoptReply(false, o.id);
      return;
    }
    void app.questions.answer(props.question, { option_id: o.id });
  };

  const sendText = () => {
    const t = text().trim();
    if (!t) return;
    void app.questions.answer(props.question, { text: t }).then((ok) => {
      if (ok) setText('');
    });
  };

  // optionId is the option clicked; the typed text goes with it as a note, or alone.
  const sendAdoptReply = (forceStop = false, optionId?: string) => {
    const t = text().trim();
    if (!t && !optionId) return;
    const q = props.question;
    void app.questions.adoptReply(q, { optionId, text: t }, forceStop).then((res) => {
      if (!res) return;
      if (res.question) {
        setText('');
        setAdoptConflict(null);
        if (res.adopt?.chat_sid) {
          app.toast.showInfo(`Adopted into ${displayId(res.adopt.chat_sid)} and sent your reply.`);
        }
        return;
      }
      if (res.adopt && !res.adopt.ok) {
        setAdoptConflict({ questionId: q.id, adopt: res.adopt, error: res.error, optionId });
      }
    });
  };

  const revertWithOption = (o: QuestionOption) => {
    void app.questions.revert(props.question, { option_id: o.id }).then((ok) => {
      if (ok) setRevertConfirmOpen(false);
    });
  };

  const revertWithText = () => {
    const t = revertText().trim();
    if (!t) return;
    void app.questions.revert(props.question, { text: t }).then((ok) => {
      if (ok) {
        setRevertText('');
        setRevertConfirmOpen(false);
      }
    });
  };

  const askAbout = () => {
    const q = props.question;
    if (!app.questions.panelOpen() || app.questions.selectedId() !== q.id) {
      app.questions.open(q.id);
    }
    app.questions.threadOpen.set(true);
  };

  return (
    <article
      ref={(el) => {
        articleEl = el;
      }}
      class={[
        'block rounded-[var(--sy-radius-lg)] bg-[var(--sy-surface-2)] p-4 space-y-3.5',
        {
          'ring-1 ring-[var(--sy-amber-border)]': pending(),
          'sy-dec-arrived': arrived() && !escalated(),
          'sy-dec-escalated': escalated(),
        },
        props.class,
      ]}
      data-attention={escalated() ? 'escalated' : arrived() ? 'arrived' : undefined}
      data-testid="question-card"
      data-question={props.question.sid}
      data-status={props.question.status}
      aria-labelledby={titleId}
    >
      <Show when={!props.compact}>
        <header class="flex flex-wrap items-center gap-x-2 gap-y-1 fs-11.5 text-[var(--sy-text-muted)]">
          <span class="inline-flex items-center gap-1.5 text-[var(--sy-text-secondary)]">
            <Icon
              name={props.question.orchestrator ? 'orchestrator' : props.question.agent || 'question'}
              size={13}
            />
            <span class="font-medium">
              {props.question.orchestrator ? 'Orchestrator' : agentName()}
            </span>
          </span>
          <Show when={sessionTitle()}>
            {(title) => (
              <>
                <span>·</span>
                <Tooltip text={sessionSid()}>
                  <span class="truncate max-w-[220px]">{title()}</span>
                </Tooltip>
              </>
            )}
          </Show>
          <Show when={isObserved()}>
            <span>·</span>
            <span data-testid="question-observed-badge">
              {observedClient() ? `observed (${observedClient()})` : 'observed'}
            </span>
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

      <div class="space-y-1">
        <div class="flex items-center gap-1.5 fs-10.5 font-semibold uppercase tracking-wide text-[var(--sy-amber)]">
          <Icon name={props.question.kind === 'permission' ? 'hand' : 'question'} size={12} />
          {props.question.kind === 'permission'
            ? 'Permission needed'
            : props.question.source === 'observed'
              ? 'Waiting for input (external)'
              : props.question.source === 'prose'
                ? isObserved()
                  ? 'Replied with a question (external)'
                  : 'Replied with a question'
                : 'Question'}
          <span class="font-mono-ide normal-case tracking-normal text-[var(--sy-text-muted)]">
            {displayId(props.question.sid)}
          </span>
          <Show when={props.question.ask_count > 1}>
            <Tooltip text="The agent asked this again; it's the same question">
              <span class="normal-case tracking-normal font-normal text-[var(--sy-text-muted)]">
                asked {props.question.ask_count}×
              </span>
            </Tooltip>
          </Show>
          <Show when={snoozed()}>
            <span class="normal-case tracking-normal font-normal text-[var(--sy-text-muted)]">
              · snoozed
            </span>
          </Show>
        </div>
        <h2
          id={titleId}
          class="fs-15 font-semibold leading-snug text-[var(--sy-text)] m-0"
          data-testid="question-title"
        >
          {props.question.prompt}
        </h2>
        <Show when={isHighImpact() || isHardToReverse() || waiting().length > 0}>
          <div class="flex flex-wrap items-center gap-1.5 pt-0.5" data-testid="question-metadata-pills">
            <Show when={isHighImpact()}>
              <span
                class="inline-flex items-center rounded-full bg-[var(--sy-amber-soft)] px-2 py-0.5 fs-10.5 font-medium text-[var(--sy-amber)]"
                data-testid="question-impact-badge"
              >
                High impact
              </span>
            </Show>
            <Show when={isHardToReverse()}>
              <span
                class="inline-flex items-center rounded-full bg-[var(--sy-red-soft)] px-2 py-0.5 fs-10.5 font-medium text-[var(--sy-red)]"
                data-testid="question-reversibility-badge"
              >
                Hard to reverse
              </span>
            </Show>
            <Show when={waiting().length > 0}>
              <span
                class="inline-flex items-center rounded-full bg-[var(--sy-raised)] px-2 py-0.5 fs-10.5 font-medium text-[var(--sy-text-secondary)]"
                data-testid="question-blocks-badge"
              >
                Blocks {waiting().length}
              </span>
            </Show>
          </div>
        </Show>
        <Show when={waiting().length > 0}>
          <p class="fs-11.5 text-[var(--sy-text-muted)] m-0" data-testid="question-waiting">
            Waiting: {waiting().join(' · ')}
          </p>
        </Show>
      </div>

      <Show when={props.question.context || props.question.why_now}>
        <section
          class="rounded-[var(--sy-radius-md)] bg-[var(--sy-surface-card)] px-3 py-2.5 space-y-2 fs-12.5 text-[var(--sy-text-secondary)]"
          data-testid="question-context"
        >
          <div class="fs-10 font-semibold uppercase tracking-wider text-[var(--sy-text-muted)]">
            Context · Why now
          </div>
          <Show when={props.question.context}>
            {(ctx) => <MarkdownView content={ctx()} />}
          </Show>
          <Show when={props.question.why_now}>
            {(why) => (
              <div class="flex gap-1.5">
                <span class="shrink-0 font-medium text-[var(--sy-text)]">Why now:</span>
                <MarkdownView content={why()} />
              </div>
            )}
          </Show>
        </section>
      </Show>

      <Show when={refs().length > 0}>
        <ul class="flex flex-wrap gap-1.5 m-0 p-0 list-none" data-testid="question-refs" aria-label="References">
          <For each={refs()} keyed={(r) => r.ref}>
            {(r) => (
              <li class="max-w-full">
                <button
                  type="button"
                  class={[
                    'sy-btn sy-btn-sm max-w-full !h-auto min-h-[max(26px,var(--sy-hit))] py-1 text-left',
                    { 'sy-btn-soft': !!r().resolved },
                  ]}
                  aria-expanded={openRef() === r().ref ? 'true' : 'false'}
                  data-ref={r().ref}
                  onClick={() => setOpenRef((cur) => (cur === r().ref ? '' : r().ref))}
                >
                  <Icon name={refIcon(r())} size={11} />
                  <span class="font-mono-ide">{r().ref}</span>
                  <Show when={r().title && r().title !== r().ref}>
                    <span class="truncate max-w-[240px]">{r().title}</span>
                  </Show>
                  <Show when={r().status}>
                    {(st) => <span class="fs-10 text-[var(--sy-text-secondary)]">{st()}</span>}
                  </Show>
                </button>
                <Show when={openRef() === r().ref && (r().excerpt || r().url)}>
                  <div
                    class="mt-1 max-w-[440px] rounded-[var(--sy-radius-md)] bg-[var(--sy-surface-3)] px-2.5 py-2 fs-11.5 text-[var(--sy-text-secondary)]"
                    data-testid="question-ref-detail"
                  >
                    {r().excerpt}
                    <Show when={safeHttpUrl(r().url)}>
                      {(url) => (
                        <a
                          class="block mt-1 text-[var(--sy-blue)] underline"
                          href={url()}
                          target="_blank"
                          rel="noopener noreferrer"
                        >
                          Open
                        </a>
                      )}
                    </Show>
                  </div>
                </Show>
              </li>
            )}
          </For>
        </ul>
      </Show>

      <Show when={props.question.hard_stop && pending()}>
        <div
          class="flex items-start gap-2 rounded-[var(--sy-radius-md)] bg-[var(--sy-raised)] px-3 py-2 fs-12 text-[var(--sy-text-secondary)]"
          data-testid="question-hard-stop"
          role="status"
        >
          <span class="mt-0.5 shrink-0 text-[var(--sy-text-muted)]">
            <Icon name="lock" size={13} />
          </span>
          <span class="min-w-0">
            <span class="font-medium text-[var(--sy-text)]">Manual approval required</span>
            <Show when={props.question.hard_stop_reason}>
              {(reason) => <span> · {reason()}</span>}
            </Show>
          </span>
        </div>
      </Show>

      <Show when={orchestratorEscalated()}>
        <div
          class="sy-escalated-banner flex items-start gap-2 rounded-[var(--sy-radius-md)] px-3 py-2.5 fs-12 text-[var(--sy-text)]"
          data-testid="question-escalated-banner"
          role="status"
        >
          <span class="mt-0.5 shrink-0 text-[var(--sy-violet)]">
            <Icon name="orchestrator" size={14} />
          </span>
          <span class="min-w-0 leading-relaxed">
            <span class="font-semibold text-[var(--sy-violet)]">Orchestrator escalated to you</span>
            <Show when={orchestratorEscalationReasonText()}>
              {(reason) => <span>: {reason()}</span>}
            </Show>
          </span>
        </div>
      </Show>

      <Show
        when={hasProposal()}
        fallback={
          <Show when={delegationText()}>
            {(d) => (
              <div
                class={[
                  'rounded-[var(--sy-radius-md)] px-3 py-2 space-y-2 fs-12 text-[var(--sy-text)]',
                  {
                    'bg-[var(--sy-amber-soft)]': isAutoPermission() && !graceHeld(),
                    'bg-[var(--sy-violet-soft)]': !isAutoPermission() || graceHeld(),
                  },
                ]}
                data-testid="question-delegation"
                role="status"
              >
                <p class="m-0 flex items-start gap-1.5">
                  <Icon name={isAutoPermission() ? 'clock' : 'orchestrator'} size={13} />
                  <span>{d()}</span>
                </p>
                <Show when={grace()}>
                  {(g) => (
                    <div class="space-y-1.5" data-testid="question-grace-countdown">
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
                        <Tooltip
                          text={
                            isAutoPermission()
                              ? 'Pause or resume the auto-approval countdown while you review'
                              : 'Pause or resume the auto-answer countdown while you review'
                          }
                        >
                          <button
                            type="button"
                            class="sy-btn sy-btn-sm sy-btn-soft"
                            data-testid="question-hold"
                            disabled={app.questions.busy.has(props.question.id)}
                            aria-pressed={graceHeld() ? 'true' : 'false'}
                            onClick={() => void app.questions.toggleGraceHold(props.question.id)}
                          >
                            {graceHeld() ? 'Resume' : 'Hold'}
                          </button>
                        </Tooltip>
                      </div>
                      <div
                        class={['sy-grace-bar', { 'sy-grace-bar-track-held': graceHeld() }]}
                        role="progressbar"
                        aria-label={
                          isAutoPermission()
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
        }
      >
        <section
          class="sy-proposal-card rounded-[var(--sy-radius-md)] px-3.5 py-3 space-y-3"
          data-testid="question-proposal-card"
          role="region"
          aria-label={proposalHeading()}
        >
          <header class="flex flex-wrap items-center justify-between gap-2">
            <span
              class="inline-flex items-center gap-1.5 fs-11 font-semibold uppercase tracking-wider text-[var(--sy-violet)]"
              data-testid="question-proposal-heading"
            >
              <Icon name="orchestrator" size={13} />
              {proposalHeading()}
            </span>
            <Show when={graceHeld()}>
              <span
                class="rounded-full bg-[var(--sy-violet-soft)] px-2 py-0.5 fs-10 font-semibold text-[var(--sy-violet)]"
                data-testid="question-proposal-held-pill"
              >
                Held
              </span>
            </Show>
          </header>

          <div class="rounded-[var(--sy-radius-sm)] bg-[var(--sy-surface-card)] px-3 py-2.5 space-y-1.5">
            <Show when={proposalChoice()}>
              {(choice) => (
                <div
                  class="fs-13.5 font-semibold text-[var(--sy-text)] leading-snug"
                  data-testid="question-proposal-choice"
                >
                  {choice()}
                </div>
              )}
            </Show>
            <Show when={props.question.delegation?.rationale}>
              {(rat) => (
                <div class="space-y-0.5" data-testid="question-proposal-rationale">
                  <div class="fs-10 font-semibold uppercase tracking-wider text-[var(--sy-text-muted)]">
                    Rationale
                  </div>
                  <p class="m-0 fs-12.5 leading-relaxed text-[var(--sy-text-secondary)] whitespace-pre-wrap">
                    {rat()}
                  </p>
                </div>
              )}
            </Show>
          </div>

          <Show when={grace()}>
            {(g) => (
              <div class="space-y-1.5" data-testid="question-grace-countdown">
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
                </div>
                <div
                  class={['sy-grace-bar', { 'sy-grace-bar-track-held': graceHeld() }]}
                  role="progressbar"
                  aria-label="Time remaining before auto-answer"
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

          <div class="flex flex-wrap items-center gap-1.5" data-testid="question-proposal-actions">
            <Tooltip text="Commit this proposed answer immediately">
              <button
                type="button"
                class="sy-btn sy-btn-sm sy-btn-primary"
                data-testid="question-accept-now"
                disabled={app.questions.busy.has(props.question.id)}
                onClick={acceptProposal}
              >
                <Icon name="check" size={12} />
                Accept now
              </button>
            </Tooltip>
            <Show when={grace()}>
              <Tooltip text="Pause or resume the auto-answer countdown while you review">
                <button
                  type="button"
                  class="sy-btn sy-btn-sm sy-btn-soft"
                  data-testid="question-hold"
                  disabled={app.questions.busy.has(props.question.id)}
                  aria-pressed={graceHeld() ? 'true' : 'false'}
                  onClick={() => void app.questions.toggleGraceHold(props.question.id)}
                >
                  {graceHeld() ? 'Resume' : 'Hold'}
                </button>
              </Tooltip>
            </Show>
            <Tooltip text="Pick another option or write a custom answer to override this proposal">
              <button
                type="button"
                class="sy-btn sy-btn-sm"
                data-testid="question-veto-toggle"
                aria-expanded={vetoOpen() ? 'true' : 'false'}
                disabled={app.questions.busy.has(props.question.id)}
                onClick={toggleVeto}
              >
                {vetoOpen() ? 'Hide options' : 'Veto / Choose differently'}
              </button>
            </Tooltip>
          </div>
        </section>
      </Show>

      <Show when={showOptionsSection()}>
        <Show when={hasProposal() && vetoOpen()}>
          <div
            class="fs-11.5 font-medium text-[var(--sy-text-secondary)]"
            data-testid="question-veto-picker"
          >
            Choose a different option or type a custom answer to veto the proposal:
          </div>
        </Show>

        <Show when={props.question.options?.length}>
          <div class="space-y-1.5" role="group" aria-label={`Answer: ${props.question.prompt}`}>
            <For each={props.question.options ?? []}>
              {(o, i) => (
                <button
                  type="button"
                  class={[
                    'sy-focusable sy-hit w-full text-left rounded-[var(--sy-radius-md)] px-3 py-2 transition-colors duration-100 hover:bg-[var(--sy-raised-strong)] disabled:opacity-50 disabled:hover:bg-transparent',
                    {
                      'bg-[var(--sy-violet-soft)]': proposedOption(o),
                      'bg-[var(--sy-green-soft)]': !!o.recommended && !proposedOption(o),
                      'bg-[var(--sy-raised)]': !o.recommended && !proposedOption(o),
                      'ring-1 ring-[var(--sy-violet)]': proposedOption(o) && !chosen(o),
                      'ring-2 ring-[var(--sy-blue)]': chosen(o),
                    },
                  ]}
                  disabled={!(canAnswer() || canAdoptAnswer()) || app.questions.busy.has(props.question.id)}
                  data-option={o.id}
                  data-proposed={proposedOption(o) ? 'true' : undefined}
                  data-testid={`question-option-${o.id}`}
                  onClick={() => choose(o)}
                >
                  <span class="flex flex-wrap items-center gap-2">
                    <Show when={i() < 9 && !props.compact}>
                      <span class="sy-kbd">{i() + 1}</span>
                    </Show>
                    <span class="fs-13 font-medium text-[var(--sy-text)]">{o.label}</span>
                    <Show when={proposedOption(o)}>
                      <span
                        class="rounded-full bg-[var(--sy-violet-soft)] px-1.5 py-px fs-10 font-semibold text-[var(--sy-violet)]"
                        data-testid="question-option-proposed-badge"
                      >
                        {proposalOptionBadge()}
                      </span>
                    </Show>
                    <Show when={o.recommended}>
                      <span class="rounded-full bg-[var(--sy-green-soft)] px-1.5 py-px fs-10 font-semibold text-[var(--sy-green)]">
                        Recommended
                      </span>
                    </Show>
                  </span>
                  <Show when={o.consequence}>
                    {(conseq) => (
                      <span class="mt-0.5 block fs-11.5 text-[var(--sy-text-secondary)]">
                        {conseq()}
                      </span>
                    )}
                  </Show>
                  <Show when={o.recommended && props.question.rationale}>
                    <span class="mt-0.5 block fs-11.5 text-[var(--sy-green)]/90">
                      Why: {props.question.rationale}
                    </span>
                  </Show>
                </button>
              )}
            </For>
          </div>
        </Show>

        <Show
          when={!isObserved()}
          fallback={
            <Show when={pending()}>
              <div class="space-y-2" data-testid="question-observed-reply">
                <Show
                  when={adoptEligible()}
                  fallback={
                    <p
                      class="m-0 rounded-[var(--sy-radius-md)] bg-[var(--sy-raised)] px-3 py-2 fs-12 text-[var(--sy-text-secondary)]"
                      data-testid="question-observed-readonly"
                    >
                      Started {observedClient() ? `in ${observedClient()}` : 'outside Syre'} — reply
                      in its own app or terminal, or dismiss if it&apos;s not waiting on you.
                    </p>
                  }
                >
                  <form
                    class="flex items-center gap-1.5"
                    onSubmit={(ev) => {
                      ev.preventDefault();
                      sendAdoptReply(false);
                    }}
                  >
                    <label class="sy-sr-only" for={textId}>
                      Your reply (adopts session into Syre)
                    </label>
                    <input
                      id={textId}
                      type="text"
                      data-testid="question-adopt-input"
                      class="sy-field flex-1 min-w-0 h-8 fs-12.5"
                      placeholder="Reply to adopt into Syre and send…"
                      value={text()}
                      onInput={(ev) => {
                        setText(ev.currentTarget.value);
                        if (activeAdoptConflict()) setAdoptConflict(null);
                      }}
                      disabled={app.questions.busy.has(props.question.id)}
                    />
                    <Tooltip text="Bring this observed session under Syre's management and send your reply">
                      <button
                        type="submit"
                        class="sy-btn sy-btn-sm sy-btn-primary shrink-0"
                        data-testid="question-adopt-reply"
                        disabled={!text().trim() || app.questions.busy.has(props.question.id)}
                      >
                        <Icon name="adopt" size={11} />
                        Adopt &amp; reply
                      </button>
                    </Tooltip>
                  </form>
                  <Show when={activeAdoptConflict()}>
                    {(conflict) => (
                      <div
                        class="rounded-[var(--sy-radius-md)] border border-[var(--sy-amber-border)] bg-[var(--sy-raised)] px-3 py-2 space-y-2 fs-12"
                        data-testid="question-adopt-conflict"
                        role="alert"
                      >
                        <Show
                          when={conflict().adopt.state === 'cannot_stop'}
                          fallback={
                            <>
                              <p class="m-0 text-[var(--sy-text-secondary)] leading-relaxed">
                                {conflict().adopt.pid
                                  ? `External CLI (PID ${conflict().adopt.pid}) is still active`
                                  : 'This external session is still active'}
                                <Show when={conflict().adopt.active_jobs}>
                                  {(jobs) => (
                                    <>
                                      {' '}
                                      ({jobs()} active background job{jobs() === 1 ? '' : 's'})
                                    </>
                                  )}
                                </Show>
                                . Stopping it closes that CLI process so Syre can resume the session
                                and deliver your reply.
                              </p>
                              <div class="flex flex-wrap items-center justify-end gap-1.5">
                                <button
                                  type="button"
                                  class="sy-btn sy-btn-sm"
                                  onClick={() => setAdoptConflict(null)}
                                >
                                  Cancel
                                </button>
                                <button
                                  type="button"
                                  class="sy-btn sy-btn-sm sy-btn-danger"
                                  data-testid="question-adopt-force"
                                  disabled={
                                    (!text().trim() && !conflict().optionId) ||
                                    app.questions.busy.has(props.question.id)
                                  }
                                  onClick={() => sendAdoptReply(true, conflict().optionId)}
                                >
                                  Stop CLI &amp; reply
                                </button>
                              </div>
                            </>
                          }
                        >
                          <p class="m-0 text-[var(--sy-text-secondary)] leading-relaxed">
                            {conflict().adopt.reason ||
                              conflict().error ||
                              'Close this session in its app or terminal first, then click Adopt & reply.'}
                          </p>
                          <div class="flex justify-end">
                            <button
                              type="button"
                              class="sy-btn sy-btn-sm"
                              onClick={() => setAdoptConflict(null)}
                            >
                              OK
                            </button>
                          </div>
                        </Show>
                      </div>
                    )}
                  </Show>
                </Show>
              </div>
            </Show>
          }
        >
          <Show when={props.question.allow_text || !props.question.options?.length}>
            <Show when={otherOpen() || !props.question.options?.length || (hasProposal() && vetoOpen())}>
              <form
                class="flex items-center gap-1.5"
                onSubmit={(ev) => {
                  ev.preventDefault();
                  sendText();
                }}
              >
                <label class="sy-sr-only" for={textId}>
                  Your answer
                </label>
                <input
                  id={textId}
                  type="text"
                  data-testid="question-other-input"
                  class="sy-field flex-1 min-w-0 h-8 fs-12.5"
                  placeholder="Type your own answer…"
                  value={text()}
                  onInput={(ev) => setText(ev.currentTarget.value)}
                  disabled={!canAnswer() || app.questions.busy.has(props.question.id)}
                />
                <button
                  type="submit"
                  class="sy-btn sy-btn-sm sy-btn-soft"
                  data-testid="question-other-send"
                  disabled={!text().trim() || !canAnswer() || app.questions.busy.has(props.question.id)}
                >
                  Send
                </button>
              </form>
            </Show>
          </Show>
        </Show>
      </Show>

      <Show when={pending() || canAnswer()}>
        <div class="flex flex-wrap items-center gap-1" data-testid="question-actions">
          <Show
            when={
              !isObserved() &&
              props.question.allow_text &&
              props.question.options?.length &&
              !otherOpen() &&
              !hasProposal()
            }
          >
            <button
              type="button"
              class="sy-btn sy-btn-sm"
              data-testid="question-other"
              onClick={() => setOtherOpen(true)}
            >
              Other…
            </button>
          </Show>
          <Show when={!isObserved()}>
            <Tooltip text="Ask the agent (a read-only copy of it) about this first (?)">
              <button
                type="button"
                class="sy-btn sy-btn-sm"
                data-testid="question-ask"
                onClick={askAbout}
              >
                <Icon name="question" size={12} />
                Ask about this
              </button>
            </Tooltip>
          </Show>
          <Show when={!isObserved() && props.question.status === 'open'}>
            <Tooltip text="The orchestrator decides and tells you why; you can override it (o)">
              <button
                type="button"
                class="sy-btn sy-btn-sm"
                data-testid="question-delegate"
                disabled={app.questions.busy.has(props.question.id)}
                onClick={() => void app.questions.delegate(props.question)}
              >
                <Icon name="orchestrator" size={12} />
                Let the orchestrator decide
              </button>
            </Tooltip>
          </Show>
          <Show when={pending()}>
            <Popover
              label="Snooze"
              role="menu"
              placement="bottom-start"
              open={snoozeOpen()}
              onOpenChange={(next) => setSnoozeOpen(next)}
              trigger={
                <>
                  <Icon name="clock" size={12} />
                  {snoozed() ? 'Snoozed' : 'Snooze'}
                </>
              }
              triggerClass="sy-btn sy-btn-sm"
              triggerTestId="question-snooze"
            >
              <For each={SNOOZE_CHOICES}>
                {(s) => (
                  <button
                    role="menuitem"
                    type="button"
                    class="sy-menu-item"
                    data-snooze={s.minutes}
                    onClick={() => void app.questions.snooze(props.question, s.minutes)}
                  >
                    {s.label}
                  </button>
                )}
              </For>
            </Popover>
          </Show>
          <Show when={isQuestionDismissible(props.question)}>
            <Tooltip text="Clear this from Decisions without sending a message to the agent">
              <button
                type="button"
                class="sy-btn sy-btn-sm"
                data-testid="question-dismiss"
                disabled={app.questions.busy.has(props.question.id)}
                onClick={() => void app.questions.dismiss(props.question)}
              >
                {props.question.source === 'prose' ? 'Not waiting on me' : 'Dismiss'}
              </button>
            </Tooltip>
          </Show>
          <Show when={props.compact}>
            <span class="flex-1" />
            <button
              type="button"
              class="sy-btn sy-btn-sm"
              data-testid="question-open-queue"
              onClick={() => app.questions.open(props.question.id)}
            >
              Open in Decisions
            </button>
          </Show>
        </div>
      </Show>

      <Show when={canRevert()}>
        <div
          class="rounded-[var(--sy-radius-md)] bg-[var(--sy-raised)] px-3 py-2 space-y-2 fs-12"
          data-testid="question-checkpoint-bar"
        >
          <div class="flex flex-wrap items-center justify-between gap-2">
            <span class="text-[var(--sy-text-secondary)]">
              <span class="font-medium text-[var(--sy-text)]">Override (roll forward)</span>
              <span> · pick an option above to send a correction note</span>
              <Show when={checkpointShortSha()}>
                {(sha) => (
                  <span class="font-mono-ide fs-11 text-[var(--sy-text-muted)]">
                    {' '}· checkpoint {sha()}
                  </span>
                )}
              </Show>
            </span>
            <Show when={!revertConfirmOpen()}>
              <Tooltip text="Reset the checkout to the pre-decision git snapshot and re-run with your answer">
                <button
                  type="button"
                  class="sy-btn sy-btn-sm"
                  data-testid="question-revert-open"
                  disabled={app.questions.busy.has(props.question.id)}
                  onClick={() => setRevertConfirmOpen(true)}
                >
                  <Icon name="refresh" size={12} />
                  Revert to checkpoint &amp; re-run
                </button>
              </Tooltip>
            </Show>
          </div>
          <Show when={revertConfirmOpen()}>
            <div
              class="rounded-[var(--sy-radius-sm)] bg-[var(--sy-surface-card)] px-2.5 py-2 space-y-2"
              data-testid="question-revert-confirm"
              role="alertdialog"
              aria-label="Confirm revert to checkpoint"
            >
              <p class="m-0 fs-11.5 text-[var(--sy-text-secondary)]">
                Reset the checkout to the pre-decision checkpoint
                <Show when={checkpointShortSha()}>
                  {(sha) => <span class="font-mono-ide text-[var(--sy-text)]"> {sha()}</span>}
                </Show>{' '}
                (discards post-decision changes) and re-run with:
              </p>
              <Show when={props.question.options?.length}>
                <div class="flex flex-wrap gap-1.5">
                  <For each={props.question.options ?? []}>
                    {(o) => (
                      <button
                        type="button"
                        class="sy-btn sy-btn-sm sy-btn-soft"
                        data-testid={`question-revert-option-${o.id}`}
                        disabled={app.questions.busy.has(props.question.id)}
                        onClick={() => revertWithOption(o)}
                      >
                        Revert &amp; pick “{o.label}”
                      </button>
                    )}
                  </For>
                </div>
              </Show>
              <Show when={props.question.allow_text || !props.question.options?.length}>
                <form
                  class="flex items-center gap-1.5"
                  onSubmit={(ev) => {
                    ev.preventDefault();
                    revertWithText();
                  }}
                >
                  <input
                    type="text"
                    class="sy-field flex-1 min-w-0 h-7 fs-12"
                    data-testid="question-revert-input"
                    aria-label="Replacement answer"
                    placeholder="Type replacement answer to revert & re-run…"
                    value={revertText()}
                    onInput={(ev) => setRevertText(ev.currentTarget.value)}
                    disabled={app.questions.busy.has(props.question.id)}
                  />
                  <button
                    type="submit"
                    class="sy-btn sy-btn-sm sy-btn-soft"
                    data-testid="question-revert-send"
                    disabled={!revertText().trim() || app.questions.busy.has(props.question.id)}
                  >
                    Revert &amp; re-run
                  </button>
                </form>
              </Show>
              <div class="flex justify-end">
                <button
                  type="button"
                  class="sy-btn sy-btn-sm"
                  data-testid="question-revert-cancel"
                  onClick={() => setRevertConfirmOpen(false)}
                >
                  Cancel
                </button>
              </div>
            </div>
          </Show>
        </div>
      </Show>

      <Show
        when={props.question.answer && !pending()}
        fallback={
          <Show when={!pending()}>
            <p class="fs-12 text-[var(--sy-text-muted)] m-0" data-testid="question-receipt">
              {closedText()}
            </p>
          </Show>
        }
      >
        <p
          class="flex items-start gap-1.5 fs-12 text-[var(--sy-green)] m-0"
          data-testid="question-receipt"
          role="status"
        >
          <Icon name="check" size={13} />
          <span>{receipt()}</span>
        </p>
      </Show>
    </article>
  );
}

export default QuestionCard;
