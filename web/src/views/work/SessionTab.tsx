import { useInRouter, useNavigate } from '@solidjs/router';
import { Loading, Match, Show, Switch, createEffect, createMemo, createSignal, lazy, onSettled } from 'solid-js';
import { useApp } from '../../core/app-context';
import { sidUrl } from '../../core/routing/sid-links';
import { type WorkItem, isManagedChatItem } from '../../core/state/work-logic';
import { SessionChat, type SessionChatHandle } from '../../features/chat/SessionChat';
import { MachineSwitchPill } from '../../features/chat/switch/MachineSwitchPill';
import { TimestampsToggle } from '../../features/chat/transcript/TimestampsToggle';
import { AdoptButton } from '../../features/control/AdoptButton';
import { EndSessionButton } from '../../features/control/EndSessionButton';
import { KeepToggle } from '../../features/control/KeepToggle';
import { ReleaseButton } from '../../features/control/ReleaseButton';
import { SessionControls } from '../../features/control/SessionControls';
import { displayId } from '../../shared/DisplayId';
import { Icon } from '../../shared/Icon';
import { SessionTokenMeter } from '../../shared/SessionTokenMeter';
import { tokensFromChat } from '../../shared/token-format';
import { Tooltip } from '../../shared/Tooltip';
import { ControlLabel } from '../ControlLabel';
import { ItemSpinner } from '../ItemSpinner';
import { usePhoneSignal } from '../media';
import { ObservedTranscript } from './ObservedTranscript';
import { PlacementWhy } from './PlacementWhy';

const XtermPane = lazy(() => import('../../features/terminal/XtermPane'));

export interface SessionTabHandle {
  focusPromptIfPinned: () => boolean;
}

export interface SessionTabProps {
  item: WorkItem;
  onRequestRename?: () => void;
  handleRef?: (handle: SessionTabHandle) => void;
  class?: string;
}

/**
 * An agent session as a Work tab: the GOAL / NOW strip with its controls, and the
 * session itself (the live terminal for agent CLIs and shells, the transcript and a reply
 * box for agent chats).
 */
