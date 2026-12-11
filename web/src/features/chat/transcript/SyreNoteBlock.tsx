import { createSignal, For, Show } from 'solid-js';
import type { BoardPulse } from '../../../core/models/agent-chat.models';
import type { SyreNoteItem } from '../../../core/state/chat-transcript';
import { DisclosureButton } from '../../../shared/disclosure/Disclosure';
import { Icon } from '../../../shared/Icon';
import { Collapse } from '../../../shared/motion/Collapse';
import { ActivityStamp } from './ActivityStamp';
import {
  autopilotLabel,
  formatTriggerDetail,
  pulseBoardSummary,
  pulseExtraNote,
  pulseHeadline,
  pulseTone,
  syreNoteHeadline,
  triggerKindLabel,
} from './pulse-summary';

/**
 * A hub-injected board pulse or Syre fleet note in the transcript: renders as a subtle
 * centered hairline divider with a compact summary pill, collapsed by default and
 * expandable to inspect the structured fields.
 */
export function SyreNoteBlock(props: { note: SyreNoteItem; dense?: boolean }) {
  const [expanded, setExpanded] = createSignal(false);

  return (
    <Show when={props.note.pulse} fallback={<PlainSyreNote note={props.note} dense={props.dense} expanded={expanded()} onToggle={() => setExpanded((v) => !v)} />}>
      {(pulse) => (
        <PulseDivider
          pulse={pulse()}
          text={props.note.text}
          at={props.note.at}
          dense={props.dense}
          expanded={expanded()}
          onToggle={() => setExpanded((v) => !v)}
        />
      )}
    </Show>
  );
}

function PulseDivider(props: {
  pulse: BoardPulse;
  text: string;
  at: string;
  dense?: boolean;
  expanded: boolean;
  onToggle: () => void;
}) {
  const tone = () => pulseTone(props.pulse);
  const headline = () => pulseHeadline(props.pulse);
  const extraNote = () => pulseExtraNote(props.text);
  const triggers = () => props.pulse.triggers ?? [];
  const notable = () => props.pulse.fleet_notable ?? [];

  return (
    <div class="min-w-0" data-testid="chat-pulse" role="region" aria-label={`Syre pulse: ${headline()}`}>
      <div class="flex items-center gap-2 fs-11.5 text-[var(--sy-text-muted)]">
        <Show when={!props.dense}>
          <span class="h-px flex-1 bg-[var(--sy-hairline)]" aria-hidden="true" />
        </Show>
        <DisclosureButton
          expanded={props.expanded}
          onClick={() => props.onToggle()}
          class={[
            'inline-flex min-w-0 max-w-full items-center gap-1.5 rounded-full border px-2.5 py-0.5 fs-11.5 transition-colors cursor-pointer',
            tone() === 'warn'
              ? 'border-[var(--sy-amber-border)] bg-[var(--sy-amber-soft)] text-[var(--sy-amber-fg)] hover:bg-[var(--sy-amber-soft-hover)]'
              : 'border-[var(--sy-hairline)] bg-[var(--sy-surface-1)] text-[var(--sy-text-muted)] hover:border-[var(--sy-border)] hover:text-[var(--sy-text-secondary)]',
          ]}
          data-testid="chat-pulse-toggle"
        >
          <Icon
            name="activity"
            size={13}
            class={tone() === 'warn' ? 'shrink-0 text-[var(--sy-amber-fg)]' : 'shrink-0 text-[var(--sy-blue)]'}
          />
          <span class="shrink-0 font-medium text-[var(--sy-text-secondary)]">Pulse</span>
          <span aria-hidden="true" class="shrink-0 opacity-60">
            ·
          </span>
          <span class="min-w-0 truncate">{headline()}</span>
          <Show
            when={props.pulse.time}
            fallback={<ActivityStamp at={props.at} showTime={true} class="shrink-0 opacity-75" />}
          >
            {(ts) => <span class="shrink-0 font-mono-ide fs-10.5 opacity-75">{ts()}</span>}
          </Show>
        </DisclosureButton>
        <Show when={!props.dense}>
          <span class="h-px flex-1 bg-[var(--sy-hairline)]" aria-hidden="true" />
        </Show>
      </div>

      <Collapse when={props.expanded}>
        <div
          class="mt-2 rounded-[var(--sy-radius-md)] border border-[var(--sy-hairline)] bg-[var(--sy-surface-1)] px-3 py-2.5 fs-11.5 text-[var(--sy-text-secondary)] space-y-2"
          data-testid="chat-pulse-details"
        >
          <div class="flex flex-wrap items-center gap-x-3 gap-y-1 fs-11 text-[var(--sy-text-muted)]">
            <span
              class={[
                'inline-flex items-center rounded-full px-1.5 py-0.5 font-medium',
                props.pulse.autopilot_state === 'on'
                  ? 'bg-[var(--sy-blue-soft)] text-[var(--sy-blue)]'
                  : props.pulse.autopilot_state === 'paused'
                    ? 'bg-[var(--sy-amber-soft)] text-[var(--sy-amber-fg)]'
                    : 'bg-[var(--sy-surface-2)] text-[var(--sy-text-muted)]',
              ]}
            >
              {autopilotLabel(props.pulse.autopilot_state)}
            </span>
            <span>
              <span class="font-medium text-[var(--sy-text-secondary)]">Fleet:</span>{' '}
              <span class="font-mono-ide">
                {props.pulse.fleet_up}/{props.pulse.fleet_total}
              </span>{' '}
              up
            </span>
            <Show when={props.pulse.time}>
              {(ts) => <span class="ml-auto font-mono-ide">{ts()}</span>}
            </Show>
          </div>

          <Show when={notable().length > 0}>
            <div class="fs-11 text-[var(--sy-text-muted)]">
              <span class="font-medium text-[var(--sy-text-secondary)]">Machines:</span>{' '}
              {notable().join('; ')}
            </div>
          </Show>

          <div class="fs-11 text-[var(--sy-text-muted)]">
            <span class="font-medium text-[var(--sy-text-secondary)]">Board:</span>{' '}
            {pulseBoardSummary(props.pulse)}
          </div>

          <Show when={triggers().length > 0}>
            <div class="space-y-1 border-t border-[var(--sy-hairline)] pt-2">
              <div class="fs-10.5 font-semibold uppercase tracking-wide text-[var(--sy-text-muted)]">
                Triggers
              </div>
              <ul class="m-0 list-none space-y-1 p-0">
                <For each={triggers()} keyed={false}>
                  {(tr) => (
                    <li class="flex min-w-0 items-baseline gap-2 fs-11.5">
                      <span class="shrink-0 rounded bg-[var(--sy-surface-2)] px-1.5 py-0.5 font-mono-ide fs-10 text-[var(--sy-text-muted)]">
                        {triggerKindLabel(tr().kind)}
                      </span>
                      <span class="min-w-0 flex-1 break-words text-[var(--sy-text-secondary)]">
                        {formatTriggerDetail(tr())}
                      </span>
                    </li>
                  )}
                </For>
              </ul>
            </div>
          </Show>

          <Show when={extraNote()}>
            {(extra) => (
              <div class="border-t border-[var(--sy-hairline)] pt-2 whitespace-pre-wrap break-words fs-11.5 text-[var(--sy-text-muted)]">
                {extra()}
              </div>
            )}
          </Show>
        </div>
      </Collapse>
    </div>
  );
}

