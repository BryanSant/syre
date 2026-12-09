import {
  For,
  Show,
  createEffect,
  createMemo,
  createSignal,
  onSettled,
  untrack,
} from 'solid-js';
import { useApp } from '../../core/app-context';
import type { AgentAccount, AgentChatCreateRequest, ChatStatus } from '../../core/models/agent-chat.models';
import { alternativeAccounts } from '../../core/models/agent-usage';
import { causeLine } from '../../core/models/control.models';
import type { ChatSession } from '../../core/models/syre.models';
import { chatAlive, chatTitle } from '../../core/state/activity-logic';
import { ATTACHMENT_MARKER } from '../../core/state/chat-transcript';
import { CHAT_NOT_CONNECTED_ERROR, isAgentChat, isOrchestratorChat } from '../../core/state/orchestrator.store';
import { Icon } from '../../shared/Icon';
import { ALL_MACHINES, type MachineTarget, isAllMachines } from '../../shared/machines/machine-target';
import { SyPopover } from '../../shared/Popover';
import { SessionTokenMeter } from '../../shared/SessionTokenMeter';
import { tokensFromChat } from '../../shared/token-format';
import { Tooltip } from '../../shared/Tooltip';
import { EndSessionButton } from '../control/EndSessionButton';
import { KeepToggle } from '../control/KeepToggle';
import { ReleaseButton } from '../control/ReleaseButton';
import { SessionControls } from '../control/SessionControls';
import { apiOrchestratorItems } from './api-orchestrator-adapter';
import { BackgroundJobs } from './background-jobs/BackgroundJobs';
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
  pickDefaultAccount,
} from './composer/composer-logic';
import {
  type SlashCommandInvocation,
  buildChatSlashCommands,
  formatSlashHelp,
  matchOptionByQuery,
} from './composer/slash-commands';
import { ReleasedBanner } from './ReleasedBanner';
import { reloginRequest } from './relogin.service';
import { StatusPill, activityTranscriptSubtitle } from './StatusPill';
import { ChatTranscript, type ChatTranscriptHandle } from './transcript/ChatTranscript';
import { SessionLinks } from './transcript/SessionLinks';
import { TimestampsToggle } from './transcript/TimestampsToggle';
import type { ElicitationAnswer } from './transcript/ElicitationCard';

const LAST_SELECTION_KEY = 'syre.composer.last';

function loadLastSelection(): Partial<ComposerSelection> {
  try {
    const v: unknown = JSON.parse(localStorage.getItem(LAST_SELECTION_KEY) || '{}');
    // Anything but an object (a stored "null", a number) is no selection.
    return v && typeof v === 'object' && !Array.isArray(v) ? (v as Partial<ComposerSelection>) : {};
  } catch {
    return {};
  }
}

function saveLastSelection(sel: ComposerSelection): void {
  try {
    const { workerId, accountId, model, effort, approvalMode } = sel;
    localStorage.setItem(
      LAST_SELECTION_KEY,
      JSON.stringify({ workerId, accountId, model, effort, approvalMode }),
    );
  } catch {
    // storage unavailable
  }
}

export function chatTitleFrom(text: string): string {
  const line = text.split('\n').find((l) => l.trim()) ?? 'New session';
  const t = line.trim();
  return t.length > 60 ? `${t.slice(0, 57)}…` : t;
}

/**
 * The request for a new Orchestrator chat with the composer's choices: titled by its
 * first prompt, or untitled ("New session") when made before one.
 */
function orchestratorChatRequest(
  sel: ComposerSelection,
  account: AgentAccount,
  title: string,
): AgentChatCreateRequest {
  return {
    title,
    title_source: title ? 'prompt' : 'default',
    worker_id: sel.workerId || undefined,
    agent: account.agent,
    account_id: account.id,
    model: sel.model || undefined,
    effort: sel.effort || undefined,
    approval_mode: sel.approvalMode || undefined,
    cwd: sel.cwd || '~',
    fleet_tools: true,
  };
}

const SUGGESTIONS = [
  {
    label: 'Review my changes',
    prompt: 'Review the uncommitted changes in this checkout and point out bugs.',
  },
  {
    label: 'Fix failing tests',
    prompt: 'Run the tests, find the failures and fix them.',
  },
  {
    label: 'Explain this repo',
    prompt: 'Give me a quick tour of this repository: layout, entry points and how to run it.',
  },
] as const;

export interface ChatViewHandle {
  focusPromptIfPinned: () => boolean;
  setDraft: (text: string) => void;
  focus: () => void;
}

export interface ChatViewProps {
  /** Disabled when hosted inside the pinned Orchestrator tab, which is never renameable. */
  allowRename?: boolean;
  handleRef?: (handle: ChatViewHandle) => void;
  class?: string;
}

/**
 * The main chat tab: chat switcher, status & session controls, transcript (for both
 * subscription agent chats and API-key orchestrator sessions), background jobs,
 * released banner, and composer.
 */