export function SessionTab(props: SessionTabProps) {
  const app = useApp();
  const navigate = useInRouter() ? useNavigate() : null;
  const phone = usePhoneSignal();

  let sessionChatHandle: SessionChatHandle | null = null;

  const [copiedLink, setCopiedLink] = createSignal(false);

  const hasControl = createMemo(() => app.takeControl.has(props.item.id));
  const tokenTotals = createMemo(() => {
    const it = props.item;
    if (it.observed) return app.observed.views()[it.id]?.tokens ?? null;
    return tokensFromChat(it.chat);
  });
  const managedChat = createMemo(() => isManagedChatItem(props.item));
  const readOnly = createMemo(() => managedChat() && !hasControl());
  const readOnlyNote = createMemo(() => {
    switch (props.item.origin) {
      case 'autopilot':
        return 'Managed by Autopilot · Read-only';
      case 'review':
        return 'Cross-review · Read-only';
      default:
        return 'Managed by Orchestrator · Read-only';
    }
  });
  const workerOnline = createMemo(() => {
    const id = props.item.workerId;
    return !!id && app.fleet.workersById()[id]?.status === 'online';
  });
  const pinned = createMemo(() => app.observe.isPinned(props.item.id));

  // If an armed "Adopt when idle" finishes while this observed tab is open, switch to
  // the newly adopted Syre chat automatically.
  createEffect(
    () => app.handoff.lastAdopted(),
    (done) => {
      const it = props.item;
      if (done && done.state === 'adopted' && done.task_id === it.id) {
        const target = done.chat_sid || done.chat_id;
        if (target) {
          const url = `/work/${encodeURIComponent(target)}`;
          if (navigate) navigate(url);
          else app.ui.openInWork(target);
        }
      }
    },
  );

  onSettled(() => {
    props.handleRef?.({
      focusPromptIfPinned: () => sessionChatHandle?.focusPromptIfPinned() ?? false,
    });
  });

  const copyLink = async (sid: string) => {
    try {
      await navigator.clipboard.writeText(sidUrl(sid));
      setCopiedLink(true);
      setTimeout(() => setCopiedLink(false), 1600);
    } catch {
      // ignore
    }
  };

  const renderActions = () => (
    <>
      <Show
        when={!props.item.observed}
        fallback={
          <Show when={props.item.sessionKind !== 'terminal'}>
            <AdoptButton
              taskId={props.item.id}
              agent={props.item.agent}
              status={props.item.status}
            />
          </Show>
        }
      >
        <SessionControls
          kind={props.item.kind}
          sessionId={props.item.id}
          status={props.item.status}
          showHold={props.item.live}
        />
      </Show>
      <Show
        when={
          props.item.kind === 'chat' &&
          (props.item.status === 'working' ||
            props.item.status === 'starting' ||
            props.item.status === 'awaiting_decision')
        }
      >
        <button
          type="button"
          class="sy-btn sy-btn-sm sy-btn-danger"
          data-testid="session-stop-turn"
          onClick={() => app.agentChat.cancel(props.item.id)}
          aria-label="Stop the turn"
        >
          <Icon name="stop" size={10} />
          Stop
        </button>
      </Show>
      <Show when={props.item.kind === 'chat'}>
        <EndSessionButton chatId={props.item.id} />
      </Show>
      <Show when={managedChat()}>
        <TimestampsToggle size={13} class="sy-icon-btn-sm" />
      </Show>
      <Show when={props.item.kind === 'chat' && !props.item.observed}>
        <Tooltip text="The chat's changes, from the hub's turn snapshots">
          <button
            type="button"
            class="sy-btn sy-btn-sm"
            data-testid="session-changes"
            onClick={() => app.changes.open({ kind: 'chat', chatId: props.item.id, range: { scope: 'merge_base' }, title: props.item.title })}
          >
            <Icon name="file-edit" size={11} />
            Changes
          </button>
        </Tooltip>
      </Show>
      <Show when={!props.item.observed && (props.item.kind === 'task' ? (props.item.column === 'review' ? props.item.id : undefined) : props.item.chat?.task_id)}>
        {(task) => (
          <button
            type="button"
            class="sy-btn sy-btn-sm"
            data-testid="session-review"
            onClick={() => app.changes.open({ kind: 'review', taskId: task(), title: props.item.title })}
          >
            <Icon name="check-circle" size={11} />
            Review
          </button>
        )}
      </Show>
      <Show when={(props.item.kind === 'task' && props.item.live && !props.item.observed) || managedChat()}>
        <Tooltip
          text={
            hasControl()
              ? props.item.kind === 'chat'
                ? 'Hand this chat back to the Orchestrator'
                : 'Hand the terminal back to the agent'
              : props.item.kind === 'chat'
                ? 'Take control to chat with this agent directly; nothing automatic touches it meanwhile'
                : 'Type into this terminal yourself; nothing automatic touches it meanwhile'
          }
        >
          <button
            type="button"
            class={['sy-btn sy-btn-sm', { 'text-[var(--sy-blue)]': hasControl() }]}
            data-testid="take-control"
            aria-pressed={hasControl() ? 'true' : 'false'}
            onClick={() => app.takeControl.toggle(props.item.id, props.item.kind)}
          >
            <Icon name={hasControl() ? 'unlock' : 'hand'} size={11} />
            {hasControl() ? 'Hand back' : 'Take control'}
          </button>
        </Tooltip>
      </Show>
      <Show when={props.item.kind === 'chat' && props.item.workerId}>
        <Tooltip
          text={
            workerOnline()
              ? `Open a terminal on ${props.item.machine}${props.item.chat?.cwd ? ` in ${props.item.chat.cwd}` : ''}`
              : `${props.item.machine} is offline`
          }
        >
          <button
            type="button"
            class="sy-btn sy-btn-sm"
            data-testid="session-open-terminal"
            disabled={!workerOnline()}
            onClick={() => app.ui.openTerminal(props.item.workerId, props.item.chat?.cwd || '~')}
          >
            <Icon name="shell" size={11} />
            Terminal
          </button>
        </Tooltip>
      </Show>
      <Show when={props.item.kind === 'chat' && props.item.chat?.agent_session_id}>
        <ReleaseButton
          chatId={props.item.id}
          status={props.item.status}
          hasAgentSession={true}
        />
      </Show>
      <Show when={props.item.sid}>
        {(sid) => (
          <Tooltip text={copiedLink() ? 'Copied link' : 'Copy link to this session'}>
            <button
              type="button"
              class="sy-icon-btn sy-icon-btn-sm"
              aria-label={copiedLink() ? 'Link copied' : 'Copy link'}
              data-testid="copy-session-link"
              onClick={() => void copyLink(sid())}
            >
              <Icon name={copiedLink() ? 'check' : 'link'} size={13} />
            </button>
          </Tooltip>
        )}
      </Show>
      <Tooltip text={pinned() ? 'Unpin from Observe' : 'Pin to Observe'}>
        <button
          type="button"
          class="sy-icon-btn sy-icon-btn-sm"
          aria-pressed={pinned() ? 'true' : 'false'}
          aria-label={pinned() ? 'Unpin from Observe' : 'Pin to Observe'}
          data-testid="pin-to-observe"
          onClick={() => app.observe.togglePin(props.item.id)}
        >
          <Icon name="split" size={13} />
        </button>
      </Tooltip>
      <KeepToggle
        kind={props.item.kind}
        id={props.item.id}
        keep={app.work.isKept(props.item.id)}
        compact={true}
      />
      <Show when={props.item.kind === 'task' && !props.item.observed}>
        <PlacementWhy taskId={props.item.id} />
      </Show>
    </>
  );

  return (
    <div class={['flex flex-col min-h-0 h-full', props.class]} data-testid="session-tab">
      <div
        class="flex flex-wrap items-center gap-x-4 gap-y-1.5 px-4 py-2 shrink-0 bg-[var(--sy-bg-chrome)] border-b border-[var(--sy-hairline)] fs-12.5"
        data-testid="session-strip"
      >
        <ItemSpinner item={props.item} size={22} wordless={true} class="shrink-0" />
        <ControlLabel label={props.item.control} />
        <span class="min-w-0 max-w-[40%] truncate">
          <span class="font-mono-ide fs-10.5 text-[var(--sy-text-muted)] mr-1">GOAL</span>
          {props.item.goal}
        </span>
        <Tooltip text={props.item.nowTitle} triggerClass="min-w-0 flex-1">
          <span class="min-w-0 flex-1 truncate" aria-live="polite">
            <span class="font-mono-ide fs-10.5 text-[var(--sy-text-muted)] mr-1">NOW</span>
            {props.item.now}
          </span>
        </Tooltip>
        <Show
          when={props.item.kind === 'chat' && !props.item.observed ? props.item.chat : undefined}
          fallback={
            <span class="hidden xl:inline font-mono-ide fs-11 text-[var(--sy-text-muted)]">
              {displayId(props.item.sid)} · {props.item.machine}
            </span>
          }
        >
          {(c) => (
            <>
              <span class="hidden xl:inline font-mono-ide fs-11 text-[var(--sy-text-muted)]">{displayId(props.item.sid)}</span>
              <MachineSwitchPill chat={c()} status={app.agentChat.statusOf(props.item.id)} machineName={props.item.machine || 'no machine'} />
            </>
          )}
        </Show>
        <SessionTokenMeter class="hidden sm:inline" totals={tokenTotals()} />
        <Show when={props.item.observed}>
          <span class="fs-11.5 text-[var(--sy-text-muted)]" data-testid="session-observed">
            observed: started{' '}
            {props.item.observedClient ? `in ${props.item.observedClient}` : 'outside Syre'}
          </span>
        </Show>
        <Show when={!phone()}>
          <div class="flex flex-wrap items-center gap-1 min-w-0 max-w-full">
            {renderActions()}
          </div>
        </Show>
      </div>

      <div class="flex-1 min-h-0">
        <Switch
          fallback={
            <Loading
              fallback={
                <div
                  class="h-full flex items-center justify-center fs-12 text-[var(--sy-text-muted)]"
                  role="status"
                >
                  Loading terminal…
                </div>
              }
            >
              <XtermPane class="block h-full" taskId={props.item.id} visible={true} bare={true} />
            </Loading>
          }
        >
          <Match when={props.item.kind === 'chat'}>
            <SessionChat
              class="h-full"
              chatId={props.item.id}
              readOnly={readOnly()}
              readOnlyNote={readOnlyNote()}
              canInlineRename={true}
              onTakeControl={() => app.takeControl.set(props.item.id, true, 'chat')}
              onRequestRename={() => props.onRequestRename?.()}
              handleRef={(h) => {
                sessionChatHandle = h;
              }}
            />
          </Match>
          <Match when={props.item.observed && props.item.sessionKind !== 'terminal'}>
            <ObservedTranscript
              class="block h-full"
              taskId={props.item.id}
              agent={props.item.agent}
            />
          </Match>
        </Switch>
      </div>

      <Show when={phone()}>
        <div
          class="flex flex-wrap items-center gap-1 px-2 py-1 shrink-0 bg-[var(--sy-bg-chrome)] border-t border-[var(--sy-hairline)]"
          data-testid="session-actions"
        >
          {renderActions()}
        </div>
      </Show>
    </div>
  );
}

export default SessionTab;
