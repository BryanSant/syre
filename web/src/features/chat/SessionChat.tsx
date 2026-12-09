import {
  Match,
  Show,
  Switch,
  createEffect,
  createMemo,
  createSignal,
  createUniqueId,
  onSettled,
  untrack,
} from 'solid-js';
import { useApp } from '../../core/app-context';
import type { AgentAccount } from '../../core/models/agent-chat.models';
import { alternativeAccounts } from '../../core/models/agent-usage';
import type { ChatSession } from '../../core/models/syre.models';
import { chatAlive } from '../../core/state/activity-logic';
import { isOrchestratorChat } from '../../core/state/orchestrator.store';
import { Icon } from '../../shared/Icon';
import { BackgroundJobs } from './background-jobs/BackgroundJobs';
import { SubagentTabStrip, subagentTabId } from './background-jobs/SubagentTabStrip';
import { createSubagentTabs } from './background-jobs/subagent-tabs';
import { SubagentTranscript } from './background-jobs/SubagentTranscript';
import {
  ChatComposer,
  type ChatComposerHandle,
  type ComposerSubmit,
} from './composer/ChatComposer';
import {
  type ComposerSelection,
  emptySelection,
  findModel,
  normalizeSelection,
  sameSelection,
} from './composer/composer-logic';
import {
  type SlashCommandInvocation,
  buildChatSlashCommands,
  formatSlashHelp,
  matchOptionByQuery,
} from './composer/slash-commands';
import { ReleasedBanner } from './ReleasedBanner';
import { reloginRequest } from './relogin.service';
import { activityTranscriptSubtitle } from './StatusPill';
import { ChatTranscript, type ChatTranscriptHandle } from './transcript/ChatTranscript';
import { SessionLinks } from './transcript/SessionLinks';
import type { ElicitationAnswer } from './transcript/ElicitationCard';
import './SessionChat.css';

export interface SessionChatHandle {
  focus: () => void;
  focusPromptIfPinned: () => boolean;
}

export interface SessionChatProps {
  chatId: string;
  /** Tight padding and compact 1-line reply box for wall tiles. */
  compact?: boolean;
  /** Managed sessions open read-only (composer hidden) until the user takes control. */
  readOnly?: boolean;
  /** Subtle label shown in the read-only footer bar. */
  readOnlyNote?: string;
  /** Emitted when the user clicks Take control in the read-only footer bar. */
  onTakeControl?: () => void;
  /** When hosted in a tab that supports in-place renaming, bare `/rename` triggers it. */
  canInlineRename?: boolean;
  /** Emitted when the user invokes `/rename` with no argument in a tab supporting inline rename. */
  onRequestRename?: () => void;
  handleRef?: (handle: SessionChatHandle) => void;
  class?: string;
}

/**
 * One agent chat outside the main chat view (a Command tab, a Wall tile): its live
 * transcript, background jobs dock, released banner, and composer. Watches the chat's
 * events via `app.socket.watchChat(chatId)` only while on screen.
 */
