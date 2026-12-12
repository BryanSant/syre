import { Show, createMemo } from 'solid-js';
import {
  autopilotStopNotice,
  graceCountdownLabel,
  isAutoPermissionDelegation,
  isOrchestratorEscalated,
  orchestratorEscalationReason,
  proposalChoiceLabel,
} from '../../../core/state/questions-logic';
import { useApp } from '../../../core/app-context';
import { Icon } from '../../../shared/Icon';
import { Tooltip } from '../../../shared/Tooltip';
import type { QuestionCardState } from './question-card-state';

interface QuestionNoticesProps {
  card: QuestionCardState;
}

/** The draining bar of an automatic answer's countdown, with its label. */
function GraceCountdownBar(props: { card: QuestionCardState; label: string }) {
  const g = () => props.card.grace();
  const held = () => props.card.graceHeld();
  return (
    <Show when={g()}>
      {(grace) => (
        <div class="space-y-1.5" data-testid="question-grace-countdown">
          <span
            class={[
              'block font-mono-ide fs-11.5 font-medium',
              {
                'text-[var(--sy-red)]': grace().urgent && !held(),
                'text-[var(--sy-violet)]': held(),
                'text-[var(--sy-amber)]': !grace().urgent && !held(),
              },
            ]}
            data-testid="question-grace-label"
          >
            {graceCountdownLabel(props.card.question(), grace())}
          </span>
          <div
            class={['sy-grace-bar', { 'sy-grace-bar-track-held': held() }]}
            role="progressbar"
            aria-label={props.label}
            aria-valuemin={0}
            aria-valuemax={100}
            aria-valuenow={Math.round(grace().percent)}
            data-testid="question-grace-bar"
          >
            <div
              class={[
                'sy-grace-bar-fill',
                { 'sy-grace-bar-urgent': grace().urgent && !held(), 'sy-grace-bar-held': held() },
              ]}
              style={{ width: `${grace().percent}%` }}
            />
          </div>
        </div>
      )}
    </Show>
  );
}

/**
 * What stands between the ask and its actions when something else is deciding or has a
 * say: a manual-approval stop, the orchestrator handing it back, autopilot leaving it
 * with the user (not reversible, with its timeout counting down, or the loop cap), an
 * automatic answer counting down (Hold pauses it), or a proposed answer to accept, hold
 * or veto.
 */
