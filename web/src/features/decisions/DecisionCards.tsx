import { For, Match, Show, Switch, createMemo, createSignal } from 'solid-js';
import type { JSX } from '@solidjs/web';
import { type UserRequest, resourceLabel } from '../../core/models/control.models';
import {
  type DecisionEntry,
  overrideScope,
  vetoDetails,
  vetoEscalated,
} from '../../core/state/decisions.store';
import { useApp } from '../../core/app-context';
import { displayId } from '../../shared/DisplayId';
import { elapsedSince, formatDuration } from '../../shared/duration';
import { Tooltip } from '../../shared/Tooltip';
import '../questions/QuestionCard.css';

interface DecisionShellProps {
  /** The kind chip's text and tone. */
  chip: string;
  tone?: 'attention' | 'alert';
  /** Who and where, after the chip. */
  meta: JSX.Element;
  /** At the right of the first row (the dialog's "2 of 7"). */
  trailing?: JSX.Element;
  title: string;
  testId: string;
  /** `data-*` attributes naming the decision (its sid). */
  attrs?: Record<string, string | number | undefined>;
  /** Under the headline: what it is about. */
  children?: JSX.Element;
  /** The action row and what follows it; nothing once it is dealt with. */
  actions?: JSX.Element;
}

/**
 * The question card's anatomy for a decision that is not a question (a request, an
 * override, a policy change, a veto, shells left running): kind chip and who, the ask as a
 * headline, what it is about, then the actions.
 */
export function DecisionShell(props: DecisionShellProps) {
  return (
    <article class="sy-q" data-layout="detail" data-testid={props.testId} {...props.attrs}>
      <div class="sy-q-scroll">
        <header class="sy-q-meta">
          <span class="sy-q-chip" data-kind={props.tone ?? 'attention'}>
            {props.chip}
          </span>
          <span class="sy-q-meta-text">{props.meta}</span>
          {props.trailing}
        </header>
        <h2 class="sy-q-ask">{props.title}</h2>
        {props.children}
      </div>
      <Show when={props.actions}>
        <div class="sy-q-act">{props.actions}</div>
      </Show>
    </article>
  );
}

interface DecisionCardProps {
  entry: DecisionEntry;
  trailing?: JSX.Element;
  /** The decision was dealt with here: the dialog moves on. */
  onDone: (delay?: number) => void;
}

/** What an agent asks the user to do by hand: Mark done, or Decline. */
export function RequestCard(props: DecisionCardProps) {
  const app = useApp();
  const [resolved, setResolved] = createSignal<'done' | 'declined' | ''>('');
  const r = () => props.entry.request as UserRequest;
  const machine = createMemo(() => r().machine_name || app.fleet.workersById()[r().worker_id]?.name || '');
  const impact = createMemo(() => {
    const target = r().orchestrator
      ? 'Blocking the orchestrator'
      : r().chat_title
        ? `Blocking ${r().chat_title}`
        : machine()
          ? `Blocking an agent on ${machine()}`
          : 'Blocking an agent';
    return [target, resourceLabel(r().resource)].filter(Boolean).join(' · ');
  });
  const resolve = async (status: 'done' | 'declined') => {
    if (await app.control.resolveRequest(r(), status)) {
      setResolved(status);
      props.onDone();
    }
  };

  return (
    <DecisionShell
      chip="Request"
      testId="decision-request"
      attrs={{ 'data-request': props.entry.sid, 'data-impact': props.entry.impact }}
      trailing={props.trailing}
      title={r().description}
      meta={
        <>
          {r().orchestrator ? 'Orchestrator' : 'Agent'}
          <Show when={r().chat_title}>
            {(title) => (
              <>
                {' · '}
                <Tooltip text={r().chat_sid ? displayId(r().chat_sid ?? '') : null}>
                  <b>{title()}</b>
                </Tooltip>
              </>
            )}
          </Show>
          <Show when={machine()}>{(m) => <> · on {m()}</>}</Show>
          <> · {displayId(props.entry.sid)}</>
          <Show when={props.entry.pending}>
            <span data-testid="request-blocked"> · waiting {elapsedSince(r().created_at, app.decisions.now())}</span>
          </Show>
        </>
      }
      actions={
        <Show
          when={props.entry.pending}
          fallback={
            <p class="sy-q-receipt m-0" role="status" data-testid="request-resolved">
              {resolved() === 'declined' ? 'Declined' : 'Done'}: the agent was told.
            </p>
          }
        >
          <div class="sy-q-row">
            <button
              type="button"
              class="sy-btn sy-btn-primary sy-q-btn"
              data-testid={`request-done-${props.entry.sid}`}
              disabled={app.control.busy.has(r().id)}
              onClick={() => void resolve('done')}
            >
              Mark done
            </button>
            <button
              type="button"
              class="sy-btn sy-btn-soft sy-q-btn"
              data-testid={`request-decline-${props.entry.sid}`}
              disabled={app.control.busy.has(r().id)}
              onClick={() => void resolve('declined')}
            >
              Decline
            </button>
          </div>
        </Show>
      }
    >
      <p class="m-0 fs-13 text-[var(--sy-text-secondary)]" data-testid="request-impact">
        {impact()}
      </p>
      <p class="m-0 fs-12.5 text-[var(--sy-text-muted)]">
        Mark it done once you&apos;ve done it and the agent carries on; decline and it is told you won&apos;t.
      </p>
    </DecisionShell>
  );
}

