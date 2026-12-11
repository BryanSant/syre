import { Show, createMemo } from 'solid-js';
import { type DecisionEntry, decisionOwnershipLabel } from '../../core/state/decisions.store';
import { answerLabel } from '../../core/state/questions-logic';
import { useApp } from '../../core/app-context';
import { elapsedSince } from '../../shared/duration';
import { Icon } from '../../shared/Icon';
import { ELEVATED_STAKES_HINT, spokenDuration } from '../questions/question-shape';
import './DecisionItem.css';

export interface DecisionItemProps {
  entry: DecisionEntry;
  /** In the Decisions dialog's queue: whether this is the decision the detail pane shows. */
  current?: boolean;
  /** What activating it does instead of opening the Decisions dialog on it. */
  onSelect?: (entry: DecisionEntry) => void;
  class?: string;
}

const KIND_NAMES: Record<DecisionEntry['kind'], string> = {
  question: 'Question',
  request: 'Request',
  veto: 'Veto',
  review: 'Ready for review',
  override: 'Override request',
  policy: 'Policy change',
  shells: 'Shells left running',
  deploy: 'Deploy awaiting approval',
  runbook: 'Runbook awaiting approval',
  prepare: 'Checkout prep failed',
};

/**
 * One decision as a row, the same wherever decisions are listed (the Decisions dialog's
 * queue, Work's Decisions rail, the phone inbox, a session on a phone): the ask on one
 * line, who asks, on which machine and how long it has waited, and its kind. Under it,
 * only when there is one: an automatic answer counting down, a proposed answer, why it
 * was escalated, what rides on it. Activating it opens the Decisions dialog on it.
 */