export function SessionChat(props: SessionChatProps) {
  const app = useApp();
  const inputId = `sy-session-reply-${createUniqueId()}`;

  let boxEl: HTMLTextAreaElement | undefined;
  let composerHandle: ChatComposerHandle | null = null;
  let transcriptHandle: ChatTranscriptHandle | null = null;

  const [draft, setDraft] = createSignal('');
  const [selection, setSelection] = createSignal<ComposerSelection>(emptySelection());
  const [animateComposer, setAnimateComposer] = createSignal(false);
  const [queuedClearChatId, setQueuedClearChatId] = createSignal<string | null>(null);

  let prevChatId: string | null = null;
  let prevReadOnly = false;

  const compact = () => !!props.compact;
  const readOnly = () => !!props.readOnly;
  const readOnlyNote = () => props.readOnlyNote ?? 'Managed by Orchestrator · Read-only';

  const session = createMemo(
    () => app.orchestrator.sessions().find((s) => s.id === props.chatId) ?? null,
  );
  const transcript = createMemo(() => app.agentChat.transcript(props.chatId));
  const activity = createMemo(() => app.activity.forChat(props.chatId));

  const focusedJobId = createMemo(() => app.ui.focusedSubagent()[props.chatId] ?? null);
  const focusSubagent = (jobId: string | null) => {
    app.ui.focusSubagent(props.chatId, jobId);
  };
  const subTabs = createSubagentTabs({
    parentId: () => props.chatId,
    nodes: () => activity()?.nodes,
    focusedId: focusedJobId,
    focus: focusSubagent,
  });
  const subPanelId = `sy-subpanel-${createUniqueId()}`;

  const canRename = createMemo(() => !!session() && !isOrchestratorChat(session()));
  const slashCommands = createMemo(() =>
    buildChatSlashCommands({
      hasActiveChat: !!session(),
      canNewChat: true,
      canRename: canRename(),
      canSwitchControls: true,
    }),
  );

  const displaySubtitle = createMemo(() =>
    activityTranscriptSubtitle(activity(), transcript().subtitle),
  );
  const busy = createMemo(() => ['working', 'starting'].includes(transcript().status));
  const turnRunning = createMemo(() => {
    const st = transcript().status;
    return st === 'working' || st === 'starting' || st === 'awaiting_decision';
  });
  const released = createMemo(
    () => transcript().status === 'released' || session()?.status === 'released',
  );
  const blocked = createMemo(() => transcript().status === 'suspended' || released());
  const dormant = createMemo(() => {
    const s = session();
    if (!s || blocked() || busy() || transcript().status === 'awaiting_decision') return false;
    if (s.status === 'ready') return false;
    if (transcript().items.length === 0 && !s.agent_session_id) return false;
    return !chatAlive(s, app.fleet.workers());
  });
  const placeholder = createMemo(() =>
    blocked() ? 'Suspended: resume it to reply' : `Reply to ${session()?.agent || 'this agent'}…`,
  );
  const error = createMemo(() => app.agentChat.error());
  const composerAccounts = createMemo(() => app.agentAccounts.accountsFor(selection().workerId));
  const account = createMemo<AgentAccount | null>(() => {
    const s = session();
    return s?.account_id ? (app.agentAccounts.find(s.account_id) ?? null) : null;
  });
  const alternatives = createMemo(() => {
    const s = session();
    const a = account();
    return s?.worker_id && a
      ? alternativeAccounts(a, app.agentAccounts.accountsFor(s.worker_id))
      : [];
  });

  const focus = () => {
    if (compact()) {
      const el = boxEl;
      if (!el) return;
      el.focus();
      const end = el.value.length;
      el.setSelectionRange?.(end, end);
    } else {
      composerHandle?.focus();
    }
  };

  const focusPromptIfPinned = (): boolean => {
    if (readOnly() || released() || blocked()) return false;
    if (transcriptHandle && (!transcriptHandle.stuck() || transcriptHandle.findOpen())) {
      return false;
    }
    if (compact()) {
      const el = boxEl;
      if (!el) return false;
      el.focus();
      const end = el.value.length;
      el.setSelectionRange?.(end, end);
      return true;
    }
    if (!composerHandle) return false;
    composerHandle.focus();
    return true;
  };

  /**
   * /clear: detaches this chat (it leaves the Work Queue, and its next message revives
   * it) and puts a new one with the same settings in its tab, made on the hub now so its
   * italic "New session" row shows at once. If the hub refuses, a new-session draft
   * takes its place.
   */
  const executeClear = async (s: ChatSession) => {
    app.agentChat.close(s.id);
    composerHandle?.clear();
    composerHandle?.showNotice('');
    try {
      const created = await app.agentChat.create(
        {
          title: '',
          title_source: 'default',
          worker_id: s.worker_id || undefined,
          agent: s.agent || undefined,
          account_id: s.account_id || undefined,
          model: s.model || undefined,
          effort: s.effort || undefined,
          approval_mode: s.approval_mode || undefined,
          cwd: s.cwd || undefined,
          project_id: s.project_id || undefined,
          fleet_tools: !!s.fleet_tools,
        },
        { select: false },
      );
      app.workTabs.replace(s.id, created.id);
      app.ui.openInWork(created.sid || created.id);
    } catch (err) {
      app.agentChat.error.set(
        err instanceof Error
          ? `Could not start a new session: ${err.message}`
          : 'Could not start a new session',
      );
      app.ui.newSession('chat', null, {
        workerId: s.worker_id || undefined,
        paths: s.cwd ? [s.cwd] : [],
      });
    }
  };

  onSettled(() => {
    props.handleRef?.({ focus, focusPromptIfPinned });
  });

  // Follow the chat's live events while shown; load what we missed first. The memo holds
  // the id still while the session row is replaced (every fleet update, every Up Next
  // poll): an effect reruns its apply whenever its compute does, equal value or not, and
  // this one would reopen the chat and rewatch it each time.
  const chatId = createMemo(() => props.chatId);
  createEffect(
    chatId,
    (id) => {
      const switched = prevChatId !== null && prevChatId !== id;
      prevChatId = id;
      if (switched) setDraft('');
      if (!id) return;
      const stop = app.socket.watchChat(id);
      void app.agentChat.open(id);
      return () => stop();
    },
  );

  // Mirror the session's live account/model/effort/approval/cwd into the composer. Held
  // still while the row is replaced with the same settings, so a pick the person has made
  // and not yet sent is not overwritten by a status change.
  const mirrored = createMemo(
    () => {
      const s = session();
      if (!s) return null;
      const acct = s.account_id ? (app.agentAccounts.find(s.account_id) ?? null) : null;
      const next: ComposerSelection = {
        workerId: s.worker_id || '',
        accountId: s.account_id || '',
        model: s.model || '',
        effort: s.effort || '',
        approvalMode: s.approval_mode || '',
        cwd: s.cwd || '~',
        branch: '',
      };
      return acct ? normalizeSelection(next, acct) : next;
    },
    { equals: sameSelection },
  );
  createEffect(mirrored, (next) => {
    if (next) setSelection(next);
  });

  // Fire or cancel a queued /clear when the running turn finishes.
  createEffect(
    () => ({
      queuedId: queuedClearChatId(),
      s: session(),
      st: transcript().status,
    }),
    ({ queuedId, s, st }) => {
      if (!queuedId) return;
      if (!s || s.id !== queuedId) {
        setQueuedClearChatId(null);
        return;
      }
      if (st === 'working' || st === 'starting' || st === 'awaiting_decision') return;
      setQueuedClearChatId(null);
      if (st === 'done' || st === 'idle' || st === 'ready') {
        void untrack(() => executeClear(s));
      } else {
        composerHandle?.showNotice('');
      }
    },
  );

  // Animate and focus the composer when transitioning from read-only -> interactive.
  createEffect(
    () => readOnly(),
    (ro) => {
      if (prevReadOnly && !ro) {
        setAnimateComposer(true);
        queueMicrotask(() => focus());
      } else if (ro) {
        setAnimateComposer(false);
      }
      prevReadOnly = ro;
    },
  );

  const sendCompact = () => {
    const s = session();
    const text = draft().trim();
    if (!s || !text || blocked()) return;
    if (app.agentChat.send(s, text)) {
      setDraft('');
      void transcriptHandle?.jumpToLatest();
    }
  };

  const onCompactKeyDown = (ev: KeyboardEvent) => {
    if (ev.key === 'Enter' && !ev.shiftKey && !ev.isComposing) {
      ev.preventDefault();
      sendCompact();
    }
  };

  const submitComposer = (msg: ComposerSubmit) => {
    const s = session();
    if (!s || blocked()) return;
    const paths = msg.attachments.map((a) => a.remotePath);
    if (app.agentChat.send(s, msg.text, paths)) {
      composerHandle?.clear();
      void transcriptHandle?.jumpToLatest();
    }
  };

  const retryTurn = () => {
    const s = session();
    if (s && app.agentChat.retry(s)) {
      void transcriptHandle?.jumpToLatest();
    }
  };

  const stopTurn = () => {
    if (untrack(() => queuedClearChatId())) {
      setQueuedClearChatId(null);
      composerHandle?.showNotice('');
    }
    const s = session();
    if (s) app.agentChat.cancel(s.id);
  };

  const onControlChange = (change: Partial<ComposerSelection>) => {
    const s = session();
    if (!s) return;
    if (change.accountId && change.accountId !== s.account_id) {
      void app.agentChat.switchAccount(s.id, change.accountId);
    }
    app.agentChat.control(s.id, {
      model: change.model,
      effort: change.effort,
      approval_mode: change.approvalMode || undefined,
    });
  };

  const switchTo = (acct: AgentAccount) => {
    const s = session();
    if (!s) return;
    const next = normalizeSelection(selection(), acct);
    setSelection(next);
    onControlChange({
      accountId: acct.id,
      model: next.model,
      effort: next.effort,
      approvalMode: next.approvalMode,
    });
  };

  const showRelogin = (a: AgentAccount) => {
    app.relogin.show(reloginRequest(a));
  };

  const respond = (a: ElicitationAnswer) => {
    app.agentChat.respond(props.chatId, a.elicitationId, {
      optionId: a.optionId,
      text: a.text,
      label: a.label,
    });
  };

  const onSlashCommand = async (inv: SlashCommandInvocation) => {
    const s = session();
    const comp = composerHandle;
    if (!s) return;
    switch (inv.name) {
      case 'clear':
        if (turnRunning()) {
          if (queuedClearChatId() === s.id) {
            comp?.showNotice(
              'New chat is already queued for when this turn finishes. Stop the turn to cancel.',
            );
            return;
          }
          setQueuedClearChatId(s.id);
          comp?.showNotice(
            'New chat queued — will start when this turn finishes. Stop the turn to cancel.',
          );
          return;
        }
        setQueuedClearChatId(null);
        await executeClear(s);
        return;
      case 'compact':
        if (!blocked() && app.agentChat.send(s, inv.raw)) {
          void transcriptHandle?.jumpToLatest();
        }
        return;
      case 'stop':
        if (turnRunning()) {
          stopTurn();
        } else {
          comp?.showNotice('No turn is currently running.');
        }
        return;
      case 'rename':
        if (!canRename()) return;
        if (!inv.args) {
          if (props.canInlineRename) {
            props.onRequestRename?.();
          } else {
            comp?.showNotice('Usage: /rename <new title>');
          }
          return;
        }
        try {
          await app.orchestrator.renameSession(s.id, inv.args);
          comp?.showNotice(`Renamed chat to "${inv.args}".`);
        } catch {
          comp?.showNotice('Could not rename this chat.');
        }
        return;
      case 'model': {
        const acct = comp?.selectedAccount();
        const models = acct?.models ?? [];
        if (!models.length) {
          comp?.showNotice('No models available for the selected account.');
          return;
        }
        const match = matchOptionByQuery(models, inv.args);
        if (match) {
          comp?.chooseModel(match.id);
          comp?.showNotice(`Model switched to ${match.display_name || match.id}.`);
        } else {
          const list = models.map((m) => m.display_name || m.id).join(', ');
          comp?.showNotice(
            inv.args
              ? `No model matching "${inv.args}". Available: ${list}`
              : `Available models: ${list}`,
          );
        }
        return;
      }
      case 'effort': {
        const acct = comp?.selectedAccount();
        const model = findModel(acct ?? null, selection().model);
        const efforts = model?.efforts ?? [];
        if (!efforts.length) {
          comp?.showNotice('This model does not have selectable effort levels.');
          return;
        }
        const match = matchOptionByQuery(efforts, inv.args);
        if (match) {
          comp?.chooseEffort(match.id);
          comp?.showNotice(`Effort set to ${match.label || match.id}.`);
        } else {
          const list = efforts.map((e) => e.label || e.id).join(', ');
          comp?.showNotice(
            inv.args
              ? `No effort matching "${inv.args}". Available: ${list}`
              : `Available effort levels: ${list}`,
          );
        }
        return;
      }
      case 'approval': {
        const acct = comp?.selectedAccount();
        const modes = acct?.approval_modes ?? [];
        if (!modes.length) {
          comp?.showNotice('No approval modes available for the selected account.');
          return;
        }
        const match = matchOptionByQuery(modes, inv.args);
        if (match) {
          comp?.chooseApproval(match);
          comp?.showNotice(`Approval mode set to ${match.label || match.id}.`);
        } else {
          const list = modes.map((m) => m.label || m.id).join(', ');
          comp?.showNotice(
            inv.args
              ? `No approval mode matching "${inv.args}". Available: ${list}`
              : `Available approval modes: ${list}`,
          );
        }
        return;
      }
      case 'help':
        comp?.showNotice(formatSlashHelp(slashCommands()));
        return;
    }
  };

  return (
    <div class={['flex flex-col min-h-0', props.class]} data-testid="session-chat">
      <Show
        when={session()}
        fallback={
          <p class="p-4 fs-12.5 text-[var(--sy-text-muted)]">This chat no longer exists.</p>
        }
      >
        {(s) => (
          <>
            <SubagentTabStrip
              tabs={subTabs.tabs()}
              activeId={focusedJobId()}
              panelId={subPanelId}
              onSelect={focusSubagent}
              onClose={subTabs.close}
            />
            <div
              id={subPanelId}
              role={subTabs.tabs().length ? 'tabpanel' : undefined}
              aria-labelledby={
                subTabs.tabs().length ? subagentTabId(subPanelId, focusedJobId()) : undefined
              }
              class="flex-1 min-h-0 flex flex-col"
            >
              <Show
                when={focusedJobId()}
                fallback={
                  <ChatTranscript
                    class="flex-1"
                    items={transcript().items}
                    status={transcript().status}
                    subtitle={displaySubtitle()}
                    thinking={activity()?.state === 'thinking'}
                    speaking={activity()?.state === 'speaking'}
                    source={{ scope: 'chats', id: s().id }}
                    agent={s().agent || ''}
                    accountLabel={account()?.label || s().account_id || ''}
                    accountId={s().account_id || ''}
                    alternatives={alternatives()}
                    compactedAt={s().compacted_at}
                    compactedBefore={s().compacted_before}
                    pager={app.agentChat.pager(s().id)}
                    onAnswer={respond}
                    onRetry={retryTurn}
                    onSwitchAccount={switchTo}
                    onKeepWaiting={(key) => app.agentChat.dismissError(s().id, key)}
                    onStop={stopTurn}
                    handleRef={(h) => {
                      transcriptHandle = h;
                    }}
                  />
                }
              >
                {(subId) => (
                  <SubagentTranscript
                    class="flex-1 min-h-0"
                    sessionKind="chat"
                    sessionId={s().id}
                    jobId={subId()}
                    job={subTabs.focusedJob()}
                    agent={s().agent || ''}
                  />
                )}
              </Show>
            </div>

            <Switch
              fallback={
                <div
                  class={[
                    'sy-chat-band pb-3 pt-2 shrink-0',
                    { 'sy-composer-slide-up': animateComposer() },
                  ]}
                >
                  <Show when={error()}>
                    {(err) => (
                      <div
                        role="alert"
                        class="mb-2 flex items-center gap-2 rounded-[var(--sy-radius-md)] bg-[var(--sy-red-soft)] px-3 py-2 fs-12 text-[var(--sy-red)]"
                      >
                        <Icon name="alert" size={13} />
                        <span class="flex-1">{err()}</span>
                        <button
                          type="button"
                          class="sy-icon-btn sy-icon-btn-sm"
                          aria-label="Dismiss"
                          onClick={() => app.agentChat.error.set('')}
                        >
                          <Icon name="close" size={11} />
                        </button>
                      </div>
                    )}
                  </Show>

                  <Show when={dormant()}>
                    <div
                      role="status"
                      class="mb-2 flex items-center gap-2 rounded-[var(--sy-radius-md)] bg-[var(--sy-surface-2)] px-3 py-1.5 fs-11.5 text-[var(--sy-text-muted)]"
                      data-testid="dormant-banner"
                    >
                      <span class="h-1.5 w-1.5 rounded-full bg-[var(--sy-text-muted)] opacity-60 shrink-0" />
                      <span>Session dormant — no agent running. Send a message to revive.</span>
                    </div>
                  </Show>

                  <SessionLinks items={transcript().items} source={{ scope: 'chats', id: s().id }} />
                  <BackgroundJobs
                    activity={activity()}
                    sessionKind="chat"
                    sessionId={s().id}
                    focusedJobId={focusedJobId()}
                    canInspectTranscript={!compact()}
                    onOpenSubagent={focusSubagent}
                  />

                  <ChatComposer
                    accounts={composerAccounts()}
                    selection={selection()}
                    onSelectionChange={setSelection}
                    mode="agent"
                    busy={busy()}
                    contextLocked={true}
                    sessionId={s().id}
                    placeholder={placeholder()}
                    approvalNote="Changes apply live when the agent supports it, otherwise from the next turn."
                    blockedReason={blocked() ? 'Suspended: resume the chat to continue' : ''}
                    commands={slashCommands()}
                    onSubmit={submitComposer}
                    onCommand={(inv) => void onSlashCommand(inv)}
                    onStop={stopTurn}
                    onControlChange={onControlChange}
                    onRefreshAccounts={() => void app.agentAccounts.refresh()}
                    onShowRelogin={showRelogin}
                    handleRef={(h) => {
                      composerHandle = h;
                    }}
                  />
                </div>
              }
            >
              <Match when={released()}>
                <div
                  class={[
                    'shrink-0',
                    compact() ? 'px-2.5 pb-2' : 'sy-chat-band pb-3',
                  ]}
                >
                  <ReleasedBanner
                    chatId={s().id}
                    sessionId={s().agent_session_id || ''}
                    cwd={s().cwd || ''}
                  />
                </div>
              </Match>

              <Match when={readOnly()}>
                <div
                  class={[
                    'shrink-0',
                    compact() ? 'px-2.5 pb-2' : 'sy-chat-band pb-3 pt-1',
                  ]}
                >
                  <SessionLinks items={transcript().items} source={{ scope: 'chats', id: s().id }} />
                  <BackgroundJobs
                    activity={activity()}
                    sessionKind="chat"
                    sessionId={s().id}
                    focusedJobId={focusedJobId()}
                    canInspectTranscript={!compact()}
                    onOpenSubagent={focusSubagent}
                  />
                  <div
                    class="flex items-center justify-between gap-2 rounded-[var(--sy-radius-lg)] bg-[var(--sy-surface-2)] border border-[var(--sy-hairline)] px-3 py-1.5 fs-12 text-[var(--sy-text-secondary)]"
                    data-testid="session-readonly-bar"
                  >
                    <span class="truncate">{readOnlyNote()}</span>
                    <button
                      type="button"
                      class="sy-btn sy-btn-sm shrink-0"
                      data-testid="readonly-take-control"
                      onClick={() => props.onTakeControl?.()}
                    >
                      <Icon name="hand" size={11} />
                      Take control
                    </button>
                  </div>
                </div>
              </Match>

              <Match when={compact()}>
                <form
                  class={[
                    'shrink-0 px-2.5 pb-2',
                    { 'sy-composer-slide-up': animateComposer() },
                  ]}
                  onSubmit={(ev) => {
                    ev.preventDefault();
                    sendCompact();
                  }}
                >
                  <SessionLinks class="mx-auto" items={transcript().items} source={{ scope: 'chats', id: s().id }} />
                  <BackgroundJobs
                    class="mx-auto"
                    activity={activity()}
                    sessionKind="chat"
                    sessionId={s().id}
                  />
                  <div class="mx-auto flex items-end gap-2 rounded-[var(--sy-radius-xl)] bg-[var(--sy-surface-2)] px-3 py-2 shadow-[var(--sy-shadow-composer)]">
                    <label class="sy-sr-only" for={inputId}>
                      Reply to {s().title || 'this agent'}
                    </label>
                    <textarea
                      ref={(el) => {
                        boxEl = el;
                      }}
                      id={inputId}
                      rows={1}
                      data-testid="session-reply"
                      class="sy-chat-scale flex-1 resize-none bg-transparent fs-13 leading-relaxed text-[var(--sy-text)] placeholder:text-[var(--sy-text-muted)] outline-none max-h-32"
                      placeholder={placeholder()}
                      disabled={blocked()}
                      value={draft()}
                      onInput={(ev) => setDraft(ev.currentTarget.value)}
                      onKeyDown={onCompactKeyDown}
                    />
                    <Show when={busy()}>
                      <button
                        type="button"
                        class="sy-icon-btn sy-icon-btn-sm sy-btn-danger"
                        aria-label="Stop the turn"
                        onClick={stopTurn}
                      >
                        <Icon name="stop" size={11} />
                      </button>
                    </Show>
                    <button
                      type="submit"
                      class="sy-send-btn !h-[max(1.75rem,var(--sy-hit))] !w-[max(1.75rem,var(--sy-hit))]"
                      aria-label="Send reply"
                      disabled={!draft().trim() || blocked()}
                    >
                      <Icon name="send-up" size={13} />
                    </button>
                  </div>
                  <Show when={error()}>
                    {(err) => (
                      <p role="alert" class="mt-1 fs-11.5 text-[var(--sy-red)]">
                        {err()}
                      </p>
                    )}
                  </Show>
                </form>
              </Match>
            </Switch>
          </>
        )}
      </Show>
    </div>
  );
}

export default SessionChat;