/** A policy change the orchestrator wants to make: Approve, or Deny. */
export function PolicyCard(props: DecisionCardProps) {
  const app = useApp();
  const [decided, setDecided] = createSignal<'approve' | 'deny' | ''>('');
  const p = () => props.entry.policy!;
  const decide = async (decision: 'approve' | 'deny') => {
    const res = await app.control.decideProposal(p(), decision);
    if (!res) return;
    if (res !== true) app.fleet.applyDirective(res);
    setDecided(decision);
    props.onDone();
  };

  return (
    <DecisionShell
      chip="Policy"
      testId="decision-policy"
      attrs={{ 'data-policy': props.entry.sid }}
      trailing={props.trailing}
      title={p().summary || props.entry.title}
      meta={<>Orchestrator · wants to change policy · {displayId(props.entry.sid)}</>}
      actions={
        <Show
          when={props.entry.pending}
          fallback={
            <p class="sy-q-receipt m-0" role="status" data-testid="policy-decided">
              {decided() === 'deny' ? 'Denied' : 'Approved'}: the change{' '}
              {decided() === 'deny' ? 'was not applied' : 'is in effect'}.
            </p>
          }
        >
          <div class="sy-q-row">
            <button
              type="button"
              class="sy-btn sy-btn-primary sy-q-btn"
              data-testid="policy-approve"
              disabled={app.control.busy.has(p().id)}
              onClick={() => void decide('approve')}
            >
              Approve
            </button>
            <button
              type="button"
              class="sy-btn sy-btn-soft sy-q-btn"
              data-testid="policy-deny"
              disabled={app.control.busy.has(p().id)}
              onClick={() => void decide('deny')}
            >
              Deny
            </button>
          </div>
        </Show>
      }
    >
      <Show when={p().reason}>
        {(reason) => (
          <p class="m-0 fs-13 text-[var(--sy-text-secondary)]" data-testid="policy-reason">
            {reason()}
          </p>
        )}
      </Show>
      <p class="m-0 fs-12.5 text-[var(--sy-text-muted)]">
        Approving applies it, attributed to you via Orchestrator. You can undo it from Actions.
      </p>
    </DecisionShell>
  );
}

