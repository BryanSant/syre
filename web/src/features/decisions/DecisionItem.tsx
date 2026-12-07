import { Show, createMemo } from 'solid-js';
import { type DecisionEntry, decisionOwnershipLabel } from '../../core/state/decisions.store';
import { useApp } from '../../core/app-context';
import { Icon } from '../../shared/Icon';
import './DecisionItem.css';

export interface DecisionItemProps {
  entry: DecisionEntry;
  class?: string;
}

/**
 * One decision item, identical wherever decisions are listed (Work's Decisions rail, the
 * phone inbox, Observe, Plan): priority tag, ownership badge, what is asked, who and how
 * long. Activating it opens the Decisions dialog on it.
 */
export function DecisionItem(props: DecisionItemProps) {
  const app = useApp();

  const label = createMemo(() => {
    const e = props.entry;
    const veto = e.tag === 'P1' ? 'Veto not acknowledged' : 'Veto awaiting acknowledgement';
    const kind = {
      question: 'Question',
      request: 'Request',
      veto,
      review: 'Ready for review',
      override: 'Override request',
      policy: 'Policy change',
      shells: 'Shells left running',
      deploy: 'Deploy awaiting approval',
      runbook: 'Runbook awaiting approval',
      prepare: 'Checkout prep failed',
    }[e.kind];
    return `${kind} (${decisionOwnershipLabel(e.ownership)}): ${e.title}. ${e.meta}`;
  });

  return (
    <button
      type="button"
      data-testid="decision-item"
      class={[
        'sy-dec-item',
        {
          'sy-dec-dim': !props.entry.pending,
          'sy-dec-arrived': !!props.entry.arrived && !props.entry.escalated,
          'sy-dec-escalated': !!props.entry.escalated,
        },
        props.class,
      ]}
      data-attention={
        props.entry.escalated ? 'escalated' : props.entry.arrived ? 'arrived' : undefined
      }
      data-decision={props.entry.key}
      data-ownership={props.entry.ownership}
      data-kind={props.entry.kind}
      data-impact={props.entry.impact ?? undefined}
      data-question={props.entry.kind === 'question' ? props.entry.sid : undefined}
      data-request={props.entry.kind === 'request' ? props.entry.sid : undefined}
      data-override={props.entry.kind === 'override' ? props.entry.sid : undefined}
      data-policy={props.entry.kind === 'policy' ? props.entry.sid : undefined}
      data-veto={props.entry.kind === 'veto' ? props.entry.sid : undefined}
      data-shells={props.entry.kind === 'shells' ? props.entry.sid : undefined}
      data-deploy={props.entry.kind === 'deploy' ? props.entry.sid : undefined}
      data-runbook={props.entry.kind === 'runbook' ? props.entry.sid : undefined}
      aria-label={label()}
      onClick={() => app.decisions.open(props.entry.key)}
    >
      <span class="sy-dec-tag" data-tag={props.entry.tag} aria-hidden="true">
        {props.entry.tag}
      </span>
      <span class="flex-1 min-w-0">
        <span class="block line-clamp-2 [overflow-wrap:anywhere] text-[var(--sy-text)]">
          {props.entry.title}
        </span>
        <span class="block truncate fs-11.5 text-[var(--sy-text-muted)] mt-0.5">
          {props.entry.meta}
        </span>
        <span class="flex flex-wrap items-center gap-1.5 mt-1.5">
          <span
            class={['sy-dec-ownership', { 'sy-dec-ownership-held': !!props.entry.graceHeld }]}
            data-ownership={props.entry.ownership}
            data-testid="decision-ownership-badge"
          >
            {decisionOwnershipLabel(props.entry.ownership)}
          </span>
          <Show when={props.entry.questionImpact === 'high'}>
            <span class="sy-dec-pill sy-dec-pill-impact" data-testid="decision-impact-badge">
              High impact
            </span>
          </Show>
          <Show when={props.entry.reversibility === 'hard_to_reverse'}>
            <span
              class="sy-dec-pill sy-dec-pill-reversibility"
              data-testid="decision-reversibility-badge"
            >
              Hard to reverse
            </span>
          </Show>
          <Show when={(props.entry.blocksCount ?? 0) > 0}>
            <span class="sy-dec-pill sy-dec-pill-blocks" data-testid="decision-blocks-badge">
              Blocks {props.entry.blocksCount}
            </span>
          </Show>
          <Show when={props.entry.hardStop}>
            <span
              class="sy-hard-stop-badge"
              data-testid="decision-hard-stop"
              title={
                props.entry.hardStopReason
                  ? `Manual approval required · ${props.entry.hardStopReason}`
                  : 'Manual approval required'
              }
            >
              <Icon name="lock" size={10} />
              <span class="truncate">
                Manual approval required
                <Show when={props.entry.hardStopReason}>
                  {(reason) => <> · {reason()}</>}
                </Show>
              </span>
            </span>
          </Show>
        </span>

        <Show when={props.entry.proposalChoice}>
          {(choice) => (
            <span
              class="sy-dec-proposal-preview mt-1.5"
              data-testid="decision-proposal-preview"
              title={
                (props.entry.proposalSource === 'recommendation'
                  ? 'Autopilot proposes: '
                  : 'Orchestrator proposes: ') + choice()
              }
            >
              <Icon name="orchestrator" size={11} />
              <span class="truncate">
                <span class="font-medium">
                  {props.entry.proposalSource === 'recommendation'
                    ? 'Autopilot proposes:'
                    : 'Orchestrator proposes:'}
                </span>{' '}
                {choice()}
              </span>
            </span>
          )}
        </Show>

        <Show when={props.entry.orchestratorEscalated}>
          <span
            class="sy-dec-proposal-preview mt-1.5"
            data-testid="decision-escalated-reason"
            title={
              props.entry.orchestratorEscalationReason
                ? `Orchestrator escalated to you: ${props.entry.orchestratorEscalationReason}`
                : 'Orchestrator escalated to you'
            }
          >
            <Icon name="orchestrator" size={11} />
            <span class="truncate">
              <span class="font-medium">Escalated:</span>{' '}
              {props.entry.orchestratorEscalationReason || 'Needs your decision'}
            </span>
          </span>
        </Show>

        <Show when={!props.entry.hardStop && props.entry.gracePercent !== undefined}>
          <Show when={props.entry.graceLabel}>
            {(gl) => (
              <span
                class={[
                  'block truncate font-mono-ide fs-10.5 mt-1',
                  {
                    'text-[var(--sy-red)]': !!props.entry.graceUrgent,
                    'text-[var(--sy-violet)]': !!props.entry.graceHeld,
                    'text-[var(--sy-amber)]': !props.entry.graceUrgent && !props.entry.graceHeld,
                  },
                ]}
                data-testid="decision-grace-label"
              >
                {gl()}
              </span>
            )}
          </Show>
          <span
            class={[
              'sy-grace-bar block mt-1',
              { 'sy-grace-bar-track-held': !!props.entry.graceHeld },
            ]}
            data-testid="decision-grace-bar"
            aria-hidden="true"
          >
            <span
              class={[
                'sy-grace-bar-fill block',
                {
                  'sy-grace-bar-urgent': !!props.entry.graceUrgent,
                  'sy-grace-bar-held': !!props.entry.graceHeld,
                },
              ]}
              style={{ width: `${props.entry.gracePercent ?? 0}%` }}
            />
          </span>
        </Show>
      </span>
      <span class="shrink-0 text-[var(--sy-text-muted)]" aria-hidden="true">
        <Icon name="chevron-right" size={13} />
      </span>
    </button>
  );
}

export default DecisionItem;
