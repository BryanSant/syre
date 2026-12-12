import { For, Show, createMemo } from 'solid-js';
import type { QuestionOption } from '../../../core/models/question.models';
import { observedClientLabel } from '../../../core/state/work-logic';
import { Icon } from '../../../shared/Icon';
import { Tooltip } from '../../../shared/Tooltip';
import { agentName, primaryLabel } from '../question-shape';
import type { QuestionCardState } from './question-card-state';

interface QuestionActionsProps {
  card: QuestionCardState;
  /** Show the key hints (the Decisions dialog on a desktop). */
  keys: boolean;
  /** "Discuss" as an icon beside the typed answer instead of a button on this row. */
  compactDiscuss: boolean;
}

function KeyHint(props: { show: boolean; children: string }) {
  return (
    <Show when={props.show}>
      <span class="sy-q-key" aria-hidden="true">
        {props.children}
      </span>
    </Show>
  );
}

/**
 * "Discuss in a side chat": a fork of the asking session answers, the session itself is
 * not touched. Present on every card; off for a session Syre does not run yet.
 */
export function DiscussButton(props: { card: QuestionCardState; keys: boolean; compact: boolean }) {
  const off = () => !props.card.discussable();
  const why = () =>
    props.card.observed() && props.card.pending()
      ? 'A read-only copy of the agent answers without touching your terminal session'
      : props.compact
        ? 'Discuss in a side chat: a copy of the agent answers, its session is not touched'
        : 'A copy of the agent answers; its session is not touched';
  return (
    <Tooltip text={why()}>
      <button
        type="button"
        class={['sy-btn sy-btn-soft sy-q-btn sy-q-discuss', { 'px-3': props.compact }]}
        data-testid="question-discuss"
        aria-label={props.compact ? 'Discuss in a side chat' : undefined}
        aria-keyshortcuts={props.keys ? 'D' : undefined}
        disabled={off()}
        onClick={() => props.card.discuss()}
      >
        <Icon name="git-branch" size={15} />
        <Show when={!props.compact}>
          <span class="max-md:hidden">Discuss in a side chat</span>
          <span class="md:hidden">Discuss first</span>
          <KeyHint show={props.keys}>D</KeyHint>
        </Show>
      </button>
    </Tooltip>
  );
}

/**
 * An observed session's one line, plain to see above the buttons: answering here closes
 * the CLI session where it runs and continues it in Syre (a permission prompt adds that
 * Allow covers the one action shown), or, where it cannot be adopted, that it can only be
 * answered where it runs.
 */
export function QuestionAdoptNote(props: { card: QuestionCardState }) {
  const client = createMemo(() => observedClientLabel(props.card.question().observed_client));
  const permission = () => props.card.layout().kind === 'permission';
  return (
      <Show when={props.card.observed() && props.card.pending()}>
        <Show
          when={props.card.adopting()}
          fallback={
            <p class="sy-q-note m-0" data-testid="question-observed-readonly">
              Started {client() ? `in ${client()}` : 'outside Syre'}: reply in its own app or terminal, or
              dismiss it if it is not waiting on you.
            </p>
          }
        >
          <p class="sy-q-note m-0" data-tone="amber" data-testid="question-adopt-note" role="note">
            <Icon name="shell" size={15} class="shrink-0 mt-0.5" />
            <span>
              <strong class="font-semibold">
                Answering here closes this CLI session in {client() ?? 'your terminal'} and continues it in Syre.
              </strong>
              <Show when={permission()}>
                {' '}
                Allow lets the agent run this one action there; anything else it asks goes through Syre's
                permissions.
              </Show>
            </span>
          </p>
        </Show>
      </Show>
  );
}

/**
 * The action row. A confirm, a permission and an observed prompt: one primary (Enter) and
 * the option that says no (N) beside it. A choice: one button per option with the label as
 * the agent wrote it (1–9), the recommended one primary. A multi: one checkbox per item
 * (1–9 tick and untick), and Send (Enter) for the ones ticked. An open question: "You
 * decide". "Discuss in a side chat" is always on the row.
 */