/** An override (break-glass) the orchestrator asks for: its scope, duration and reason. */
export function OverrideCard(props: DecisionCardProps) {
  const app = useApp();
  const [decided, setDecided] = createSignal<'approve' | 'deny' | ''>('');
  const [note, setNote] = createSignal('');
  const o = () => props.entry.override!;
  const scope = createMemo(() => {
    const machine = o().worker_id ? app.fleet.workersById()[o().worker_id!]?.name : undefined;
    const hold = app.control.holds().find((h) => h.id === o().hold_id);
    const session = props.entry.sessionId ? app.work.byId()[props.entry.sessionId] : undefined;
    return overrideScope(o(), machine, hold, session ? `${displayId(session.sid)} (${session.title})` : undefined);
  });
  const decide = async (decision: 'approve' | 'deny') => {
    if (await app.decisions.decideOverride(o(), decision, note())) {
      setDecided(decision);
      props.onDone();
    }
  };

  return (
    <DecisionShell
      chip="Override"
      testId="decision-override"
      attrs={{ 'data-override': props.entry.sid }}
      trailing={props.trailing}
      title={props.entry.title}
      meta={<>Orchestrator · asks for an override · {displayId(props.entry.sid)}</>}
      actions={
        <Show
          when={props.entry.pending}
          fallback={
            <p class="sy-q-receipt m-0" role="status" data-testid="override-decided">
              {decided() === 'deny' ? 'Denied' : 'Approved'}: the orchestrator was told.
            </p>
          }
        >
          <div class="sy-q-row">
            <button
              type="button"
              class="sy-btn sy-btn-primary sy-q-btn"
              data-testid="override-approve"
              disabled={app.control.busy.has(o().id)}
              onClick={() => void decide('approve')}
            >
              Approve for {formatDuration(o().duration_seconds * 1000)}
            </button>
            <button
              type="button"
              class="sy-btn sy-btn-soft sy-q-btn"
              data-testid="override-deny"
              disabled={app.control.busy.has(o().id)}
              onClick={() => void decide('deny')}
            >
              Deny
            </button>
          </div>
          <input
            type="text"
            class="sy-field sy-q-field"
            placeholder="Note for the orchestrator (optional)"
            aria-label="Note for the orchestrator (optional)"
            data-testid="override-note"
            value={note()}
            onInput={(ev) => setNote(ev.currentTarget.value)}
          />
          <p class="m-0 fs-12 text-[var(--sy-text-muted)]">
            Syre enforces an approved override until it expires, counts whether it was used, and tells the
            orchestrator your decision either way.
          </p>
        </Show>
      }
    >
      <dl class="sy-dec-facts m-0 fs-13">
        <dt>Scope</dt>
        <dd data-testid="override-scope">{scope()}</dd>
        <dt>Duration</dt>
        <dd data-testid="override-duration">
          {formatDuration(o().duration_seconds * 1000)} from when you approve, then it expires by itself
        </dd>
        <dt>Reason</dt>
        <dd data-testid="override-reason">{o().reason}</dd>
        <dt>If you approve</dt>
        <dd data-testid="override-consequences">{o().consequences}</dd>
      </dl>
    </DecisionShell>
  );
}

function clock(iso: string | undefined): string {
  return iso ? new Date(iso).toLocaleTimeString([], { hour: '2-digit', minute: '2-digit' }) : '';
}

/** A veto the agent has not acknowledged yet: where it stands, Dismiss once it is late. */
export function VetoCard(props: DecisionCardProps & { onOpenSession: () => void }) {
  const app = useApp();
  const [dismissed, setDismissed] = createSignal(false);
  const v = () => props.entry.veto!;
  const late = createMemo(() => vetoEscalated(v(), app.decisions.now()));
  const details = createMemo(() => vetoDetails(v()));
  const hasSession = () => !!props.entry.sessionId && !!app.work.byId()[props.entry.sessionId];
  const dismiss = async () => {
    if (await app.decisions.dismissVeto(v())) {
      setDismissed(true);
      props.onDone(400);
    }
  };

  return (
    <DecisionShell
      chip="Veto"
      tone="alert"
      testId="decision-veto"
      attrs={{ 'data-veto': v().sid, 'data-veto-status': late() ? 'escalated' : v().status }}
      trailing={props.trailing}
      title={props.entry.title}
      meta={
        <>
          {details().reason}
          <Show when={late() && props.entry.pending}>
            <span class="text-[var(--sy-red)]" data-testid="veto-escalated">
              {' · '}Not acknowledged
            </span>
          </Show>
        </>
      }
      actions={
        <Show when={props.entry.pending && (late() || hasSession())}>
          <div class="sy-q-row">
            <Show when={late()}>
              <button
                type="button"
                class="sy-btn sy-btn-primary sy-q-btn"
                data-testid="veto-dismiss"
                disabled={app.control.busy.has(v().id)}
                onClick={() => void dismiss()}
              >
                Dismiss
              </button>
            </Show>
            <Show when={hasSession()}>
              <button type="button" class="sy-btn sy-btn-soft sy-q-btn" onClick={() => props.onOpenSession()}>
                Open the session
              </button>
            </Show>
          </div>
        </Show>
      }
    >
      <Show when={details().note}>
        <p class="m-0 fs-13 text-[var(--sy-text-secondary)]">“{details().note}”</p>
      </Show>
      <ol class="m-0 p-0 list-none space-y-1.5 fs-13" data-testid="veto-steps">
        <li>
          <span class="text-[var(--sy-green)]" aria-hidden="true">
            ✓
          </span>{' '}
          Sent and enforced: its processes were stopped and it is on hold
        </li>
        <Show
          when={v().delivered_at}
          fallback={
            <li>
              <span class="text-[var(--sy-text-muted)]" aria-hidden="true">
                ○
              </span>{' '}
              Waiting to tell the orchestrator (or the vetoed chat) on its next turn
            </li>
          }
        >
          {(deliveredAt) => (
            <li>
              <span class="text-[var(--sy-green)]" aria-hidden="true">
                ✓
              </span>{' '}
              Told to {v().delivered_to || 'the agent'} at {clock(deliveredAt())}
            </li>
          )}
        </Show>
        <Switch
          fallback={
            <li data-testid="veto-waiting">
              <span class="text-[var(--sy-text-muted)]" aria-hidden="true">
                ○
              </span>{' '}
              Waiting for the agent to acknowledge it on its next turn; this resolves by itself (escalates at{' '}
              {clock(v().ack_deadline)})
            </li>
          }
        >
          <Match when={!props.entry.pending}>
            <li data-testid="veto-resolved">
              <span class="text-[var(--sy-green)]" aria-hidden="true">
                ✓
              </span>{' '}
              {dismissed() ? 'Dismissed by you' : 'Acknowledged by the agent on its next turn'}
            </li>
          </Match>
          <Match when={late()}>
            <li>
              <span class="text-[var(--sy-danger-fg)]" aria-hidden="true">
                !
              </span>{' '}
              Not acknowledged by {clock(v().ack_deadline)}: the agent has not finished a turn with the veto
              yet. Check the session, or dismiss this once you are sure it got the message.
            </li>
          </Match>
        </Switch>
      </ol>
    </DecisionShell>
  );
}

