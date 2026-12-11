import { Portal } from '@solidjs/web';
import {
  For,
  Show,
  createEffect,
  createMemo,
  createSignal,
  createUniqueId,
  onSettled,
  untrack,
} from 'solid-js';
import { useApp } from '../../../core/app-context';
import type { AgentAccount, AgentApprovalMode } from '../../../core/models/agent-chat.models';
import {
  accountHealth,
  bindingWindow,
  formatCountdown,
  formatResetTime,
  substituteAccounts,
  windowName,
} from '../../../core/models/agent-usage';
import type { FSEntry } from '../../../core/models/syre.models';
import { formatBytes } from '../../../shared/format-bytes';
import { Icon } from '../../../shared/Icon';
import { ALL_MACHINES, type MachineTarget } from '../../../shared/machines/machine-target';
import { Tooltip } from '../../../shared/Tooltip';
import { AccountPicker } from './AccountPicker';
import { ApprovalPicker } from './ApprovalPicker';
import {
  type AtMentionOption,
  applyMentionReplacement,
  atMentionAtCursor,
  buildRemoteFSQuery,
  filterMentionWorkers,
  formatFSEntryOption,
  formatWorkerOption,
  parseAtMention,
} from './at-mentions';
import {
  type ComposerSelection,
  findModel,
  normalizeSelection,
  selectModel,
} from './composer-logic';
import { ContextBar, type ContextChange } from './ContextBar';
import { ModelPicker } from './ModelPicker';
import {
  clipboardTableToMarkdown,
  extractClipboardFiles,
  isImageFile,
  withNormalizedPastedName,
} from './paste-utils';
import {
  type SlashCommandDef,
  type SlashCommandInvocation,
  filterSlashCommands,
  parseSlashCommand,
  slashQueryFromDraft,
} from './slash-commands';
import {
  type SpeechRecognitionLike,
  joinDictation,
  speechErrorMessage,
  speechRecognitionCtor,
  transcriptOf,
} from './speech-dictation';

export interface UploadedAttachment {
  filename: string;
  remotePath: string;
  size: number;
  workerId: string;
  isImage?: boolean;
  previewUrl?: string;
  mediaType?: string;
}

export interface ComposerSubmit {
  text: string;
  attachments: UploadedAttachment[];
}

export interface ChatComposerHandle {
  focus: () => void;
  clear: () => void;
  setDraft: (text: string) => void;
  showNotice: (text: string) => void;
  selectedAccount: () => AgentAccount | null;
  chooseModel: (id: string) => void;
  chooseEffort: (id: string) => void;
  chooseApproval: (mode: AgentApprovalMode) => void;
  approvalFixed: () => string;
}

function draftKey(sessionId: string): string {
  return `syre.draft.${sessionId || 'new'}`;
}

function saveDraft(sessionId: string, text: string): void {
  try {
    if (text) sessionStorage.setItem(draftKey(sessionId), text);
    else sessionStorage.removeItem(draftKey(sessionId));
  } catch {
    // storage unavailable
  }
}

function loadDraft(sessionId: string): string {
  try {
    return sessionStorage.getItem(draftKey(sessionId)) ?? '';
  } catch {
    return '';
  }
}

export interface ChatComposerProps {
  accounts?: readonly AgentAccount[];
  selection: ComposerSelection;
  onSelectionChange: (next: ComposerSelection) => void;
  mode?: 'agent' | 'api';
  /** A turn is running: the send button becomes Stop. */
  busy?: boolean;
  contextLocked?: boolean;
  /** The machine · folder · branch line. Default: true. */
  showContext?: boolean;
  /** An Orchestrator chat: the machine chip picks where its work may go. */
  scopeMode?: boolean;
  scope?: MachineTarget;
  onScopeChange?: (scope: MachineTarget) => void;
  /** An Orchestrator chat across machines: its workspace folder. */
  workFolder?: string;
  onWorkFolderChange?: (folder: string) => void;
  /** Shown under the approval list, e.g. "Applies from the next turn". */
  approvalNote?: string;
  sessionId?: string;
  /** Keep unsent text in sessionStorage across reloads and tab switches. Default: true. */
  persistDraft?: boolean;
  placeholder?: string;
  blockedReason?: string;
  /** Session dispatch: an empty prompt starts an interactive session. */
  allowEmpty?: boolean;
  /** Accessible name and tooltip of the send button. */
  sendLabel?: string;
  /** Hide the round send button when the host provides its own primary action. */
  hideSend?: boolean;
  allowAttachments?: boolean;
  /** Mark the textarea as the initial focus target when hosted inside a modal dialog. */
  dialogFocus?: boolean;
  /** Slash commands available in this composer. */
  commands?: readonly SlashCommandDef[];
  onSubmit?: (submit: ComposerSubmit) => void;
  onCommand?: (inv: SlashCommandInvocation) => void;
  onStop?: () => void;
  /** Only the fields the user changed (for live chat.control on existing chats). */
  onControlChange?: (change: Partial<ComposerSelection>) => void;
  onRefreshAccounts?: () => void;
  onShowRelogin?: (account: AgentAccount) => void;
  handleRef?: (handle: ChatComposerHandle) => void;
}

/**
 * The chat composer: one roomy container with the prompt on top, `@`-mentions,
 * `/`-commands, attachments/paste/drag-drop, dictation, and a control row
 * (attach, approval chip, account chip, model·effort, mic, send/stop); plus
 * a quiet context bar underneath.
 */