export function QuestionNotices(props: QuestionNoticesProps) {
  const app = useApp();
  const q = () => props.card.question();
  const autoPermission = createMemo(() => isAutoPermissionDelegation(q()));
  const escalated = createMemo(() => isOrchestratorEscalated(q()));
  const fromRecommendation = createMemo(() => q().delegation?.source === 'recommendation');
  const proposalHeading = createMemo(() =>
    fromRecommendation() ? "Autopilot's proposed answer" : "The orchestrator's proposed answer",
  );
  const countdownLabel = createMemo(() =>
    autoPermission() ? 'Time remaining before auto-approval' : 'Time remaining before auto-answer',
  );
  // Autopilot left it with the user: not reversible (with a countdown when a timeout is
  // set), or the loop cap's check-in.
  const stopNotice = createMemo(() => autopilotStopNotice(q(), props.card.grace()));

  const delegationText = createMemo(() => {
    const d = q().delegation;
    if (!d) return '';
    const choice = d.label || d.text;
    switch (d.state) {
      case 'pending':
        return d.sent_at
          ? 'The orchestrator is deciding…'
          : 'Waiting for the orchestrator to finish its current turn…';
      case 'decided': {
        const secs = props.card.grace()?.remainingSeconds ?? 0;
        const who =
          d.source === 'auto_permission' || autoPermission()
            ? 'Auto mode will approve'
            : d.source === 'recommendation'
              ? 'Autopilot picked the recommended option'
              : 'The orchestrator chose';
        if (d.held_at) {
          return `${who} “${choice}” (timer held with ${secs}s left); pick another option or Resume.`;
        }
        return `${who} “${choice}”${d.rationale ? `: ${d.rationale}` : '.'} It goes to the agent${secs ? ` in about ${secs}s` : ' shortly'}; pick another option to override.`;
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

  const holdButton = () => (
    <Tooltip
      text={
        stopNotice()
          ? 'Pause or resume the countdown after which autopilot continues'
          : autoPermission()
            ? 'Pause or resume the auto-approval countdown while you review'
            : 'Pause or resume the auto-answer countdown while you review'
      }
    >
      <button
        type="button"
        class="sy-btn sy-btn-sm sy-btn-soft"
        data-testid="question-hold"
        disabled={props.card.busy()}
        aria-pressed={props.card.graceHeld() ? 'true' : 'false'}
        onClick={() => void app.questions.toggleGraceHold(q().id)}
      >
        {props.card.graceHeld() ? 'Resume' : 'Hold'}
      </button>
    </Tooltip>
  );

  return (
    <>
      <Show when={q().hard_stop && props.card.pending()}>
        <div class="sy-q-note" data-testid="question-hard-stop" role="status">
          <Icon name="lock" size={13} class="mt-0.5 shrink-0" />
          <span class="min-w-0">
            <span class="font-medium text-[var(--sy-text)]">Manual approval required</span>
            <Show when={q().hard_stop_reason}>{(reason) => <span> · {reason()}</span>}</Show>
          </span>
        </div>
      </Show>

      <Show when={escalated()}>
        <div class="sy-q-note" data-tone="violet" data-testid="question-escalated-banner" role="status">
          <Icon name="orchestrator" size={14} class="mt-0.5 shrink-0 text-[var(--sy-violet)]" />
          <span class="min-w-0">
            <span class="font-semibold text-[var(--sy-violet)]">Orchestrator escalated to you</span>
            <Show when={orchestratorEscalationReason(q())}>{(reason) => <span>: {reason()}</span>}</Show>
          </span>
        </div>
      </Show>

      <Show when={stopNotice()}>
        {(text) => (
          <div
            class="sy-q-note flex-col !gap-2"
            data-tone={q().delegation?.stop === 'loop_cap' ? 'violet' : 'amber'}
            data-testid="question-autopilot-stop"
            data-stop={q().delegation?.stop}
            role="status"
          >
            <p class="m-0 flex items-start gap-1.5">
              <Icon
                name={q().delegation?.stop === 'loop_cap' ? 'orchestrator' : 'lock'}
                size={13}
                class="mt-0.5 shrink-0"
              />
              <span>{text()}</span>
            </p>
            <Show when={props.card.grace()}>
              <div class="flex items-end gap-3 w-full">
                <div class="flex-1 min-w-0">
                  <GraceCountdownBar card={props.card} label="Time remaining before autopilot continues" />
                </div>
                {holdButton()}
              </div>
            </Show>
          </div>
        )}
      </Show>

      <Show
        when={props.card.hasProposal()}
        fallback={
          <Show when={delegationText()}>
            {(text) => (
              <div
                class="sy-q-note flex-col !gap-2"
                data-tone={autoPermission() && !props.card.graceHeld() ? 'amber' : 'violet'}
                data-testid="question-delegation"
                role="status"
              >
                <p class="m-0 flex items-start gap-1.5">
                  <Icon name={autoPermission() ? 'clock' : 'orchestrator'} size={13} class="mt-0.5 shrink-0" />
                  <span>{text()}</span>
                </p>
                <Show when={props.card.grace()}>
                  <div class="flex items-end gap-3 w-full">
                    <div class="flex-1 min-w-0">
                      <GraceCountdownBar card={props.card} label={countdownLabel()} />
                    </div>
                    {holdButton()}
                  </div>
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
              class="sy-q-label !mb-0 inline-flex items-center gap-1.5 !text-[var(--sy-violet)]"
              data-testid="question-proposal-heading"
            >
              <Icon name="orchestrator" size={13} />
              {proposalHeading()}
            </span>
            <Show when={props.card.graceHeld()}>
              <span class="sy-q-pill !text-[var(--sy-violet)]" data-testid="question-proposal-held-pill">
                Held
              </span>
            </Show>
          </header>
          <Show when={proposalChoiceLabel(q().delegation)}>
            {(choice) => (
              <div class="fs-14 font-semibold leading-snug" data-testid="question-proposal-choice">
                {choice()}
              </div>
            )}
          </Show>
          <Show when={q().delegation?.rationale}>
            {(rationale) => (
              <p
                class="m-0 fs-12.5 leading-relaxed text-[var(--sy-text-secondary)] whitespace-pre-wrap"
                data-testid="question-proposal-rationale"
              >
                {rationale()}
              </p>
            )}
          </Show>
          <GraceCountdownBar card={props.card} label="Time remaining before auto-answer" />
          <div class="flex flex-wrap items-center gap-2" data-testid="question-proposal-actions">
            <Tooltip text="Commit this proposed answer immediately">
              <button
                type="button"
                class="sy-btn sy-btn-primary sy-q-btn"
                data-testid="question-accept-now"
                disabled={props.card.busy()}
                onClick={() => props.card.acceptProposal()}
              >
                Accept now
                <span class="sy-q-key" aria-hidden="true">
                  ⏎
                </span>
              </button>
            </Tooltip>
            <Show when={props.card.grace()}>{holdButton()}</Show>
            <Tooltip text="Pick another option or write your own answer to override this proposal">
              <button
                type="button"
                class="sy-btn sy-btn-sm sy-btn-soft"
                data-testid="question-veto-toggle"
                aria-expanded={props.card.vetoOpen() ? 'true' : 'false'}
                disabled={props.card.busy()}
                onClick={() => props.card.setVetoOpen(!props.card.vetoOpen())}
              >
                {props.card.vetoOpen() ? 'Hide the options' : 'Choose differently'}
              </button>
            </Tooltip>
          </div>
        </section>
      </Show>
    </>
  );
}