export function QuestionActions(props: QuestionActionsProps) {
  const q = () => props.card.question();
  const layout = () => props.card.layout();
  const disabled = () => !props.card.canAct() || props.card.busy();
  const chosen = (o: QuestionOption) => !props.card.pending() && q().answer?.option_id === o.id;
  const proposed = (o: QuestionOption): boolean => {
    const d = q().delegation;
    if (!props.card.hasProposal() || !d) return false;
    if (d.option_id) return d.option_id === o.id;
    return !!d.label && d.label.toLowerCase() === o.label.toLowerCase();
  };
  /** A held Enter repeats: it must not answer each next decision as the dialog advances. */
  const onKeyDown = (ev: KeyboardEvent) => {
    if (ev.repeat && (ev.key === 'Enter' || ev.key === ' ')) ev.preventDefault();
  };
  // "You decide" is the fallback of an open question, where the typed answer leads.
  const primaryIsQuiet = () => layout().kind === 'open' || layout().kind === 'prompt';

  return (
    <>
      <Show when={layout().list}>
        <div class="sy-q-options" role="group" aria-label={`Answer: ${q().prompt}`}>
          <For each={layout().others}>
            {(o, i) => (
              <button
                type="button"
                class={[
                  'sy-btn sy-q-btn sy-q-option',
                  { 'sy-btn-primary': !!o.recommended, 'sy-btn-soft': !o.recommended },
                  { 'ring-2 ring-[var(--sy-blue)]': chosen(o) },
                ]}
                disabled={disabled()}
                data-option={o.id}
                data-proposed={proposed(o) ? 'true' : undefined}
                data-testid={`question-option-${o.id}`}
                aria-keyshortcuts={props.keys && i() < 9 ? String(i() + 1) : undefined}
                onKeyDown={onKeyDown}
                onClick={() => props.card.choose(o)}
              >
                <span class="sy-q-option-text">
                  {o.label}
                  <Show when={o.consequence}>
                    {(consequence) => <span class="sy-q-option-sub">{consequence()}</span>}
                  </Show>
                  <Show when={o.recommended}>
                    <span class="sy-q-option-sub" data-testid="question-option-recommended">
                      Recommended by {q().orchestrator ? 'the orchestrator' : agentName(q())}
                      <Show when={q().rationale}>{(why) => <>: {why()}</>}</Show>
                    </span>
                  </Show>
                  <Show when={proposed(o)}>
                    <span class="sy-q-option-sub" data-testid="question-option-proposed-badge">
                      {q().delegation?.source === 'recommendation' ? 'Proposed' : "The orchestrator's choice"}
                    </span>
                  </Show>
                </span>
                <KeyHint show={props.keys && i() < 9}>{String(i() + 1)}</KeyHint>
              </button>
            )}
          </For>
        </div>
      </Show>

      <Show when={layout().checks}>
        <div class="sy-q-checks" role="group" aria-label={`Pick any: ${q().prompt}`} data-testid="question-checks">
          <For each={layout().others}>
            {(o, i) => (
              <label class="sy-q-check" data-option={o.id} data-disabled={disabled() ? '' : undefined}>
                <input
                  type="checkbox"
                  class="sy-q-check-box"
                  data-testid={`question-check-${o.id}`}
                  checked={props.card.picked().has(o.id)}
                  disabled={disabled()}
                  aria-keyshortcuts={props.keys && i() < 9 ? String(i() + 1) : undefined}
                  onChange={() => props.card.toggle(o)}
                />
                <span class="sy-q-option-text">
                  {o.label}
                  <Show when={o.consequence}>
                    {(consequence) => <span class="sy-q-option-sub">{consequence()}</span>}
                  </Show>
                  <Show when={o.recommended}>
                    <span class="sy-q-option-sub" data-testid="question-option-recommended">
                      Recommended by {q().orchestrator ? 'the orchestrator' : agentName(q())}
                    </span>
                  </Show>
                </span>
                <KeyHint show={props.keys && i() < 9}>{String(i() + 1)}</KeyHint>
              </label>
            )}
          </For>
        </div>
      </Show>

      <div class="sy-q-row" data-testid="question-action-row">
        <Show when={layout().checks}>
          <button
            type="button"
            class="sy-btn sy-btn-primary sy-q-btn"
            disabled={!props.card.canSendPicked()}
            data-primary=""
            data-testid="question-send-picked"
            aria-keyshortcuts={props.keys ? 'Enter' : undefined}
            onKeyDown={onKeyDown}
            onClick={() => props.card.sendPicked()}
          >
            {props.card.adopting() ? 'Adopt and send' : 'Send'}
            <Show when={props.card.picked().size > 0}>
              <span class="sy-q-count" data-testid="question-picked-count">
                {props.card.picked().size} of {layout().others.length}
              </span>
            </Show>
            <KeyHint show={props.keys}>⏎</KeyHint>
          </button>
        </Show>
        <Show when={!layout().list && !layout().checks}>
          <Show when={layout().primary}>
            {(o) => (
              <button
                type="button"
                class={[
                  'sy-btn sy-q-btn',
                  { 'sy-btn-primary': !primaryIsQuiet(), 'sy-btn-soft': primaryIsQuiet() },
                  { 'ring-2 ring-[var(--sy-blue)]': chosen(o()) },
                ]}
                disabled={disabled()}
                data-option={o().id}
                data-primary=""
                data-testid={`question-option-${o().id}`}
                aria-keyshortcuts={props.keys ? 'Enter' : undefined}
                onKeyDown={onKeyDown}
                onClick={() => props.card.choose(o())}
              >
                {primaryLabel(q(), layout())}
                <KeyHint show={props.keys}>⏎</KeyHint>
              </button>
            )}
          </Show>
          <For each={layout().others}>
            {(o) => (
              <button
                type="button"
                class={['sy-btn sy-btn-soft sy-q-btn', { 'ring-2 ring-[var(--sy-blue)]': chosen(o) }]}
                disabled={disabled()}
                data-option={o.id}
                data-testid={`question-option-${o.id}`}
                onKeyDown={onKeyDown}
                onClick={() => props.card.choose(o)}
              >
                {o.label}
              </button>
            )}
          </For>
          <Show when={layout().negative}>
            {(o) => (
              <button
                type="button"
                class={['sy-btn sy-btn-soft sy-q-btn', { 'ring-2 ring-[var(--sy-blue)]': chosen(o()) }]}
                disabled={disabled()}
                data-option={o().id}
                data-testid={`question-option-${o().id}`}
                aria-keyshortcuts={props.keys ? 'N' : undefined}
                onKeyDown={onKeyDown}
                onClick={() => props.card.choose(o())}
              >
                {o().label}
                <KeyHint show={props.keys}>N</KeyHint>
              </button>
            )}
          </Show>
        </Show>
        {/* In a chat the side chat is an icon beside the typed answer, or here when the
            question takes none. */}
        <Show when={!props.compactDiscuss || !props.card.takesText()}>
          <DiscussButton card={props.card} keys={props.keys} compact={props.compactDiscuss} />
        </Show>
      </div>

      <Show when={props.card.conflict()}>
        {(conflict) => (
          <div
            class="sy-q-note flex-col"
            data-tone="amber"
            data-testid="question-adopt-conflict"
            role="alert"
          >
            <Show
              when={conflict().adopt.state === 'cannot_stop'}
              fallback={
                <>
                  <p class="m-0">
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
                    . Stopping it closes that CLI process so Syre can resume the session and deliver
                    your reply.
                  </p>
                  <div class="flex flex-wrap items-center justify-end gap-1.5 w-full">
                    <button type="button" class="sy-btn sy-btn-sm" onClick={() => props.card.clearConflict()}>
                      Cancel
                    </button>
                    <button
                      type="button"
                      class="sy-btn sy-btn-sm sy-btn-danger"
                      data-testid="question-adopt-force"
                      disabled={
                        (!props.card.text().trim() && !conflict().optionId && !conflict().optionIds?.length) ||
                        props.card.busy()
                      }
                      onClick={() => props.card.forceAdopt()}
                    >
                      Stop CLI &amp; reply
                    </button>
                  </div>
                </>
              }
            >
              <p class="m-0">
                {conflict().adopt.reason ||
                  conflict().error ||
                  'Close this session in its app or terminal first, then answer again.'}
              </p>
              <div class="flex justify-end w-full">
                <button type="button" class="sy-btn sy-btn-sm" onClick={() => props.card.clearConflict()}>
                  OK
                </button>
              </div>
            </Show>
          </div>
        )}
      </Show>
    </>
  );
}