export function ChatComposer(props: ChatComposerProps) {
  const app = useApp();
  const inputId = `sy-composer-${createUniqueId()}`;
  const speechSupported = !!speechRecognitionCtor();

  let textareaEl: HTMLTextAreaElement | undefined;
  let fileInputEl: HTMLInputElement | undefined;

  const accounts = () => props.accounts ?? [];
  const mode = () => props.mode ?? 'agent';
  const busy = () => !!props.busy;
  const showContext = () => props.showContext ?? true;
  const sessionId = () => props.sessionId ?? '';
  const persistDraft = () => props.persistDraft ?? true;
  const placeholder = () =>
    props.placeholder ?? 'Ask anything, @ to mention files, / for commands';
  const sendLabel = () => props.sendLabel ?? 'Send message';
  const allowAttachments = () => props.allowAttachments ?? true;
  const commands = () => props.commands ?? [];

  const [draft, setDraftSignal] = createSignal('');
  const [attachments, setAttachments] = createSignal<UploadedAttachment[]>([]);
  const [previewImage, setPreviewImage] = createSignal<{ url: string; label: string } | null>(null);
  const [uploadingCount, setUploadingCount] = createSignal(0);
  const [uploadError, setUploadError] = createSignal('');
  const [dragOver, setDragOver] = createSignal(false);
  const [commandNotice, setCommandNotice] = createSignal('');

  const [dictating, setDictating] = createSignal(false);
  const [speechError, setSpeechError] = createSignal('');
  let recognition: SpeechRecognitionLike | null = null;
  let dictationBase = '';
  let plainPasteUntil = 0;
  let lastDragOverAt = 0;

  const [slashIndex, setSlashIndex] = createSignal(0);
  const [slashDismissedFor, setSlashDismissedFor] = createSignal<string | null>(null);

  const [caret, setCaret] = createSignal(0);
  const [mentionIndex, setMentionIndex] = createSignal(0);
  const [mentionDismissedFor, setMentionDismissedFor] = createSignal<string | null>(null);
  const [mentionEntries, setMentionEntries] = createSignal<FSEntry[]>([]);
  const [mentionLoading, setMentionLoading] = createSignal(false);
  const [mentionError, setMentionError] = createSignal('');
  let mentionSeq = 0;
  let prevSessionId: string | null = null;

  const slashMatches = createMemo<SlashCommandDef[]>(() => {
    const cmds = commands();
    if (cmds.length === 0) return [];
    const text = draft();
    if (slashDismissedFor() === text) return [];
    const q = slashQueryFromDraft(text);
    if (q === null) return [];
    return filterSlashCommands(cmds, q);
  });
  const slashMenuOpen = createMemo(() => slashMatches().length > 0);
  const activeSlashIndex = createMemo(() => {
    const len = slashMatches().length;
    return len === 0 ? 0 : Math.min(slashIndex(), len - 1);
  });

  const activeMention = createMemo(() => {
    if (slashMenuOpen()) return null;
    const tok = atMentionAtCursor(draft(), caret());
    if (!tok) return null;
    if (mentionDismissedFor() === tok.token) return null;
    return tok;
  });
  const parsedMention = createMemo(() => {
    const tok = activeMention();
    return tok ? parseAtMention(tok.token, app.fleet.workers()) : null;
  });
  const mentionOptions = createMemo<AtMentionOption[]>(() => {
    const parsed = parsedMention();
    if (!parsed) return [];
    const out: AtMentionOption[] = [];
    if (parsed.kind === 'general') {
      for (const w of filterMentionWorkers(app.fleet.workers(), parsed.query).slice(0, 8)) {
        out.push(formatWorkerOption(w));
      }
    }
    for (const entry of mentionEntries()) {
      out.push(formatFSEntryOption(entry, parsed));
    }
    return out;
  });
  const mentionStatusText = createMemo(() => {
    const parsed = parsedMention();
    if (!parsed) return '';
    if (parsed.kind === 'remote-path') {
      if (!parsed.worker) return `No fleet machine named "${parsed.host}"`;
      if (parsed.worker.status !== 'online') return `${parsed.worker.name} is offline`;
    }
    if (mentionError()) return mentionError();
    if (!mentionLoading() && mentionOptions().length === 0) return 'No matching machines or files';
    return '';
  });
  const mentionMenuOpen = createMemo(() => {
    const tok = activeMention();
    if (!tok) return false;
    return mentionOptions().length > 0 || mentionLoading() || !!mentionStatusText();
  });
  const activeMentionIndex = createMemo(() => {
    const len = mentionOptions().length;
    return len === 0 ? 0 : Math.min(mentionIndex(), len - 1);
  });

  const selectedAccount = createMemo(
    () => accounts().find((a) => a.id === props.selection.accountId) ?? null,
  );
  const models = createMemo(() => selectedAccount()?.models ?? []);
  const approvalModes = createMemo(() => selectedAccount()?.approval_modes ?? []);
  const machineLabel = createMemo(
    () => app.fleet.workersById()[props.selection.workerId]?.name || 'the machine',
  );
  const isLocalWorker = createMemo(() => {
    const w = app.fleet.workersById()[props.selection.workerId];
    if (!w) return false;
    return (
      w.tags?.['local'] === 'true' ||
      w.name?.toLowerCase() === 'localhost' ||
      w.host_group?.toLowerCase() === 'localhost'
    );
  });

  const warning = createMemo<{
    kind: 'logged_out' | 'exhausted';
    text: string;
    alternative: AgentAccount | null;
  } | null>(() => {
    const a = selectedAccount();
    if (!a || mode() !== 'agent') return null;
    const health = accountHealth(a);
    const alt = substituteAccounts(a, accounts())[0] ?? null;
    if (health === 'logged_out') {
      return {
        kind: 'logged_out',
        text: `${a.label} needs you to sign in again.`,
        alternative: alt,
      };
    }
    if (health === 'exhausted') {
      const w = bindingWindow(a.usage);
      const name = windowName(w?.window);
      const until = formatResetTime(w?.resets_at);
      const countdown = formatCountdown(w?.resets_at);
      let text = `${a.label} is out of ${name ? `${name} ` : ''}usage`;
      if (until)
        text += ` until ${until}${countdown && countdown !== 'soon' ? ` (${countdown})` : ''}`;
      text += alt
        ? '. Your next message runs on another account that has usage left.'
        : '. You can still send; it will likely be rejected.';
      return { kind: 'exhausted', text, alternative: alt };
    }
    return null;
  });

  const sendBlockedReason = createMemo(() => {
    if (props.blockedReason) return props.blockedReason;
    if (uploadingCount() > 0) return 'Waiting for uploads';
    if (mode() === 'agent') {
      const a = selectedAccount();
      if (!a) return 'Choose an agent account';
      if (accountHealth(a) === 'logged_out') return `${a.label} is signed out`;
    }
    return '';
  });

  const canSend = createMemo(
    () =>
      !sendBlockedReason() &&
      (!!props.allowEmpty || draft().trim().length > 0 || attachments().length > 0),
  );

  const revokeUrl = (url: string) => {
    try {
      if (typeof URL !== 'undefined' && typeof URL.revokeObjectURL === 'function') {
        URL.revokeObjectURL(url);
      }
    } catch {
      // ignore
    }
  };

  const revokePreviewUrls = (list: UploadedAttachment[]) => {
    for (const a of list) {
      if (a.previewUrl) revokeUrl(a.previewUrl);
    }
  };

  const syncTextareaHeight = () => {
    const el = textareaEl;
    if (!el) return;
    if (!el.value) {
      el.style.height = '';
      return;
    }
    el.style.height = 'auto';
    el.style.height = `${Math.min(el.scrollHeight, window.innerHeight * 0.4)}px`;
  };

  const setDraftText = (text: string) => {
    setDraftSignal(text);
    setCaret(text.length);
    const el = textareaEl;
    if (el) {
      el.value = text;
      syncTextareaHeight();
    }
  };

  const focus = () => {
    const el = textareaEl;
    if (!el) return;
    el.focus();
    const end = el.value.length;
    el.setSelectionRange?.(end, end);
  };

  const endDictation = () => {
    recognition = null;
    setDictating(false);
  };

  const cancelDictationKeepText = () => {
    const rec = recognition;
    endDictation();
    rec?.abort();
  };

  const cancelDictation = () => {
    const rec = recognition;
    if (!rec) return;
    endDictation();
    rec.abort();
    setDictatedText(dictationBase);
  };

  /** Dictation writes the draft like typing does, so it is kept across switches and reloads. */
  const setDictatedText = (text: string) => {
    setDraftText(text);
    if (persistDraft()) saveDraft(untrack(() => sessionId()), text);
  };

  const resetTransientState = () => {
    if (recognition) {
      const rec = recognition;
      endDictation();
      rec.abort();
    }
    setSpeechError('');
    revokePreviewUrls(untrack(() => attachments()));
    setAttachments([]);
    setPreviewImage(null);
    setUploadError('');
    setDragOver(false);
    setCommandNotice('');
    setSlashIndex(0);
    setSlashDismissedFor(null);
    mentionSeq++;
    setMentionIndex(0);
    setMentionDismissedFor(null);
    setMentionEntries([]);
    setMentionLoading(false);
    setMentionError('');
  };

  const clear = () => {
    setDraftSignal('');
    if (persistDraft()) saveDraft(sessionId(), '');
    revokePreviewUrls(untrack(() => attachments()));
    setAttachments([]);
    setPreviewImage(null);
    setUploadError('');
    if (textareaEl) {
      textareaEl.value = '';
      textareaEl.style.height = '';
    }
  };

  const setDraft = (text: string) => {
    setDraftText(text);
    if (persistDraft()) saveDraft(sessionId(), text);
    focus();
  };

  const showNotice = (text: string) => {
    setCommandNotice(text);
  };

  const chooseAccount = (a: AgentAccount) => {
    const next = normalizeSelection(props.selection, a);
    props.onSelectionChange(next);
    props.onControlChange?.({
      accountId: a.id,
      model: next.model,
      effort: next.effort,
      approvalMode: next.approvalMode,
    });
  };

  const chooseApproval = (m: AgentApprovalMode) => {
    props.onSelectionChange({ ...props.selection, approvalMode: m.id });
    props.onControlChange?.({ approvalMode: m.id });
  };

  const chooseModel = (id: string) => {
    const next = selectModel(props.selection, selectedAccount(), id);
    props.onSelectionChange(next);
    const change: Partial<ComposerSelection> = { model: next.model };
    if (next.effort) change.effort = next.effort;
    props.onControlChange?.(change);
  };

  const chooseEffort = (id: string) => {
    const model = findModel(selectedAccount(), props.selection.model);
    if (!model?.efforts?.some((e) => e.id === id)) return;
    props.onSelectionChange({ ...props.selection, effort: id });
    props.onControlChange?.({ effort: id });
  };

  const onContextChange = (c: ContextChange) => {
    const s = props.selection;
    props.onSelectionChange({
      ...s,
      workerId: c.workerId ?? s.workerId,
      cwd: c.cwd ?? s.cwd,
      branch: c.branch ?? (c.cwd !== undefined ? '' : s.branch),
    });
  };

  const insertAtCursor = (inserted: string) => {
    const el = textareaEl;
    const cur = untrack(() => draft());
    const start = el?.selectionStart ?? cur.length;
    const end = el?.selectionEnd ?? start;
    const next = cur.slice(0, start) + inserted + cur.slice(end);
    const nextCaret = start + inserted.length;
    setDraftSignal(next);
    setCaret(nextCaret);
    if (persistDraft()) saveDraft(sessionId(), next);
    if (el) {
      el.value = next;
      el.style.height = 'auto';
      el.style.height = `${Math.min(el.scrollHeight, window.innerHeight * 0.4)}px`;
      el.setSelectionRange(nextCaret, nextCaret);
    }
  };

  const insertLocalPathMentions = (paths: string[]) => {
    const formatted = paths.map((p) => (/\s/.test(p) ? `@"${p}"` : `@${p}`)).join(' ');
    if (!formatted) return;
    const cur = untrack(() => draft());
    const start = textareaEl?.selectionStart ?? cur.length;
    const needsLeadSpace = start > 0 && !/\s/.test(cur[start - 1]);
    insertAtCursor(`${needsLeadSpace ? ' ' : ''}${formatted} `);
  };

  // Expose imperative handle + cleanup
  onSettled(() => {
    props.handleRef?.({
      focus,
      clear,
      setDraft,
      showNotice,
      selectedAccount: () => untrack(() => selectedAccount()),
      chooseModel,
      chooseEffort,
      chooseApproval,
      approvalFixed: () =>
        untrack(() => props.scopeMode)
          ? "The Orchestrator has no approval mode: it acts through Syre's tools only."
          : '',
    });
    return () => {
      recognition?.abort();
      revokePreviewUrls(untrack(() => attachments()));
    };
  });

  // Native desktop file drops for local workers
  createEffect(
    () => ({
      allow: allowAttachments(),
      local: isLocalWorker(),
      sid: sessionId(),
      persist: persistDraft(),
    }),
    ({ allow, local, sid, persist }) => {
      if (!allow || !app.host.isDesktopApp || !local) return;
      const handleNativeDrop = (paths: string[]) => {
        if (Date.now() - lastDragOverAt > 1500) return;
        setDragOver(false);
        app.host.consumeRecentFileDrop();
        const formatted = paths.map((p) => (/\s/.test(p) ? `@"${p}"` : `@${p}`)).join(' ');
        if (!formatted) return;
        const cur = untrack(() => draft());
        const el = textareaEl;
        const start = el?.selectionStart ?? cur.length;
        const end = el?.selectionEnd ?? start;
        const needsLeadSpace = start > 0 && !/\s/.test(cur[start - 1]);
        const inserted = `${needsLeadSpace ? ' ' : ''}${formatted} `;
        const next = cur.slice(0, start) + inserted + cur.slice(end);
        const nextCaret = start + inserted.length;
        setDraftSignal(next);
        setCaret(nextCaret);
        if (persist) saveDraft(sid, next);
        if (el) {
          el.value = next;
          el.style.height = 'auto';
          el.style.height = `${Math.min(el.scrollHeight, window.innerHeight * 0.4)}px`;
          el.setSelectionRange(nextCaret, nextCaret);
        }
      };
      return app.host.onFileDrop(handleNativeDrop);
    },
  );

  // Draft persistence across session switches and page reloads
  createEffect(
    () => ({ id: sessionId(), persist: persistDraft() }),
    ({ id, persist }) => {
      const switched = prevSessionId !== null && prevSessionId !== id;
      prevSessionId = id;
      if (switched) {
        resetTransientState();
        const kept = persist ? loadDraft(id) : '';
        setDraftText(kept);
        queueMicrotask(() => {
          if (sessionId() === id) syncTextareaHeight();
        });
        return;
      }
      if (!persist || untrack(() => draft())) return;
      const kept = loadDraft(id);
      if (kept) {
        queueMicrotask(() => {
          if (sessionId() === id && !untrack(() => draft())) setDraftText(kept);
        });
      }
    },
  );

  // Live file/directory type-ahead for @mentions
  createEffect(
    () => ({
      parsed: parsedMention(),
      workerId: props.selection.workerId,
      cwd: props.selection.cwd,
    }),
    ({ parsed, workerId, cwd }) => {
      if (!parsed) {
        mentionSeq++;
        setMentionEntries([]);
        setMentionLoading(false);
        setMentionError('');
        return;
      }
      const query = buildRemoteFSQuery(parsed, workerId, cwd);
      if (!query || typeof app.api.listRemoteFS !== 'function') {
        mentionSeq++;
        setMentionEntries([]);
        setMentionLoading(false);
        setMentionError('');
        return;
      }
      const seq = ++mentionSeq;
      setMentionLoading(true);
      setMentionError('');
      const timer = setTimeout(() => {
        app.api
          .listRemoteFS({ ...query, dirsOnly: false })
          .then((res) => {
            if (seq !== mentionSeq) return;
            setMentionLoading(false);
            if (res.error) {
              setMentionError(res.error);
              setMentionEntries([]);
              return;
            }
            const sorted = [...(res.entries ?? [])].sort(
              (a, b) => Number(b.is_dir) - Number(a.is_dir) || a.name.localeCompare(b.name),
            );
            setMentionEntries(sorted.slice(0, 25));
          })
          .catch(() => {
            if (seq !== mentionSeq) return;
            setMentionLoading(false);
            setMentionEntries([]);
          });
      }, 90);
      return () => clearTimeout(timer);
    },
  );

  const toggleDictation = () => {
    if (dictating()) {
      const rec = recognition;
      if (!rec) return;
      rec.stop();
      setDictating(false);
      return;
    }
    const Ctor = speechRecognitionCtor();
    if (!Ctor || recognition) return;
    setSpeechError('');
    dictationBase = untrack(() => draft());
    const rec = new Ctor();
    rec.continuous = true;
    rec.interimResults = true;
    rec.lang = typeof navigator !== 'undefined' ? navigator.language || 'en-US' : 'en-US';
    rec.onresult = (ev) => {
      if (recognition !== rec) return;
      const { final, interim } = transcriptOf(ev);
      setDictatedText(joinDictation(dictationBase, final + interim));
    };
    rec.onerror = (ev) => {
      const msg = speechErrorMessage(ev.error);
      if (msg) setSpeechError(msg);
    };
    rec.onend = () => {
      if (recognition === rec) endDictation();
    };
    recognition = rec;
    setDictating(true);
    try {
      rec.start();
    } catch {
      endDictation();
      setSpeechError('Dictation could not start.');
    }
  };

  const onEscape = (ev: KeyboardEvent) => {
    if (ev.key !== 'Escape') return;
    if (previewImage()) {
      ev.preventDefault();
      ev.stopPropagation();
      setPreviewImage(null);
      return;
    }
    if (slashMenuOpen()) {
      ev.preventDefault();
      ev.stopPropagation();
      setSlashDismissedFor(draft());
      return;
    }
    if (mentionMenuOpen()) {
      ev.preventDefault();
      ev.stopPropagation();
      const tok = activeMention();
      if (tok) setMentionDismissedFor(tok.token);
      return;
    }
    if (!recognition) return;
    ev.preventDefault();
    ev.stopPropagation();
    cancelDictation();
  };

  const pickMention = (opt: AtMentionOption) => {
    const tok = activeMention();
    if (!tok) return;
    const { draft: nextDraft, caret: nextCaret } = applyMentionReplacement(
      draft(),
      tok,
      opt.insertText,
    );
    setDraftSignal(nextDraft);
    setCaret(nextCaret);
    setMentionIndex(0);
    setMentionDismissedFor(null);
    if (persistDraft()) saveDraft(sessionId(), nextDraft);
    const el = textareaEl;
    if (el) {
      el.value = nextDraft;
      el.style.height = 'auto';
      el.style.height = `${Math.min(el.scrollHeight, window.innerHeight * 0.4)}px`;
      el.focus();
      el.setSelectionRange(nextCaret, nextCaret);
    }
  };

  const pickSlashCommand = (cmd: SlashCommandDef) => {
    if (busy() && !cmd.allowWhileBusy) {
      showNotice(`/${cmd.name} can't run while a turn is in progress. Use /stop first.`);
      return;
    }
    if (recognition) cancelDictationKeepText();
    setCommandNotice('');
    clear();
    props.onCommand?.({ name: cmd.name, args: '', raw: `/${cmd.name}` });
    focus();
  };

  const completeSlashCommand = (cmd: SlashCommandDef) => {
    const next = `/${cmd.name}${cmd.argHint ? ' ' : ''}`;
    setDraftText(next);
    if (persistDraft()) saveDraft(sessionId(), next);
    setSlashIndex(0);
    focus();
  };

  const submit = () => {
    const text = draft().trim();
    const inv = parseSlashCommand(text, commands());
    if (inv) {
      const cmd = commands().find((c) => c.name === inv.name);
      if (busy() && !cmd?.allowWhileBusy) {
        showNotice(`/${inv.name} can't run while a turn is in progress. Use /stop first.`);
        return;
      }
      if (recognition) cancelDictationKeepText();
      setCommandNotice('');
      clear();
      props.onCommand?.(inv);
      return;
    }
    if (!canSend() || busy()) return;
    if (recognition) cancelDictationKeepText();
    setCommandNotice('');
    props.onSubmit?.({ text, attachments: attachments() });
  };

  const onInput = (ev: InputEvent & { currentTarget: HTMLTextAreaElement }) => {
    const el = ev.currentTarget;
    setDraftSignal(el.value);
    setCaret(el.selectionStart ?? el.value.length);
    setSlashIndex(0);
    setMentionIndex(0);
    if (slashDismissedFor() !== null && slashDismissedFor() !== el.value) {
      setSlashDismissedFor(null);
    }
    const tok = atMentionAtCursor(el.value, el.selectionStart ?? el.value.length);
    if (mentionDismissedFor() !== null && mentionDismissedFor() !== tok?.token) {
      setMentionDismissedFor(null);
    }
    if (persistDraft()) saveDraft(sessionId(), el.value);
    syncTextareaHeight();
  };

  const onKeyDown = (ev: KeyboardEvent) => {
    if ((ev.ctrlKey || ev.metaKey) && ev.shiftKey && ev.key.toLowerCase() === 'v') {
      plainPasteUntil = Date.now() + 500;
    }
    if (slashMenuOpen()) {
      const matches = slashMatches();
      if (ev.key === 'ArrowDown') {
        ev.preventDefault();
        setSlashIndex((activeSlashIndex() + 1) % matches.length);
        return;
      }
      if (ev.key === 'ArrowUp') {
        ev.preventDefault();
        setSlashIndex((activeSlashIndex() - 1 + matches.length) % matches.length);
        return;
      }
      if (ev.key === 'Tab') {
        ev.preventDefault();
        const chosen = matches[activeSlashIndex()];
        if (chosen) completeSlashCommand(chosen);
        return;
      }
      if (ev.key === 'Enter' && !ev.shiftKey && !ev.isComposing) {
        ev.preventDefault();
        const chosen = matches[activeSlashIndex()];
        if (chosen) pickSlashCommand(chosen);
        return;
      }
    }
    if (mentionMenuOpen() && mentionOptions().length > 0) {
      const opts = mentionOptions();
      if (ev.key === 'ArrowDown') {
        ev.preventDefault();
        setMentionIndex((activeMentionIndex() + 1) % opts.length);
        return;
      }
      if (ev.key === 'ArrowUp') {
        ev.preventDefault();
        setMentionIndex((activeMentionIndex() - 1 + opts.length) % opts.length);
        return;
      }
      if (ev.key === 'Tab' || (ev.key === 'Enter' && !ev.shiftKey && !ev.isComposing)) {
        ev.preventDefault();
        const chosen = opts[activeMentionIndex()];
        if (chosen) pickMention(chosen);
        return;
      }
    }
    if (ev.key === 'Enter' && !ev.shiftKey && !ev.isComposing) {
      ev.preventDefault();
      submit();
    }
  };

  const uploadFiles = async (files: File[]) => {
    const originSessionId = sessionId();
    setUploadError('');
    setUploadingCount((n) => n + files.length);
    for (const file of files) {
      const localImage = isImageFile(file);
      const previewUrl =
        localImage && typeof URL !== 'undefined' && typeof URL.createObjectURL === 'function'
          ? URL.createObjectURL(file)
          : undefined;
      try {
        const res = await app.api.uploadAttachment(file, {
          workerId: props.selection.workerId || undefined,
          sessionId: originSessionId || undefined,
        });
        if (sessionId() !== originSessionId) {
          if (previewUrl) revokeUrl(previewUrl);
          continue;
        }
        const isImg = Boolean(res.is_image ?? localImage);
        if (!isImg && previewUrl) revokeUrl(previewUrl);
        setAttachments((l) => [
          ...l,
          {
            filename: res.filename || file.name,
            remotePath: res.remote_path,
            size: res.size || file.size,
            workerId: res.worker_id,
            isImage: isImg,
            previewUrl: isImg ? previewUrl : undefined,
            mediaType: res.media_type || (isImg ? file.type : undefined),
          },
        ]);
      } catch (err) {
        if (previewUrl) revokeUrl(previewUrl);
        if (sessionId() === originSessionId) {
          setUploadError(err instanceof Error ? err.message : `Upload failed for ${file.name}`);
        }
      } finally {
        setUploadingCount((n) => Math.max(0, n - 1));
      }
    }
  };

  const removeAttachment = (path: string) => {
    const removed = attachments().filter((a) => a.remotePath === path);
    revokePreviewUrls(removed);
    setAttachments((l) => l.filter((a) => a.remotePath !== path));
  };

  const onPaste = (ev: ClipboardEvent) => {
    const dt = ev.clipboardData;
    if (!dt) return;
    const files = allowAttachments() ? extractClipboardFiles(dt) : [];
    const plain = dt.getData('text/plain') || '';
    const html = dt.getData('text/html') || '';

    if (files.length > 0) {
      const hasImages = files.some((f) => isImageFile(f));
      const trimmedPlain = plain.trim();
      const plainIsOnlyFilename =
        !trimmedPlain || files.some((f) => f.name && trimmedPlain === f.name);
      if (hasImages || plainIsOnlyFilename) {
        ev.preventDefault();
        const now = new Date();
        void uploadFiles(files.map((f) => withNormalizedPastedName(f, now)));
        return;
      }
    }

    const bypass = Date.now() <= plainPasteUntil;
    plainPasteUntil = 0;
    if (bypass) return;

    const mdTable = clipboardTableToMarkdown(html, plain);
    if (mdTable) {
      ev.preventDefault();
      insertAtCursor(mdTable);
    }
  };

  const onFilesPicked = (ev: Event & { currentTarget: HTMLInputElement }) => {
    const input = ev.currentTarget;
    if (input.files?.length) {
      void uploadFiles(Array.from(input.files));
      input.value = '';
    }
  };

  const onDragOver = (ev: DragEvent) => {
    if (!allowAttachments()) return;
    ev.preventDefault();
    lastDragOverAt = Date.now();
    setDragOver(true);
  };

  const onDrop = (ev: DragEvent) => {
    ev.preventDefault();
    setDragOver(false);
    if (!allowAttachments()) return;
    if (app.host.isDesktopApp && isLocalWorker()) {
      const localPaths = app.host.consumeRecentFileDrop();
      if (localPaths?.length) {
        insertLocalPathMentions(localPaths);
        return;
      }
    }
    const files = ev.dataTransfer?.files;
    if (files?.length) void uploadFiles(Array.from(files));
  };

  const syncCaret = (ev: Event & { currentTarget: HTMLTextAreaElement }) => {
    setCaret(ev.currentTarget.selectionStart ?? ev.currentTarget.value.length);
  };

  return (
    <>
      <form
        class={[
          'relative rounded-[var(--sy-radius-xl)] transition-shadow',
          dragOver()
            ? 'bg-[var(--sy-focus-bg)]'
            : 'bg-[var(--sy-surface-1)] shadow-[var(--sy-shadow-composer)]',
        ]}
        onSubmit={(ev) => {
          ev.preventDefault();
          submit();
        }}
        onDragOver={onDragOver}
        onDragLeave={() => setDragOver(false)}
        onDrop={onDrop}
        onKeyDown={onEscape}
      >
        <Show when={slashMenuOpen()}>
          <div
            role="listbox"
            aria-label="Slash commands"
            data-testid="slash-menu"
            class="absolute bottom-full left-2 right-2 mb-1.5 z-20 rounded-[var(--sy-radius-lg)] bg-[var(--sy-surface-2)] border border-[var(--sy-hairline)] shadow-[var(--sy-shadow-composer)] py-1 max-h-60 overflow-y-auto"
          >
            <For each={slashMatches()} keyed={(cmd) => cmd.name}>
              {(cmd, i) => (
                <button
                  type="button"
                  role="option"
                  aria-selected={i() === activeSlashIndex() ? 'true' : 'false'}
                  data-slash-cmd={cmd().name}
                  class={[
                    'w-full flex items-center gap-2.5 px-3 py-1.5 text-left transition-colors',
                    { 'bg-[var(--sy-raised)]': i() === activeSlashIndex() },
                  ]}
                  onMouseEnter={() => setSlashIndex(i())}
                  onMouseDown={(ev) => ev.preventDefault()}
                  onClick={() => pickSlashCommand(cmd())}
                >
                  <span class="font-mono-ide fs-12 font-medium text-[var(--sy-text)] shrink-0">
                    /{cmd().name}
                  </span>
                  <Show when={cmd().argHint}>
                    {(hint) => (
                      <span class="font-mono-ide fs-11 text-[var(--sy-text-muted)] shrink-0">
                        {hint()}
                      </span>
                    )}
                  </Show>
                  <span class="fs-12 text-[var(--sy-text-secondary)] truncate flex-1">
                    {cmd().description}
                  </span>
                  <Show when={cmd().aliases?.length}>
                    <span class="hidden sm:inline font-mono-ide fs-10.5 text-[var(--sy-text-muted)] shrink-0">
                      /{(cmd().aliases ?? []).join(', /')}
                    </span>
                  </Show>
                </button>
              )}
            </For>
            <div class="px-3 pt-1 pb-0.5 fs-10.5 text-[var(--sy-text-muted)] border-t border-[var(--sy-hairline)] mt-1">
              Enter to run · Tab to insert · Esc to dismiss
            </div>
          </div>
        </Show>

        <Show when={mentionMenuOpen()}>
          <div
            role="listbox"
            aria-label="Machines and files"
            data-testid="mention-menu"
            class="absolute bottom-full left-2 right-2 mb-1.5 z-20 rounded-[var(--sy-radius-lg)] bg-[var(--sy-surface-2)] border border-[var(--sy-hairline)] shadow-[var(--sy-shadow-composer)] py-1 max-h-64 overflow-y-auto"
          >
            <For each={mentionOptions()} keyed={(opt) => opt.id}>
              {(opt, i) => (
                <button
                  type="button"
                  role="option"
                  aria-selected={i() === activeMentionIndex() ? 'true' : 'false'}
                  data-mention-id={opt().id}
                  class={[
                    'w-full flex items-center gap-2 px-3 py-1.5 text-left transition-colors',
                    {
                      'bg-[var(--sy-raised)]': i() === activeMentionIndex(),
                      'opacity-60': !!opt().offline,
                    },
                  ]}
                  onMouseEnter={() => setMentionIndex(i())}
                  onMouseDown={(ev) => ev.preventDefault()}
                  onClick={() => pickMention(opt())}
                >
                  <Icon
                    name={
                      opt().kind === 'machine'
                        ? 'server'
                        : opt().kind === 'dir'
                          ? 'folder'
                          : 'file'
                    }
                    size={12}
                    class="shrink-0 text-[var(--sy-text-muted)]"
                  />
                  <span class="font-mono-ide fs-12 font-medium text-[var(--sy-text)] shrink-0">
                    {opt().label}
                  </span>
                  <span class="fs-11.5 text-[var(--sy-text-muted)] truncate flex-1">
                    {opt().detail}
                  </span>
                </button>
              )}
            </For>
            <Show
              when={mentionLoading() && mentionOptions().length === 0}
              fallback={
                <Show when={mentionStatusText()}>
                  {(st) => (
                    <div
                      class="px-3 py-2 fs-11.5 text-[var(--sy-text-muted)]"
                      data-testid="mention-status"
                    >
                      {st()}
                    </div>
                  )}
                </Show>
              }
            >
              <div class="px-3 py-2 fs-11.5 text-[var(--sy-text-muted)]">Loading files…</div>
            </Show>
            <Show when={mentionOptions().length > 0}>
              <div class="px-3 pt-1 pb-0.5 fs-10.5 text-[var(--sy-text-muted)] border-t border-[var(--sy-hairline)] mt-1">
                Enter or Tab to insert · Esc to dismiss
              </div>
            </Show>
          </div>
        </Show>

        <Show when={dragOver()}>
          <div class="absolute inset-0 z-10 rounded-[var(--sy-radius-xl)] bg-[var(--sy-surface-1)]/95 flex items-center justify-center pointer-events-none">
            <span class="inline-flex items-center gap-2 fs-12.5 text-[var(--sy-blue)]">
              <Icon name="paperclip" size={14} />
              Drop files to attach them on {machineLabel()}
            </span>
          </div>
        </Show>

        <Show when={warning()}>
          {(w) => (
            <div
              class={[
                'flex flex-wrap items-center gap-2 mx-2 mt-2 rounded-[var(--sy-radius-lg)] px-3 py-2 fs-12',
                w().kind === 'logged_out'
                  ? 'bg-[var(--sy-red-soft)] text-[var(--sy-red)]'
                  : 'bg-[var(--sy-amber-soft)] text-[var(--sy-amber)]',
              ]}
              role="status"
              data-testid="composer-warning"
            >
              <Icon name={w().kind === 'logged_out' ? 'key' : 'clock'} size={13} />
              <span class="flex-1 min-w-[180px]">{w().text}</span>
              <Show when={w().alternative}>
                {(alt) => (
                  <button
                    type="button"
                    class="sy-btn sy-btn-sm sy-btn-soft"
                    data-testid="switch-account"
                    onClick={() => chooseAccount(alt())}
                  >
                    <Icon name={alt().agent} size={12} />
                    Use {alt().label}
                  </button>
                )}
              </Show>
              <Show when={w().kind === 'logged_out' && selectedAccount()}>
                {(acct) => (
                  <button
                    type="button"
                    class="sy-btn sy-btn-sm sy-btn-soft"
                    onClick={() => props.onShowRelogin?.(acct())}
                  >
                    How to sign in
                  </button>
                )}
              </Show>
            </div>
          )}
        </Show>

        <Show when={commandNotice()}>
          {(msg) => (
            <div
              role="status"
              class="flex items-start gap-2 mx-2 mt-2 rounded-[var(--sy-radius-lg)] bg-[var(--sy-surface-2)] px-3 py-2 fs-12 text-[var(--sy-text-secondary)]"
              data-testid="command-notice"
            >
              <span class="flex-1 whitespace-pre-wrap">{msg()}</span>
              <button
                type="button"
                class="sy-icon-btn sy-icon-btn-sm !w-[max(1.25rem,var(--sy-hit))] !h-[max(1.25rem,var(--sy-hit))]"
                aria-label="Dismiss"
                onClick={() => setCommandNotice('')}
              >
                <Icon name="close" size={10} />
              </button>
            </div>
          )}
        </Show>

        <Show when={speechError()}>
          {(err) => (
            <div
              role="alert"
              class="flex items-center gap-2 px-4 pt-3 fs-11.5 text-[var(--sy-red)]"
              data-testid="speech-error"
            >
              <Icon name="mic" size={12} />
              <span class="flex-1">{err()}</span>
              <button
                type="button"
                class="sy-icon-btn sy-icon-btn-sm !w-[max(1.25rem,var(--sy-hit))] !h-[max(1.25rem,var(--sy-hit))]"
                aria-label="Dismiss"
                onClick={() => setSpeechError('')}
              >
                <Icon name="close" size={10} />
              </button>
            </div>
          )}
        </Show>

        <Show when={attachments().length > 0 || uploadingCount() > 0 || !!uploadError()}>
          <div
            class="flex flex-wrap items-center gap-2 px-4 pt-3"
            data-testid="composer-attachments"
          >
            <For each={attachments()} keyed={(att) => att.remotePath}>
              {(att) => (
                <Show
                  when={att().isImage && att().previewUrl}
                  fallback={
                    <span
                      class="inline-flex items-center gap-1.5 rounded-full bg-[var(--sy-raised)] pl-2.5 pr-1 py-0.5 fs-11.5 text-[var(--sy-text)]"
                      data-testid="composer-file-chip"
                    >
                      <Icon name="paperclip" size={11} />
                      <Tooltip text={att().remotePath}>
                        <span class="max-w-[180px] truncate">{att().filename}</span>
                      </Tooltip>
                      <span class="font-mono-ide fs-10.5 text-[var(--sy-text-muted)]">
                        {formatBytes(att().size)}
                      </span>
                      <button
                        type="button"
                        class="sy-icon-btn sy-icon-btn-sm !w-[max(1.25rem,var(--sy-hit))] !h-[max(1.25rem,var(--sy-hit))]"
                        aria-label={`Remove ${att().filename}`}
                        onClick={() => removeAttachment(att().remotePath)}
                      >
                        <Icon name="close" size={10} />
                      </button>
                    </span>
                  }
                >
                  <div
                    class="group relative inline-flex items-center rounded-[var(--sy-radius-md)] border border-[var(--sy-hairline)] bg-[var(--sy-raised)] p-0.5"
                    data-testid="composer-image-thumb"
                  >
                    <Tooltip text={`${att().filename} (${formatBytes(att().size)})`}>
                      <button
                        type="button"
                        class="block h-14 w-14 overflow-hidden rounded-[calc(var(--sy-radius-md)-2px)] bg-[var(--sy-surface-well)] cursor-zoom-in sy-focusable"
                        aria-label={`Preview ${att().filename}`}
                        onClick={() =>
                          setPreviewImage({
                            url: att().previewUrl ?? '',
                            label: att().filename,
                          })
                        }
                      >
                        <img
                          src={att().previewUrl}
                          alt={att().filename}
                          class="h-full w-full object-cover"
                        />
                      </button>
                    </Tooltip>
                    <button
                      type="button"
                      class="absolute -top-1.5 -right-1.5 inline-flex h-5 w-5 items-center justify-center rounded-full bg-[var(--sy-surface-2)] border border-[var(--sy-hairline)] text-[var(--sy-text)] shadow-sm hover:bg-[var(--sy-raised)] cursor-pointer sy-focusable"
                      aria-label={`Remove ${att().filename}`}
                      onClick={() => removeAttachment(att().remotePath)}
                    >
                      <Icon name="close" size={10} />
                    </button>
                  </div>
                </Show>
              )}
            </For>
            <Show when={uploadingCount() > 0}>
              <span class="inline-flex items-center gap-1.5 fs-11.5 text-[var(--sy-text-secondary)]">
                <span class="sy-spinner" style={{ width: '10px', height: '10px' }} />
                Uploading {uploadingCount()}…
              </span>
            </Show>
            <Show when={uploadError()}>
              {(err) => (
                <span role="alert" class="fs-11.5 text-[var(--sy-red)]">
                  {err()}
                </span>
              )}
            </Show>
          </div>
        </Show>

        <Show when={previewImage()}>
          {(p) => (
            <Portal>
              <div
                class="fixed inset-0 z-50 flex items-center justify-center bg-black/80 p-6"
                role="dialog"
                aria-modal="true"
                aria-label={p().label}
                data-testid="composer-image-lightbox"
                onClick={() => setPreviewImage(null)}
              >
                <div
                  class="relative max-h-[90vh] max-w-[90vw]"
                  onClick={(ev) => ev.stopPropagation()}
                >
                  <button
                    type="button"
                    class="absolute -top-3 -right-3 inline-flex h-7 w-7 items-center justify-center rounded-full bg-[var(--sy-surface-2,#1c1d22)] border border-[var(--sy-hairline)] text-[var(--sy-text)] cursor-pointer sy-focusable"
                    aria-label="Close image preview"
                    onClick={() => setPreviewImage(null)}
                  >
                    <Icon name="close" size={12} />
                  </button>
                  <img
                    src={p().url}
                    alt={p().label}
                    class="block max-h-[85vh] max-w-[85vw] rounded-[var(--sy-radius-md)] object-contain bg-black/40"
                  />
                  <div class="mt-2 text-center font-mono-ide fs-11 text-[var(--sy-text-code)]">{p().label}</div>
                </div>
              </div>
            </Portal>
          )}
        </Show>

        <label class="sy-sr-only" for={inputId}>
          Message
        </label>
        <textarea
          ref={(el) => {
            textareaEl = el;
          }}
          id={inputId}
          rows={2}
          data-testid="composer-input"
          data-dialog-focus={props.dialogFocus ? '' : undefined}
          class="sy-chat-scale block w-full resize-none bg-transparent px-4 pt-3.5 pb-2 fs-13.5 leading-relaxed text-[var(--sy-text)] placeholder-[var(--sy-field-placeholder)] focus-visible:outline-none max-h-[40vh]"
          placeholder={placeholder()}
          value={draft()}
          onInput={onInput}
          onPaste={onPaste}
          onClick={syncCaret}
          onKeyUp={syncCaret}
          onKeyDown={onKeyDown}
        />

        <input
          ref={(el) => {
            fileInputEl = el;
          }}
          type="file"
          multiple
          class="hidden"
          tabindex={-1}
          aria-hidden="true"
          onChange={onFilesPicked}
        />

        <div class="flex flex-wrap items-center gap-1 px-2.5 pb-2.5 pt-0.5">
          <Show when={allowAttachments()}>
            <Tooltip text="Attach file">
              <button
                type="button"
                class="sy-icon-btn"
                aria-label="Attach file"
                onClick={() => fileInputEl?.click()}
              >
                <Icon name="plus" size={16} />
              </button>
            </Tooltip>
          </Show>

          <Show
            when={mode() === 'agent'}
            fallback={
              <span class="inline-flex items-center gap-1.5 px-2 fs-11.5 text-[var(--sy-text-muted)]">
                <Icon name="key" size={12} />
                API-key orchestrator
              </span>
            }
          >
            {/* The Orchestrator has no access mode to choose: it reads, and acts through
                Syre's tools alone (syred opens it in Ask and refuses its local tools). */}
            <Show
              when={!props.scopeMode}
              fallback={
                <span
                  class="inline-flex items-center gap-1.5 px-2 fs-11.5 text-[var(--sy-text-muted)]"
                  data-testid="orchestrator-access"
                  title="The Orchestrator reads files but runs and changes nothing itself: it acts through Syre's tools (commands on machines, dispatched work)."
                >
                  <Icon name="shield" size={12} />
                  Syre tools only
                </span>
              }
            >
              <ApprovalPicker
                modes={approvalModes()}
                selectedId={props.selection.approvalMode}
                note={props.approvalNote}
                onSelect={chooseApproval}
              />
            </Show>
          </Show>

          <span class="flex-1" />

          <Show when={mode() === 'agent'}>
            <AccountPicker
              accounts={accounts()}
              selectedId={props.selection.accountId}
              onSelect={chooseAccount}
              onRefresh={() => props.onRefreshAccounts?.()}
            />
            <ModelPicker
              models={models()}
              selectedId={props.selection.model}
              effort={props.selection.effort}
              onModelChange={chooseModel}
              onEffortChange={chooseEffort}
            />
          </Show>

          <Show when={speechSupported}>
            <Tooltip text={dictating() ? 'Stop dictation (Esc cancels)' : 'Dictate'}>
              <button
                type="button"
                class={['sy-icon-btn', { 'sy-mic-recording': dictating() }]}
                data-testid="mic-button"
                aria-pressed={dictating() ? 'true' : 'false'}
                aria-label={dictating() ? 'Stop dictation' : 'Dictate'}
                onClick={toggleDictation}
              >
                <Icon name="mic" size={15} />
              </button>
            </Tooltip>
            <span class="sy-sr-only" role="status" aria-live="polite">
              {dictating() ? 'Listening. Press Escape to cancel.' : ''}
            </span>
          </Show>

          <Show
            when={busy()}
            fallback={
              <Show when={!props.hideSend}>
                <Tooltip text={sendBlockedReason() || sendLabel()} triggerClass="ml-auto">
                  <button
                    type="submit"
                    class="sy-send-btn"
                    data-testid="send-button"
                    disabled={!canSend()}
                    aria-label={sendLabel()}
                  >
                    <Icon name="send-up" size={15} />
                  </button>
                </Tooltip>
              </Show>
            }
          >
            <Tooltip text="Stop" triggerClass="ml-auto">
              <button
                type="button"
                class="sy-send-btn"
                data-testid="stop-button"
                aria-label="Stop"
                onClick={() => props.onStop?.()}
              >
                <Icon name="stop" size={14} />
              </button>
            </Tooltip>
          </Show>
        </div>
      </form>

      <Show when={mode() === 'agent' && showContext()}>
        <ContextBar
          workerId={props.selection.workerId}
          cwd={props.selection.cwd}
          branch={props.selection.branch}
          locked={props.contextLocked}
          scopeMode={props.scopeMode}
          scope={props.scope ?? ALL_MACHINES}
          workFolder={props.workFolder}
          onChange={onContextChange}
          onScopeChange={(s) => props.onScopeChange?.(s)}
          onWorkFolderChange={(f) => props.onWorkFolderChange?.(f)}
        />
      </Show>
    </>
  );
}

export default ChatComposer;