export function DecisionItem(props: DecisionItemProps) {
  const app = useApp();
  const e = () => props.entry;

  const tone = createMemo(() => {
    if (!e().pending) return 'done';
    if (e().escalated || e().tag === 'P1') return 'urgent';
    if (e().question?.observed) return 'outside';
    return e().tag === 'P3' ? 'quiet' : 'waiting';
  });
  const waitedMs = createMemo(() => {
    const since = Date.parse(e().at);
    return Number.isNaN(since) ? -1 : Math.max(0, app.decisions.now() - since);
  });
  const meta = createMemo(() => {
    const q = e().question;
    if (!q) return e().meta;
    const last = e().pending
      ? `waiting ${elapsedSince(e().at, app.decisions.now())}`
      : answerLabel(q.answer) || 'closed';
    return [e().who, e().machine, last].filter(Boolean).join(' · ');
  });
  const label = createMemo(() => {
    const kind =
      e().kind === 'question'
        ? `${e().kindLabel.charAt(0).toUpperCase()}${e().kindLabel.slice(1)}`
        : e().kind === 'veto'
          ? e().tag === 'P1'
            ? 'Veto not acknowledged'
            : 'Veto awaiting acknowledgement'
          : KIND_NAMES[e().kind];
    const waited = e().pending && e().question ? `, waiting ${spokenDuration(waitedMs())}` : '';
    const from = e().question ? [e().who, e().machine].filter(Boolean).join(', ') : e().meta;
    const stakes = e().stakes === 'elevated' ? ` ${ELEVATED_STAKES_HINT}.` : '';
    return `${kind} (${decisionOwnershipLabel(e().ownership)}): ${e().title}. ${from}${waited}.${stakes}`;
  });

  return (
    <button
      type="button"
      data-testid="decision-item"
      class={[
        'sy-dec-item',
        {
          'sy-dec-dim': !e().pending,
          // The dialog's queue stays calm: a new arrival pulses on the page, not in the list.
          'sy-dec-arrived': !!e().arrived && !e().escalated && props.current === undefined,
          'sy-dec-escalated': !!e().escalated,
        },
        props.class,
      ]}
      aria-current={props.current ? 'true' : undefined}
      aria-label={label()}
      data-attention={e().escalated ? 'escalated' : e().arrived ? 'arrived' : undefined}
      data-decision={e().key}
      data-queue-item={props.current !== undefined ? e().sid : undefined}
      data-ownership={e().ownership}
      data-kind={e().kind}
      data-impact={e().impact ?? undefined}
      data-question={e().kind === 'question' ? e().sid : undefined}
      data-request={e().kind === 'request' ? e().sid : undefined}
      data-override={e().kind === 'override' ? e().sid : undefined}
      data-policy={e().kind === 'policy' ? e().sid : undefined}
      data-veto={e().kind === 'veto' ? e().sid : undefined}
      data-shells={e().kind === 'shells' ? e().sid : undefined}
      data-deploy={e().kind === 'deploy' ? e().sid : undefined}
      data-runbook={e().kind === 'runbook' ? e().sid : undefined}
      onClick={() => (props.onSelect ? props.onSelect(e()) : app.decisions.open(e().key))}
    >
      <span class="sy-dec-dot" data-tone={tone()} aria-hidden="true" />
      <span class="flex-1 min-w-0">
        <span class="sy-dec-title">{e().title}</span>
        <span class="sy-dec-meta">{meta()}</span>

        <Show
          when={
            e().questionImpact === 'high' ||
            e().reversibility === 'hard_to_reverse' ||
            e().stakes === 'elevated' ||
            (e().blocksCount ?? 0) > 0 ||
            e().hardStop
          }
        >
          <span class="flex flex-wrap items-center gap-1.5 mt-1.5">
            <Show when={e().questionImpact === 'high'}>
              <span class="sy-dec-pill sy-dec-pill-impact" data-testid="decision-impact-badge">
                High impact
              </span>
            </Show>
            <Show when={e().reversibility === 'hard_to_reverse'}>
              <span class="sy-dec-pill sy-dec-pill-reversibility" data-testid="decision-reversibility-badge">
                Hard to reverse
              </span>
            </Show>
            <Show when={e().stakes === 'elevated'}>
              <span class="sy-dec-pill" data-testid="decision-stakes-badge" title={ELEVATED_STAKES_HINT}>
                elevated
              </span>
            </Show>
            <Show when={(e().blocksCount ?? 0) > 0}>
              <span class="sy-dec-pill" data-testid="decision-blocks-badge">
                Blocks {e().blocksCount}
              </span>
            </Show>
            <Show when={e().hardStop}>
              <span class="sy-hard-stop-badge" data-testid="decision-hard-stop">
                <Icon name="lock" size={10} />
                <span class="truncate">
                  Manual approval required
                  <Show when={e().hardStopReason}>{(reason) => <> · {reason()}</>}</Show>
                </span>
              </span>
            </Show>
          </span>
        </Show>

        <Show when={e().proposalChoice}>
          {(choice) => (
            <span class="sy-dec-proposal-preview mt-1.5" data-testid="decision-proposal-preview">
              <Icon name="orchestrator" size={11} />
              <span class="truncate">
                <span class="font-medium">
                  {e().proposalSource === 'recommendation' ? 'Autopilot proposes:' : 'Orchestrator proposes:'}
                </span>{' '}
                {choice()}
              </span>
            </span>
          )}
        </Show>

        <Show when={e().orchestratorEscalated}>
          <span class="sy-dec-proposal-preview mt-1.5" data-testid="decision-escalated-reason">
            <Icon name="orchestrator" size={11} />
            <span class="truncate">
              <span class="font-medium">Escalated:</span>{' '}
              {e().orchestratorEscalationReason || 'Needs your decision'}
            </span>
          </span>
        </Show>

        <Show when={!e().hardStop && e().gracePercent !== undefined}>
          <Show when={e().graceLabel}>
            {(text) => (
              <span
                class={[
                  'block truncate font-mono-ide fs-10.5 mt-1',
                  {
                    'text-[var(--sy-red)]': !!e().graceUrgent,
                    'text-[var(--sy-violet)]': !!e().graceHeld,
                    'text-[var(--sy-amber)]': !e().graceUrgent && !e().graceHeld,
                  },
                ]}
                data-testid="decision-grace-label"
              >
                {text()}
              </span>
            )}
          </Show>
          <span
            class={['sy-grace-bar block mt-1', { 'sy-grace-bar-track-held': !!e().graceHeld }]}
            data-testid="decision-grace-bar"
            aria-hidden="true"
          >
            <span
              class={[
                'sy-grace-bar-fill block',
                { 'sy-grace-bar-urgent': !!e().graceUrgent, 'sy-grace-bar-held': !!e().graceHeld },
              ]}
              style={{ width: `${e().gracePercent ?? 0}%` }}
            />
          </span>
        </Show>
      </span>
      <span class="sy-dec-kind" aria-hidden="true">
        {e().kindLabel}
      </span>
    </button>
  );
}

export default DecisionItem;