function PlainSyreNote(props: {
  note: SyreNoteItem;
  dense?: boolean;
  expanded: boolean;
  onToggle: () => void;
}) {
  const headline = () => syreNoteHeadline(props.note.text);

  return (
    <div class="min-w-0" data-testid="chat-syre-note" role="region" aria-label={`Syre note: ${headline()}`}>
      <div class="flex items-center gap-2 fs-11.5 text-[var(--sy-text-muted)]">
        <Show when={!props.dense}>
          <span class="h-px flex-1 bg-[var(--sy-hairline)]" aria-hidden="true" />
        </Show>
        <DisclosureButton
          expanded={props.expanded}
          onClick={() => props.onToggle()}
          class="inline-flex min-w-0 max-w-full items-center gap-1.5 rounded-full border border-[var(--sy-hairline)] bg-[var(--sy-surface-1)] px-2.5 py-0.5 fs-11.5 text-[var(--sy-text-muted)] hover:border-[var(--sy-border)] hover:text-[var(--sy-text-secondary)] transition-colors cursor-pointer"
          data-testid="chat-syre-note-toggle"
        >
          <Icon name="info" size={13} class="shrink-0" />
          <span class="shrink-0 font-medium text-[var(--sy-text-secondary)]">Syre</span>
          <span aria-hidden="true" class="shrink-0 opacity-60">
            ·
          </span>
          <span class="min-w-0 truncate">{headline()}</span>
          <ActivityStamp at={props.note.at} showTime={true} class="shrink-0 opacity-75" />
        </DisclosureButton>
        <Show when={!props.dense}>
          <span class="h-px flex-1 bg-[var(--sy-hairline)]" aria-hidden="true" />
        </Show>
      </div>

      <Collapse when={props.expanded}>
        <div
          class="mt-2 rounded-[var(--sy-radius-md)] border border-[var(--sy-hairline)] bg-[var(--sy-surface-1)] px-3 py-2 fs-11.5 whitespace-pre-wrap break-words text-[var(--sy-text-secondary)]"
          data-testid="chat-syre-note-details"
        >
          {props.note.text}
        </div>
      </Collapse>
    </div>
  );
}