/** Shells a session left running: Kill all, ask the agent to clean up, or keep them. */
export function ShellsCard(props: DecisionCardProps) {
  const app = useApp();
  const r = () => props.entry.shells!;
  const remedy = async (action: 'kill' | 'ask' | 'keep') => {
    if (await app.control.remedyShells(r(), action)) props.onDone();
  };

  return (
    <DecisionShell
      chip="Shells"
      testId="decision-shells"
      attrs={{ 'data-shells': props.entry.sid }}
      trailing={props.trailing}
      title={props.entry.title}
      meta={<>Shells left running · {props.entry.meta}</>}
      actions={
        <Show
          when={props.entry.pending}
          fallback={
            <p class="sy-q-receipt m-0" role="status">
              Done.
            </p>
          }
        >
          <div class="sy-q-row">
            <button
              type="button"
              class="sy-btn sy-btn-primary sy-q-btn"
              data-testid="shells-kill"
              disabled={app.control.busy.has(r().id)}
              onClick={() => void remedy('kill')}
            >
              Kill all
            </button>
            <Show when={r().can_ask}>
              <button
                type="button"
                class="sy-btn sy-btn-soft sy-q-btn"
                data-testid="shells-ask"
                disabled={app.control.busy.has(r().id)}
                onClick={() => void remedy('ask')}
              >
                Ask agent to clean up
              </button>
            </Show>
            <Tooltip text="Hides this for a day">
              <button
                type="button"
                class="sy-btn sy-btn-soft sy-q-btn"
                data-testid="shells-keep"
                disabled={app.control.busy.has(r().id)}
                onClick={() => void remedy('keep')}
              >
                Keep running
              </button>
            </Tooltip>
          </div>
          <p class="m-0 fs-12 text-[var(--sy-text-muted)]">
            Change what Syre does about shells left running in Settings → Shells left running.
          </p>
        </Show>
      }
    >
      <Show when={r().shell_list?.length}>
        <ul class="m-0 p-0 list-none space-y-1 fs-12" data-testid="shells-list">
          <For each={r().shell_list ?? []} keyed={(s) => s.id}>
            {(s) => (
              <li class="flex items-baseline gap-2 min-w-0">
                <Tooltip text={s().command ?? s().title ?? ''}>
                  <code class="font-mono-ide fs-11.5 text-[var(--sy-text)] truncate">
                    {s().command || s().title}
                  </code>
                </Tooltip>
                <Show when={s().pid}>
                  <span class="shrink-0 text-[var(--sy-text-muted)]">pid {s().pid}</span>
                </Show>
              </li>
            )}
          </For>
        </ul>
      </Show>
    </DecisionShell>
  );
}