export function ChatView(props: ChatViewProps) {
  const app = useApp();

  let composerHandle: ChatComposerHandle | null = null;
  let transcriptHandle: ChatTranscriptHandle | null = null;
  let renameInputEl: HTMLInputElement | undefined;

  const [switcherOpen, setSwitcherOpen] = createSignal(false);
  const [renaming, setRenaming] = createSignal(false);
  const [renameDraft, setRenameDraft] = createSignal('');
  const [creating, setCreating] = createSignal(false);

  const [chatFolders, setChatFolders] = createSignal<Record<string, string>>({});
  const [fleetFolder, setFleetFolder] = createSignal('');
  const [pendingFolder, setPendingFolder] = createSignal('');
  const [pendingScope, setPendingScope] = createSignal<MachineTarget>(ALL_MACHINES);
  const [selection, setSelection] = createSignal<ComposerSelection>(emptySelection());
  const [queuedClearChatId, setQueuedClearChatId] = createSignal<string | null>(null);

  let draftSeeded = false;

  const allowRename = () => props.allowRename ?? true;

  const active = createMemo(
    () =>
      app.orchestrator.sessions().find((s) => s.id === app.orchestrator.activeSessionId()) ?? null,
  );

  const switcherSessions = createMemo(() => {
    const activeId = app.orchestrator.activeSessionId();
    return app.orchestrator
      .sessions()
      .filter((s) => isOrchestratorChat(s) || s.id === activeId)
      .sort(
        (a, b) =>
          Date.parse(b.updated_at || b.created_at || '') -
          Date.parse(a.updated_at || a.created_at || ''),
      );
  });

  const standaloneHistorySessions = createMemo(() => {
    const activeId = app.orchestrator.activeSessionId();
    return app.orchestrator
      .sessions()
      .filter((s) => isAgentChat(s) && !isOrchestratorChat(s) && s.id !== activeId)
      .sort(
        (a, b) =>
          Date.parse(b.updated_at || b.created_at || '') -
          Date.parse(a.updated_at || a.created_at || ''),
      )
      .slice(0, 20);
  });

  const isApiChat = createMemo(() => !!active() && !isAgentChat(active()));
  const isAgent = createMemo(() => !!active() && isAgentChat(active()));
  const canRename = createMemo(
    () => allowRename() && !!active() && !isOrchestratorChat(active()),
  );

  const slashCommands = createMemo(() =>
    buildChatSlashCommands({
      hasActiveChat: !!active(),
      canNewChat: true,
      canRename: canRename(),
      canSwitchControls: !isApiChat(),
    }),
  );

  const orchestratorHostName = createMemo(() => {
    const s = active();
    if (!s || !isAgentChat(s) || !s.fleet_tools) return '';
    return app.fleet.workersById()[s.worker_id ?? '']?.name || s.worker_id || '';
  });

  const hostBanner = createMemo(() => {
    const s = active();
    if (!s || !isAgentChat(s) || !s.fleet_tools) return '';
    const byId = app.fleet.workersById();
    const host = byId[s.worker_id ?? ''];
    if (host && host.status !== 'online') {
      return `${host.name} is offline: the Orchestrator can't run until it is back.`;
    }
    const chosen = app.fleet.settings().orchestrator_worker_id;
    const want = chosen ? byId[chosen] : undefined;
    if (want && host && want.id !== host.id && want.status !== 'online') {
      return `${want.name} (Settings → Orchestrator) is offline, so this chat runs on ${host.name}.`;
    }
    return '';
  });

  const orchestratorDraftHost = createMemo(() => {
    const chosen = app.fleet.settings().orchestrator_worker_id;
    return chosen && app.fleet.workersById()[chosen]?.status === 'online' ? chosen : '';
  });

  const isOrchestrator = createMemo(() => {
    const s = active();
    return s ? isAgentChat(s) && !!s.fleet_tools : true;
  });

  const scope = createMemo<MachineTarget>(() => {
    const s = active();
    return s ? (app.agentChat.scopes()[s.id]?.scope ?? ALL_MACHINES) : pendingScope();
  });

  const workFolder = createMemo(() => {
    const s = active();
    return s ? (chatFolders()[s.id] ?? fleetFolder()) : pendingFolder() || fleetFolder();
  });

  const transcript = createMemo(() => {
    const s = active();
    return s && isAgentChat(s) ? app.agentChat.transcript(s.id) : null;
  });

  const items = createMemo(() => {
    const t = transcript();
    if (t) return t.items;
    return apiOrchestratorItems(
      app.orchestrator.messages(),
      app.orchestrator.streamingBuffer(),
      app.orchestrator.activeToolCards(),
    );
  });

  const status = createMemo<ChatStatus>(() => {
    const t = transcript();
    if (t) return t.status;
    return app.orchestrator.sending() ? 'working' : 'idle';
  });

  const isReleased = createMemo(() => {
    const a = active();
    return !!a && (status() === 'released' || a.status === 'released');
  });

  const dormant = createMemo(() => {
    const s = active();
    if (!s || !isAgentChat(s)) return false;
    if (s.status === 'ready') return false;
    const st = status();
    if (
      st === 'released' ||
      s.status === 'released' ||
      st === 'suspended' ||
      st === 'working' ||
      st === 'starting' ||
      st === 'awaiting_decision'
    ) {
      return false;
    }
    if (items().length === 0 && !s.agent_session_id) return false;
    return !chatAlive(s, app.fleet.workers());
  });

  const activity = createMemo(() => {
    const s = active();
    return s && isAgentChat(s) ? (app.activity.forChat(s.id) ?? null) : null;
  });

  const subtitle = createMemo(() => transcript()?.subtitle ?? '');
  const displaySubtitle = createMemo(() => activityTranscriptSubtitle(activity(), subtitle()));

  const busy = createMemo(() => {
    const st = status();
    return !!active() && (st === 'working' || st === 'starting');
  });

  const turnRunning = createMemo(() => {
    const st = status();
    return !!active() && (st === 'working' || st === 'starting' || st === 'awaiting_decision');
  });

  const clearQueued = createMemo(() => {
    const id = active()?.id;
    return !!id && queuedClearChatId() === id && turnRunning();
  });

  const causeText = createMemo(() => {
    const s = active();
    const st = status();
    if (!s?.cause || s.cause.actor !== 'user') return '';
    if (st !== 'suspended' && st !== 'cancelled' && st !== 'failed') return '';
    return causeLine(st, s.cause);
  });

  const activeTitle = createMemo(() => chatTitle(active() ?? { title: '' }));
  const title = () => activeTitle().text;
  const titleUntitled = () => activeTitle().untitled;
  /** No chat yet, or a ready one that has not taken a message: the welcome shows. */
  const showWelcome = createMemo(() => {
    const s = active();
    if (!s) return true;
    return s.status === 'ready' && items().length === 0 && !busy();
  });

  const composerAccounts = createMemo(() => app.agentAccounts.accountsFor(selection().workerId));
  const activeAccount = createMemo<AgentAccount | null>(() => {
    const s = active();
    return s?.account_id ? (app.agentAccounts.find(s.account_id) ?? null) : null;
  });
  const alternatives = createMemo(() => {
    const s = active();
    const acct = activeAccount();
    return s?.worker_id && acct
      ? alternativeAccounts(acct, app.agentAccounts.accountsFor(s.worker_id))
      : [];
  });

  const bannerError = createMemo(() => app.agentChat.errorOf(active()?.id ?? '') || app.orchestrator.error());

  const seedDraft = (loaded: boolean, haveAccounts: boolean) => {
    const cur = untrack(() => selection());
    const curAccounts = app.agentAccounts.accountsFor(cur.workerId);
    const host = untrack(() => orchestratorDraftHost());
    if (
      draftSeeded &&
      cur.accountId &&
      curAccounts.some((a) => a.id === cur.accountId) &&
      (!host || cur.workerId === host)
    ) {
      return;
    }
    const last = loadLastSelection();
    const settings = app.fleet.settings();
    let workerId =
      (host && app.agentAccounts.accountsFor(host).length ? host : '') ||
      cur.workerId ||
      last.workerId ||
      app.fleet.resolveSessionDefaults().machine_id ||
      '';
    if (haveAccounts && app.agentAccounts.accountsFor(workerId).length === 0) {
      workerId =
        app.fleet
          .workers()
          .find((w) => w.status === 'online' && app.agentAccounts.accountsFor(w.id).length > 0)
          ?.id ?? workerId;
    }
    const list = app.agentAccounts.accountsFor(workerId);
    const account = pickDefaultAccount(list, {
      accountId: last.workerId === workerId ? last.accountId : settings.default_account_id,
      agent: settings.default_agent,
    });
    const base: ComposerSelection = {
      ...emptySelection(),
      workerId,
      cwd: cur.cwd || '~',
      branch: cur.branch,
      model: last.accountId === account?.id ? last.model || '' : settings.default_model || '',
      effort: last.accountId === account?.id ? last.effort || '' : settings.default_effort || '',
      approvalMode: last.accountId === account?.id ? last.approvalMode || '' : '',
    };
    setSelection(normalizeSelection(base, account));
    if (loaded) draftSeeded = true;
  };

  const focusPromptIfPinned = (): boolean => {
    if (renaming() || isReleased() || status() === 'suspended') return false;
    if (transcriptHandle && (!transcriptHandle.stuck() || transcriptHandle.findOpen())) {
      return false;
    }
    if (!composerHandle) return false;
    composerHandle.focus();
    return true;
  };

  const executeNewChat = async () => {
    const s = active();
    if (s && isAgentChat(s)) {
      app.agentChat.close(s.id);
    }
    setSwitcherOpen(false);
    setRenaming(false);
    draftSeeded = false;
    composerHandle?.clear();
    composerHandle?.showNotice('');
    // The new session is made on the hub now, with the composer's choices (the old chat's
    // settings, or a draft's), so its italic "New session" row is in the Work Queue at
    // once, as for /clear in a session tab and in an agent CLI. Without an account to
    // run it, or if the hub refuses, a draft makes it with its first message instead.
    const sel = untrack(() => selection());
    const account = app.agentAccounts.find(sel.accountId);
    if (account) {
      try {
        await app.agentChat.create(orchestratorChatRequest(sel, account, ''));
      } catch (err) {
        app.agentChat.setError(
          '',
          err instanceof Error
            ? `Could not start a new chat: ${err.message}`
            : 'Could not start a new chat',
        );
        app.orchestrator.startDraft();
      }
    } else {
      app.orchestrator.startDraft();
    }
    queueMicrotask(() => {
      if (typeof document !== 'undefined' && document.querySelector('[role="menu"], [role="dialog"]')) {
        return;
      }
      composerHandle?.focus();
    });
  };

  // Init sessions & workspace folders
  onSettled(() => {
    props.handleRef?.({
      focusPromptIfPinned,
      setDraft: (text: string) => composerHandle?.setDraft(text),
      focus: () => composerHandle?.focus(),
    });
    void app.orchestrator.init();
    void app.api
      .getWorkspaceFolders()
      .then((f) => setFleetFolder(f.effective))
      .catch(() => undefined);
  });

  // Load Orchestrator chat scope & folder
  createEffect(
    () => active(),
    (s) => {
      if (s && isAgentChat(s) && s.fleet_tools) {
        void app.agentChat.loadScope(s.id);
        if (untrack(() => chatFolders()[s.id]) === undefined) {
          app.api
            .getChatWorkFolder(s.id)
            .then((v) => setChatFolders((m) => ({ ...m, [s.id]: v.effective })))
            .catch(() => undefined);
        }
      }
    },
  );

  // Existing agent chat: mirror settings into composer, watch socket & load events
  createEffect(
    () => app.orchestrator.activeSessionId(),
    (id) => {
      const s = untrack(() => app.orchestrator.sessions().find((x) => x.id === id));
      if (!s || !isAgentChat(s)) return;
      setSelection({
        workerId: s.worker_id || '',
        accountId: s.account_id || '',
        model: s.model || '',
        effort: s.effort || '',
        approvalMode: s.approval_mode || '',
        cwd: s.cwd || '~',
        branch: '',
      });
      const stop = app.socket.watchChat(s.id);
      void app.agentChat.open(s.id);
      return () => stop();
    },
  );

  // New chat: seed machine/account/model from last use, settings & capabilities
  createEffect(
    () => ({
      activeId: app.orchestrator.activeSessionId(),
      loaded: app.agentAccounts.loaded(),
      haveAccounts: app.agentAccounts.accounts().length > 0,
      workersLen: app.fleet.workers().length,
      draftHost: orchestratorDraftHost(),
    }),
    ({ activeId, loaded, haveAccounts }) => {
      if (activeId) {
        draftSeeded = false;
        return;
      }
      untrack(() => seedDraft(loaded, haveAccounts));
    },
  );

  // Fire or cancel queued /clear when running turn finishes
  createEffect(
    () => ({
      queuedId: queuedClearChatId(),
      s: active(),
      st: status(),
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
        void untrack(() => executeNewChat());
      } else {
        composerHandle?.showNotice('');
      }
    },
  );

  const statusOf = (s: ChatSession): ChatStatus =>
    isAgentChat(s) ? app.agentChat.statusOf(s.id) : 'idle';

  const isLive = (s: ChatSession): boolean => isAgentChat(s) && chatAlive(s, app.fleet.workers());

  const openStandalone = (s: ChatSession) => {
    setSwitcherOpen(false);
    app.ui.openInWork(s.sid || s.id);
  };

  const sessionSubtitle = (s: ChatSession): string => {
    if (!isAgentChat(s)) return 'API-key orchestrator';
    const acct = s.account_id ? app.agentAccounts.find(s.account_id) : undefined;
    const host = s.worker_id ? app.fleet.workersById()[s.worker_id]?.name : '';
    return [acct?.label || s.account_id || s.agent, host].filter(Boolean).join(' · ');
  };

  const selectSession = (s: ChatSession) => {
    setSwitcherOpen(false);
    void app.orchestrator.selectSession(s.id);
  };

  const newChat = () => {
    const s = active();
    if (s && turnRunning()) {
      setSwitcherOpen(false);
      if (queuedClearChatId() === s.id) {
        composerHandle?.showNotice(
          'New chat is already queued for when this turn finishes. Stop the turn to cancel.',
        );
        return;
      }
      setQueuedClearChatId(s.id);
      composerHandle?.showNotice(
        'New chat queued — will start when this turn finishes. Stop the turn to cancel.',
      );
      return;
    }
    setQueuedClearChatId(null);
    void executeNewChat();
  };

  const startRename = () => {
    if (!canRename()) return;
    setRenameDraft(active()?.title || '');
    setRenaming(true);
    queueMicrotask(() => {
      renameInputEl?.focus();
      renameInputEl?.select();
    });
  };

  const commitRename = async () => {
    const s = active();
    const nextTitle = renameDraft().trim();
    setRenaming(false);
    if (!s || !nextTitle || !canRename()) return;
    try {
      await app.orchestrator.renameSession(s.id, nextTitle);
    } catch {
      // keep old title
    }
  };

  const deleteActive = async () => {
    const s = active();
    if (!s) return;
    const confirmed = await app.confirmDialog.confirm({
      title: 'Delete chat?',
      message: `Delete “${s.title}” and its history? This cannot be undone.`,
      confirmLabel: 'Delete chat',
      danger: true,
    });
    if (!confirmed) return;
    try {
      await app.orchestrator.deleteSession(s.id, { resetToDraft: true });
      await app.agentChat.onSessionDeleted(s.id);
      setQueuedClearChatId(null);
      setSwitcherOpen(false);
      setRenaming(false);
      draftSeeded = false;
      composerHandle?.clear();
      composerHandle?.showNotice('');
      app.orchestrator.startDraft();
      queueMicrotask(() => composerHandle?.focus());
    } catch (err) {
      app.orchestrator.error.set(
        err instanceof Error ? `Could not delete chat: ${err.message}` : 'Could not delete chat',
      );
    }
  };

  const submit = async (msg: ComposerSubmit) => {
    const paths = msg.attachments.map((a) => a.remotePath);
    const s = active();
    if (s && !isAgentChat(s)) {
      const payload = paths.length
        ? `${msg.text}${ATTACHMENT_MARKER}${paths.map((p) => `- ${p}`).join('\n')}`
        : msg.text;
      if (app.socket.sendChatMessage(s.id, payload)) {
        composerHandle?.clear();
        void transcriptHandle?.jumpToLatest();
      }
      return;
    }
    if (s) {
      if (app.agentChat.send(s, msg.text, paths)) {
        composerHandle?.clear();
        void transcriptHandle?.jumpToLatest();
      }
      return;
    }
    const sel = selection();
    const account = app.agentAccounts.find(sel.accountId);
    if (!account) return;
    setCreating(true);
    try {
      saveLastSelection(sel);
      const rawTitle = msg.text || msg.attachments[0]?.filename;
      // The new chat is selected only once its first message is sent: selecting it switches
      // the composer to the chat's (empty) draft, so a failure before that would lose the message.
      const chat = await app.agentChat.create(
        orchestratorChatRequest(sel, account, rawTitle ? chatTitleFrom(rawTitle) : ''),
        { select: false },
      );
      const curScope = pendingScope();
      if (!isAllMachines(curScope)) await app.agentChat.setScope(chat.id, curScope);
      if (pendingFolder()) {
        const v = await app.api.setChatWorkFolder(chat.id, pendingFolder());
        setChatFolders((m) => ({ ...m, [chat.id]: v.effective }));
      }
      if (!app.agentChat.send(chat, msg.text, paths)) {
        // A send fails only when the socket is down; the composer stays on the draft, so
        // the draft's banner says so.
        app.agentChat.setError('', CHAT_NOT_CONNECTED_ERROR);
        return;
      }
      setPendingScope(ALL_MACHINES);
      setPendingFolder('');
      composerHandle?.clear();
      await app.orchestrator.selectSession(chat.id);
      void transcriptHandle?.jumpToLatest();
    } catch (err) {
      app.agentChat.setError(
        '',
        err instanceof Error
          ? `Could not start the chat: ${err.message}`
          : 'Could not start the chat',
      );
    } finally {
      setCreating(false);
    }
  };

  const stopTurn = () => {
    if (untrack(() => queuedClearChatId())) {
      setQueuedClearChatId(null);
      composerHandle?.showNotice('');
    }
    const s = active();
    if (s && isAgentChat(s)) app.agentChat.cancel(s.id);
  };

  const onWorkFolderChange = async (folder: string) => {
    const s = active();
    if (!s) {
      setPendingFolder(folder);
      return;
    }
    try {
      const v = await app.api.setChatWorkFolder(s.id, folder);
      setChatFolders((m) => ({ ...m, [s.id]: v.effective }));
    } catch (err) {
      app.agentChat.setError(
        s.id,
        err instanceof Error
          ? `Could not change the chat's folder: ${err.message}`
          : "Could not change the chat's folder",
      );
    }
  };

  const onScopeChange = async (t: MachineTarget) => {
    const s = active();
    if (!s) {
      setPendingScope(t);
      return;
    }
    try {
      await app.agentChat.setScope(s.id, t);
    } catch (err) {
      app.agentChat.setError(
        s.id,
        err instanceof Error
          ? `Could not change the chat's machines: ${err.message}`
          : "Could not change the chat's machines",
      );
    }
  };

  const onControlChange = (change: Partial<ComposerSelection>) => {
    const merged = { ...selection(), ...change };
    const s = active();
    if (!s) {
      saveLastSelection(merged);
      return;
    }
    if (!isAgentChat(s)) return;
    saveLastSelection(merged);
    if (change.accountId && change.accountId !== s.account_id) {
      void app.agentChat.switchAccount(s.id, change.accountId);
    }
    app.agentChat.control(s.id, {
      model: change.model,
      effort: change.effort,
      approval_mode: change.approvalMode || undefined,
    });
  };

  const respond = (a: ElicitationAnswer) => {
    const s = active();
    if (s) {
      app.agentChat.respond(s.id, a.elicitationId, {
        optionId: a.optionId,
        text: a.text,
        label: a.label,
      });
    }
  };

  const retry = () => {
    const s = active();
    if (s && app.agentChat.retry(s)) {
      void transcriptHandle?.jumpToLatest();
    }
  };

  const switchTo = (acct: AgentAccount) => {
    const s = active();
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

  const keepWaiting = (errorKey: string) => {
    const s = active();
    if (s) app.agentChat.dismissError(s.id, errorKey);
  };

  const showRelogin = (a: AgentAccount) => {
    app.relogin.show(reloginRequest(a));
  };

  const clearErrors = () => {
    app.agentChat.setError(untrack(() => active()?.id ?? ''), '');
    app.agentChat.setError('', '');
    app.orchestrator.error.set('');
  };

  const onSlashCommand = async (inv: SlashCommandInvocation) => {
    const comp = composerHandle;
    const s = active();
    switch (inv.name) {
      case 'clear':
        newChat();
        return;
      case 'compact':
        if (!s) {
          comp?.showNotice('Nothing to compact yet — start a conversation first.');
          return;
        }
        await submit({ text: inv.raw, attachments: [] });
        return;
      case 'stop':
        if (busy() || status() === 'awaiting_decision') {
          stopTurn();
        } else {
          comp?.showNotice('No turn is currently running.');
        }
        return;
      case 'rename':
        if (!s || !canRename()) return;
        if (inv.args) {
          try {
            await app.orchestrator.renameSession(s.id, inv.args);
            comp?.showNotice(`Renamed chat to "${inv.args}".`);
          } catch {
            comp?.showNotice('Could not rename this chat.');
          }
        } else {
          startRename();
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
    <div
      class={['relative flex flex-col h-full w-full bg-[var(--sy-surface-0)]', props.class]}
      data-testid="chat-view"
    >
      <Show when={showWelcome()}>
        <div
          aria-hidden="true"
          class="pointer-events-none select-none absolute inset-0 overflow-hidden"
        >
          <img
            src="/logo.svg"
            alt=""
            data-testid="chat-empty-watermark"
            class="absolute top-0 left-0 ml-[-16%] w-[1080px] h-[1080px] max-w-none shrink-0 -rotate-[22deg] grayscale opacity-[var(--sy-watermark-opacity)]"
          />
        </div>
      </Show>

      <header class="relative flex items-center gap-2 px-3 sm:px-4 h-12 shrink-0">
        <Show
          when={renaming() && canRename()}
          fallback={
            <>
              <SyPopover
                open={switcherOpen()}
                onOpenChange={(next) => setSwitcherOpen(next)}
                placement="bottom-start"
                gutter={8}
              >
                <SyPopover.Trigger
                  as="button"
                  type="button"
                  class="sy-btn gap-2 -ml-1.5 max-w-[38vw] sm:max-w-[min(46vw,320px)]"
                  data-testid="chat-switcher"
                  aria-label={`Chat: ${title()}`}
                >
                  <Show when={active()}>
                    {(s) => <Icon name={s().agent || 'orchestrator'} size={18} />}
                  </Show>
                  <span
                    class={['truncate fs-13 font-semibold text-[var(--sy-text)]', { italic: titleUntitled() }]}
                  >
                    {title()}
                  </span>
                  <svg
                    aria-hidden="true"
                    width="12"
                    height="12"
                    viewBox="0 0 10 10"
                    fill="none"
                    stroke="currentColor"
                    stroke-width="1.5"
                    class="shrink-0 opacity-70"
                  >
                    <path d="M2.5 4 5 6.5 7.5 4" stroke-linecap="round" stroke-linejoin="round" />
                  </svg>
                </SyPopover.Trigger>

                <SyPopover.Content
                  role="menu"
                  aria-label="Chats"
                  class="sy-menu z-50 outline-none w-[340px] max-w-[calc(100vw-16px)] max-h-[420px] overflow-y-auto"
                >
                  <Tooltip
                    text={
                      clearQueued()
                        ? 'New chat queued — will start when this turn finishes (stop the turn to cancel)'
                        : ''
                    }
                  >
                    <button
                      type="button"
                      role="menuitem"
                      class="sy-menu-item items-center"
                      data-testid="menu-new-chat"
                      disabled={clearQueued()}
                      aria-disabled={clearQueued() ? 'true' : undefined}
                      onClick={newChat}
                    >
                      <Icon name="plus" size={16} />
                      <span class="sy-menu-label">
                        {clearQueued() ? 'New chat queued' : 'New chat'}
                      </span>
                    </button>
                  </Tooltip>

                  <Show when={switcherSessions().length > 0}>
                    <div class="sy-menu-sep" />
                  </Show>

                  <For each={switcherSessions()} keyed={(s) => s.id}>
                    {(s) => {
                      const st = createMemo(() => statusOf(s()));
                      return (
                        <button
                          type="button"
                          role="menuitemradio"
                          class="sy-menu-item items-center"
                          aria-checked={
                            s().id === app.orchestrator.activeSessionId() ? 'true' : 'false'
                          }
                          data-chat={s().id}
                          onClick={() => selectSession(s())}
                        >
                          <Icon name={s().agent || 'orchestrator'} size={16} />
                          <span class="flex-1 min-w-0">
                            <span
                              class={['sy-menu-label block truncate', { italic: chatTitle(s()).untitled }]}
                            >
                              {chatTitle(s()).text}
                            </span>
                            <span class="sy-menu-desc block truncate">
                              {sessionSubtitle(s())}
                            </span>
                          </span>
                          <Show
                            when={st() !== 'idle' && st() !== 'ready' && st() !== 'dormant'}
                            fallback={
                              <Show
                                when={isLive(s())}
                                fallback={
                                  <Show when={isAgentChat(s())}>
                                    <span
                                      class="fs-10.5 text-[var(--sy-text-muted)] shrink-0"
                                      data-testid="chat-dormant-badge"
                                    >
                                      Dormant
                                    </span>
                                  </Show>
                                }
                              >
                                <Tooltip text="Agent engine running">
                                  <span
                                    class="h-2 w-2 rounded-full bg-[var(--sy-green)] shrink-0"
                                    data-testid="chat-live-dot"
                                    aria-label="Running"
                                  />
                                </Tooltip>
                              </Show>
                            }
                          >
                            <StatusPill status={st()} compact={true} />
                          </Show>
                        </button>
                      );
                    }}
                  </For>

                  <Show when={standaloneHistorySessions().length > 0}>
                    <div class="sy-menu-sep" />
                    <div class="px-2.5 py-1 fs-10.5 font-semibold uppercase tracking-wider text-[var(--sy-text-muted)]">
                      Agent chats
                    </div>
                    <For each={standaloneHistorySessions()} keyed={(s) => s.id}>
                      {(s) => {
                        const st = createMemo(() => statusOf(s()));
                        return (
                          <button
                            type="button"
                            role="menuitem"
                            class="sy-menu-item items-center"
                            data-chat={s().id}
                            onClick={() => openStandalone(s())}
                          >
                            <Icon name={s().agent || 'orchestrator'} size={16} />
                            <span class="flex-1 min-w-0">
                              <span
                                class={['sy-menu-label block truncate', { italic: chatTitle(s()).untitled }]}
                              >
                                {chatTitle(s()).text}
                              </span>
                              <span class="sy-menu-desc block truncate">
                                {sessionSubtitle(s())}
                              </span>
                            </span>
                            <Show
                              when={st() !== 'idle' && st() !== 'ready' && st() !== 'dormant'}
                              fallback={
                                <Show
                                  when={isLive(s())}
                                  fallback={
                                    <span
                                      class="fs-10.5 text-[var(--sy-text-muted)] shrink-0"
                                      data-testid="chat-dormant-badge"
                                    >
                                      Dormant
                                    </span>
                                  }
                                >
                                  <Tooltip text="Agent engine running">
                                    <span
                                      class="h-2 w-2 rounded-full bg-[var(--sy-green)] shrink-0"
                                      data-testid="chat-live-dot"
                                      aria-label="Running"
                                    />
                                  </Tooltip>
                                </Show>
                              }
                            >
                              <StatusPill status={st()} compact={true} />
                            </Show>
                          </button>
                        );
                      }}
                    </For>
                  </Show>
                </SyPopover.Content>
              </SyPopover>

              <div
                aria-live="polite"
                class="shrink-0 max-w-[45%] overflow-hidden hidden sm:flex items-center"
              >
                <Show when={active()}>
                  <StatusPill
                    status={status()}
                    subtitle={subtitle()}
                    activity={activity()}
                  />
                </Show>
              </div>

              <Show
                when={
                  active() &&
                  (status() === 'working' ||
                    status() === 'awaiting_decision' ||
                    status() === 'starting')
                }
              >
                <button
                  type="button"
                  class="sy-btn sy-btn-sm sy-btn-danger"
                  data-testid="header-stop"
                  onClick={stopTurn}
                >
                  <Icon name="stop" size={14} />
                  Stop
                </button>
              </Show>

              <Show when={active()}>
                {(s) => (
                  <>
                    <Show when={isAgent()}>
                      <SessionControls
                        kind="chat"
                        sessionId={s().id}
                        status={status()}
                        compact={true}
                      />
                      <EndSessionButton chatId={s().id} />
                    </Show>
                    <Show when={causeText()}>
                      {(cause) => (
                        <span
                          class="hidden lg:inline truncate fs-11 text-[var(--sy-text-muted)]"
                          data-testid="header-cause"
                        >
                          {cause()}
                        </span>
                      )}
                    </Show>
                    <Show when={orchestratorHostName()}>
                      {(host) => (
                        <Tooltip text="The machine this Orchestrator runs on. Change it in Settings → Orchestrator">
                          <button
                            type="button"
                            class="hidden md:inline-flex items-center gap-1 truncate fs-11 text-[var(--sy-text-muted)] hover:text-[var(--sy-text)] cursor-pointer"
                            data-testid="orchestrator-host"
                            onClick={() => app.ui.openSettings('orchestrator')}
                          >
                            <Icon name="server" size={14} />
                            Orchestrator on {host()}
                          </button>
                        </Tooltip>
                      )}
                    </Show>
                    <SessionTokenMeter class="hidden sm:inline" totals={tokensFromChat(s())} />
                  </>
                )}
              </Show>
            </>
          }
        >
          <form
            class="flex items-center gap-1.5"
            onSubmit={(ev) => {
              ev.preventDefault();
              void commitRename();
            }}
          >
            <label class="sy-sr-only" for="sy-chat-rename">
              Chat title
            </label>
            <input
              ref={(el) => {
                renameInputEl = el;
              }}
              id="sy-chat-rename"
              type="text"
              class="h-8 w-[240px] rounded-[var(--sy-radius-md)] bg-[var(--sy-surface-2)] px-3 fs-12.5 text-[var(--sy-text)] outline-none focus-visible:bg-[var(--sy-focus-bg)]"
              value={renameDraft()}
              onInput={(ev) => setRenameDraft(ev.currentTarget.value)}
              onKeyDown={(ev) => {
                if (ev.key === 'Escape') setRenaming(false);
              }}
            />
            <button type="submit" class="sy-btn sy-btn-sm sy-btn-primary">
              Save
            </button>
            <button type="button" class="sy-btn sy-btn-sm" onClick={() => setRenaming(false)}>
              Cancel
            </button>
          </form>
        </Show>

        <span class="flex-1" />

        <Show when={active() && !renaming()}>
          <Show when={active()}>
            {(s) => (
              <>
                <Show when={isAgent() && s().agent_session_id}>
                  <ReleaseButton
                    chatId={s().id}
                    status={status()}
                    hasAgentSession={true}
                    compact={true}
                  />
                </Show>
                <KeepToggle kind="chat" id={s().id} keep={!!s().keep} compact={true} />
              </>
            )}
          </Show>
          <TimestampsToggle size={18} />
          <Show when={canRename()}>
            <Tooltip text="Rename chat">
              <button
                type="button"
                class="sy-icon-btn hidden sm:inline-flex"
                aria-label="Rename chat"
                onClick={startRename}
              >
                <Icon name="edit" size={18} />
              </button>
            </Tooltip>
          </Show>
          <Tooltip text="Delete chat">
            <button
              type="button"
              class="sy-icon-btn sy-btn-danger hidden sm:inline-flex"
              data-testid="delete-chat"
              aria-label="Delete chat"
              onClick={() => void deleteActive()}
            >
              <Icon name="trash" size={18} />
            </button>
          </Tooltip>
        </Show>

        <Tooltip
          text={
            clearQueued()
              ? 'New chat queued — will start when this turn finishes (stop the turn to cancel)'
              : ''
          }
        >
          <button
            type="button"
            class="sy-btn"
            onClick={newChat}
            disabled={clearQueued()}
            data-testid="new-chat"
            aria-label={clearQueued() ? 'New chat queued' : 'New chat'}
          >
            <Icon name="plus" size={16} />
            <span class="hidden sm:inline">{clearQueued() ? 'New chat queued' : 'New chat'}</span>
          </button>
        </Tooltip>
      </header>

      <Show when={active()}>
        <div class="sm:hidden flex items-center gap-2 px-3 pb-1" aria-hidden="true">
          <StatusPill
            status={status()}
            subtitle={subtitle()}
            activity={activity()}
            compact={true}
          />
        </div>
      </Show>

      <Show
        when={!showWelcome() && active()}
        fallback={
          <div class="relative flex-1 min-h-0 overflow-hidden">
            <div class="h-full overflow-y-auto flex flex-col items-center justify-center px-6 text-center">
              <h2 class="fs-19 font-semibold tracking-tight text-[var(--sy-text)] mb-1.5">
                What should we work on?
              </h2>
              <p class="max-w-md fs-13 text-[var(--sy-text-secondary)] mb-6">
                Chat with your{' '}
                <a href="/subscriptions" class="text-[var(--sy-blue)]">
                  subscriptions
                </a>{' '}
                on any machine with the agent installed. No API key needed.
              </p>
              <div class="flex flex-wrap justify-center gap-1.5">
                <For each={SUGGESTIONS} keyed={(p) => p.label}>
                  {(p) => (
                    <button
                      type="button"
                      class="sy-btn sy-btn-soft"
                      onClick={() => composerHandle?.setDraft(p().prompt)}
                    >
                      {p().label}
                    </button>
                  )}
                </For>
              </div>
            </div>
          </div>
        }
      >
        {(s) => (
          <ChatTranscript
            class="flex-1"
            items={items()}
            status={status()}
            subtitle={displaySubtitle()}
            thinking={activity()?.state === 'thinking'}
            speaking={activity()?.state === 'speaking'}
            source={{ scope: 'chats', id: s().id }}
            agent={s().agent || ''}
            accountLabel={activeAccount()?.label || s().account_id || ''}
            accountId={s().account_id || ''}
            alternatives={alternatives()}
            compactedAt={s().compacted_at}
            compactedBefore={s().compacted_before}
            pager={transcript() ? app.agentChat.pager(s().id) : null}
            onAnswer={respond}
            onRetry={retry}
            onSwitchAccount={switchTo}
            onKeepWaiting={keepWaiting}
            onStop={stopTurn}
            handleRef={(h) => {
              transcriptHandle = h;
            }}
          />
        )}
      </Show>

      <Show when={hostBanner()}>
        {(b) => (
          <div class="relative sy-chat-band">
            <div
              role="status"
              class="flex items-center gap-2 rounded-[var(--sy-radius-md)] bg-[var(--sy-amber-soft)] px-3 py-2 fs-12 text-[var(--sy-amber)]"
              data-testid="orchestrator-host-banner"
            >
              <Icon name="alert" size={13} />
              <span class="flex-1">{b()}</span>
            </div>
          </div>
        )}
      </Show>

      <Show when={bannerError()}>
        {(err) => (
          <div class="relative sy-chat-band">
            <div
              role="alert"
              class="flex items-center gap-2 rounded-[var(--sy-radius-md)] bg-[var(--sy-red-soft)] px-3 py-2 fs-12 text-[var(--sy-red)]"
            >
              <Icon name="alert" size={13} />
              <span class="flex-1">{err()}</span>
              <button
                type="button"
                class="sy-icon-btn sy-icon-btn-sm"
                aria-label="Dismiss"
                onClick={clearErrors}
              >
                <Icon name="close" size={11} />
              </button>
            </div>
          </div>
        )}
      </Show>

      <div class="relative sy-chat-band pb-3 pt-2 shrink-0">
        <Show when={active()}>
          {(a) => (
            <Show
              when={isReleased()}
              fallback={
                <>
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
                  <SessionLinks items={items()} source={{ scope: 'chats', id: a().id }} />
                  <BackgroundJobs
                    activity={app.activity.forChat(a().id)}
                    sessionKind="chat"
                    sessionId={a().id}
                  />
                </>
              }
            >
              <ReleasedBanner
                chatId={a().id}
                sessionId={a().agent_session_id || ''}
                cwd={a().cwd || ''}
              />
            </Show>
          )}
        </Show>

        <Show when={!isReleased()}>
          <ChatComposer
            accounts={composerAccounts()}
            selection={selection()}
            onSelectionChange={setSelection}
            mode={isApiChat() ? 'api' : 'agent'}
            busy={busy()}
            contextLocked={!!active()}
            scopeMode={isOrchestrator()}
            scope={scope()}
            onScopeChange={(next) => void onScopeChange(next)}
            workFolder={workFolder()}
            onWorkFolderChange={(f) => void onWorkFolderChange(f)}
            sessionId={app.orchestrator.activeSessionId()}
            approvalNote={
              active()
                ? 'Changes apply live when the agent supports it, otherwise from the next turn.'
                : ''
            }
            blockedReason={
              creating()
                ? 'Starting the chat…'
                : status() === 'suspended'
                  ? 'Suspended: resume the chat to continue'
                  : ''
            }
            commands={slashCommands()}
            onSubmit={(msg) => void submit(msg)}
            onCommand={(inv) => void onSlashCommand(inv)}
            onStop={stopTurn}
            onControlChange={onControlChange}
            onRefreshAccounts={() => void app.agentAccounts.refresh()}
            onShowRelogin={showRelogin}
            handleRef={(h) => {
              composerHandle = h;
            }}
          />
        </Show>
      </div>
    </div>
  );
}

export default ChatView;
