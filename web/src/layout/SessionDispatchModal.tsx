import { Show, createEffect, createMemo, createSignal } from 'solid-js';
import { useApp } from '../core/app-context';
import type { AgentAccount } from '../core/models/agent-chat.models';
import type { Repo, SessionKind, Worker } from '../core/models/syre.models';
import { ApiError } from '../core/services/api-client.service';
import { chatTitleFrom } from '../features/chat/ChatView';
import {
  ChatComposer,
  type ChatComposerHandle,
  type ComposerSubmit,
} from '../features/chat/composer/ChatComposer';
import {
  type ComposerSelection,
  emptySelection,
  findModel,
  normalizeSelection,
  pickDefaultAccount,
} from '../features/chat/composer/composer-logic';
import { reloginRequest } from '../features/chat/relogin.service';
import { Icon } from '../shared/Icon';
import { ModalDialog } from '../shared/ModalDialog';
import { Tooltip } from '../shared/Tooltip';
import {
  type PhoneScreen,
  type WorkContext,
  type WorkContextSelection,
  dispatchFields,
} from '../shared/work-context/work-context-logic';
import { WorkContextBar } from '../shared/work-context/WorkContextBar';
import { usePhoneSignal } from '../views/media';

/** What the session modal was opened for. */
export interface SessionDispatchRequest {
  kind: SessionKind;
  worker: Worker | null;
  repo?: Repo | null;
  /** What the entry point knows about the work (docs/design/work-context.md). */
  context?: Partial<WorkContext>;
}

export interface SessionDispatchModalProps {
  /** Controlled open state; defaults to `true` when conditionally rendered. */
  open?: boolean;
  request: SessionDispatchRequest;
  onClose: () => void;
  /** The new chat session's sid (or id), once it was created. */
  onStarted?: (chatRef: string) => void;
}

/**
 * New session dialog: starts an agent chat session using the shared chat composer
 * (account chip, model·effort, approval mode, machine · folder context bar).
 */
export function SessionDispatchModal(props: SessionDispatchModalProps) {
  const app = useApp();
  const phone = usePhoneSignal();

  let composerHandle: ChatComposerHandle | undefined;
  let composerWrapEl: HTMLDivElement | undefined;

  const [screen, setScreen] = createSignal<PhoneScreen>('final');
  const [selection, setSelection] = createSignal<ComposerSelection>(emptySelection());
  const [work, setWork] = createSignal<WorkContextSelection | null>(null);
  const [submitting, setSubmitting] = createSignal(false);
  const [error, setError] = createSignal('');

  /**
   * The issue the hub created for a new task whose session then failed to start: a
   * retry dispatches on it instead of creating another (SYR-177GB).
   */
  let createdIssue: { title: string; issueId: string } | null = null;
  let preferredAgent = '';
  let preferredModel = '';

  const onFinalScreen = createMemo(() => screen() === 'final');
  const phoneStep = createMemo(() => phone() && !onFinalScreen());

  const resolvedDefaults = createMemo(() =>
    app.fleet.resolveSessionDefaults(props.request.worker?.id || ''),
  );

  const defaultWorkerId = createMemo(() => resolvedDefaults().machine_id);

  const workContext = createMemo<Partial<WorkContext>>(() => {
    const { worker, repo, context } = props.request;
    return {
      ...(repo ? { projectId: repo.project_ids[0], repoIds: [repo.id] } : {}),
      ...(worker ? { workerId: worker.id } : {}),
      ...context,
    };
  });

  /** Every agent account on the chosen machine (the picker disables accounts without chat support). */
  const accounts = createMemo(() => app.agentAccounts.accountsFor(selection().workerId));
  const account = createMemo<AgentAccount | null>(
    () => accounts().find((a) => a.id === selection().accountId) ?? null,
  );

  function seed(sel: ComposerSelection, list: AgentAccount[]): ComposerSelection {
    if (list.length === 0) return sel;
    const picked = pickDefaultAccount(list, { agent: preferredAgent, off: app.subscriptions.offIds() });
    const withModel = findModel(picked, preferredModel)
      ? { ...sel, model: preferredModel }
      : sel;
    return normalizeSelection(withModel, picked);
  }

  // Initialize selection whenever the dispatch request changes.
  createEffect(
    () => props.request,
    (req) => {
      const resolved = app.fleet.resolveSessionDefaults(req.worker?.id || '');
      preferredAgent = resolved.agent;
      preferredModel = resolved.model;
      createdIssue = null;
      setError('');
      const initialWorkerId = req.context?.workerId || req.worker?.id || resolved.machine_id;
      const list = app.agentAccounts.accountsFor(initialWorkerId);
      setSelection(seed({ ...emptySelection(), workerId: initialWorkerId, cwd: '~' }, list));
    },
  );

  // Accounts arrive (or the machine changes): pick a valid account for that machine.
  createEffect(
    () => accounts(),
    (list) => {
      if (list.length === 0) return;
      const sel = selection();
      if (list.some((a) => a.id === sel.accountId)) return;
      setSelection(seed(sel, list));
    },
  );

  function onSelection(next: ComposerSelection): void {
    const prev = selection();
    if (next.workerId !== prev.workerId) {
      // Another machine: its own accounts (keep the agent if it has it there).
      const acct = account();
      if (acct) preferredAgent = acct.agent;
      setSelection(seed({ ...next, accountId: '' }, app.agentAccounts.accountsFor(next.workerId)));
      return;
    }
    setSelection(next);
  }

  /** The work context changed: its machine and folder drive the composer's accounts. */
  function onWorkContext(w: WorkContextSelection): void {
    setWork(w);
    const s = selection();
    const workerId = w.workerId || s.workerId;
    if (workerId === s.workerId && w.cwd === s.cwd && (w.branch ?? '') === s.branch) return;
    onSelection({ ...s, workerId, cwd: w.cwd, branch: w.branch ?? '' });
  }

  function showRelogin(a: AgentAccount): void {
    app.relogin.show(reloginRequest(a, app.subscriptions.loginFlows(a.agent)));
  }

  const canSubmit = createMemo(() => {
    if (!selection().cwd.trim()) return false;
    if (work()?.problem) return false;
    const a = account();
    return !!a && a.auth?.state !== 'logged_out' && a.chat_supported !== false;
  });

  /** The same new task again after a failed start: use the issue the hub already created. */
  function retryOnCreatedIssue(w: WorkContextSelection): WorkContextSelection {
    const c = createdIssue;
    if (!c || w.issueId || (w.newTaskTitle ?? '').trim() !== c.title) return w;
    return { ...w, issueId: c.issueId, newTaskTitle: undefined };
  }

  async function start(ev: ComposerSubmit): Promise<void> {
    const acct = account();
    if (submitting() || !canSubmit() || !acct) return;
    setSubmitting(true);
    setError('');
    const sel = selection();
    const workSel = retryOnCreatedIssue(
      work() ?? {
        repoIds: [],
        paths: [],
        checkout: false,
        kind: 'chat',
        cwd: sel.cwd,
        problem: '',
        workerId: sel.workerId,
      },
    );
    const where = dispatchFields(workSel);
    const prompt = ev.text.trim();
    const title = prompt ? chatTitleFrom(prompt) : workSel.newTaskTitle?.trim() || undefined;
    const titleSource =
      prompt && !workSel.newTaskTitle?.trim() && !where.issue_id ? 'prompt' : undefined;
    try {
      const chat = await app.agentChat.create(
        {
          title,
          title_source: titleSource,
          worker_id: sel.workerId || undefined,
          agent: acct.agent,
          account_id: acct.id,
          model: sel.model || undefined,
          effort: sel.effort || undefined,
          approval_mode: sel.approvalMode || undefined,
          cwd: where.repo_path || sel.cwd || '~',
          fleet_tools: false,
          project_id: where.project_id,
          issue_id: where.issue_id,
          repo_id: where.repo_id,
          branch: where.branch,
          use_checkout: where.use_checkout,
          new_task: where.new_task,
        },
        { select: false },
      );
      if (prompt) {
        app.agentChat.send(chat, prompt, []);
      }
      props.onStarted?.(chat.sid || chat.id);
      composerHandle?.clear();
      props.onClose();
    } catch (err) {
      const created = err instanceof ApiError ? err.details['issue_id'] : undefined;
      if (where.new_task && typeof created === 'string' && created) {
        createdIssue = { title: where.new_task.title, issueId: created };
      }
      setError(err instanceof Error ? err.message : 'Failed to start session');
    } finally {
      setSubmitting(false);
    }
  }

  /** The footer button sends the composer's prompt. */
  function submitFromFooter(): void {
    const input = composerWrapEl?.querySelector<HTMLTextAreaElement>('[data-testid="composer-input"]');
    const text = input?.value ?? '';
    void start({ text, attachments: [] });
  }

  return (
    <ModalDialog
      open={props.open ?? true}
      onOpenChange={(next) => {
        if (!next) props.onClose();
      }}
      labelledBy="session-dispatch-title"
      testId="session-dispatch-modal"
      panelClass="w-full max-w-3xl rounded-[var(--sy-radius-xl)] bg-[var(--sy-surface-2)] p-6 max-md:p-4 space-y-5"
    >
      <div data-dialog-header="" class="flex items-center gap-3 max-md:flex-wrap max-md:gap-y-2">
        <h2
          id="session-dispatch-title"
          class="m-0 fs-15 font-semibold text-[var(--sy-text)] whitespace-nowrap"
        >
          New session
        </h2>
        <span class="flex-1" />
        <Tooltip text="Close">
          <button
            type="button"
            class="sy-icon-btn"
            aria-label="Close dialog"
            onClick={() => props.onClose()}
          >
            <Icon name="close" size={15} />
          </button>
        </Tooltip>
      </div>

      <div data-testid="dispatch-work-context">
        <WorkContextBar
          class="block"
          context={workContext()}
          defaultWorkerId={defaultWorkerId()}
          kind="chat"
          onSelectionChange={onWorkContext}
          onScreenChange={setScreen}
        />
      </div>

      <div
        ref={(el) => {
          composerWrapEl = el;
        }}
        class="block"
        style={{ display: phoneStep() ? 'none' : undefined }}
        data-testid="dispatch-composer"
      >
        <ChatComposer
          accounts={accounts()}
          selection={selection()}
          onSelectionChange={onSelection}
          allowEmpty={true}
          allowAttachments={false}
          dialogFocus={!phoneStep()}
          persistDraft={false}
          blockedReason={submitting() ? 'Starting…' : ''}
          sendLabel="Start session"
          hideSend={true}
          showContext={false}
          placeholder="What should the agent do? Leave empty to start a blank chat"
          onSubmit={(ev) => void start(ev)}
          onRefreshAccounts={() => void app.agentAccounts.refresh()}
          onShowRelogin={showRelogin}
          handleRef={(h) => {
            composerHandle = h;
          }}
        />
      </div>

      <Show when={error()}>
        {(err) => (
          <div
            role="alert"
            class="rounded-[var(--sy-radius-md)] bg-[var(--sy-red-soft)] px-3 py-2 fs-12 text-[#f6c0c0]"
          >
            {err()}
          </div>
        )}
      </Show>

      <Show
        when={!phone()}
        fallback={
          <Show when={onFinalScreen()}>
            <div class="flex gap-2" data-testid="dispatch-phone-footer">
              <button type="button" class="sy-btn" onClick={() => props.onClose()}>
                Cancel
              </button>
              <button
                type="button"
                class="sy-btn sy-btn-primary flex-1"
                data-testid="dispatch-submit"
                disabled={submitting() || !canSubmit()}
                onClick={submitFromFooter}
              >
                {submitting() ? 'Starting…' : 'Start session'}
              </button>
            </div>
          </Show>
        }
      >
        <div class="flex justify-end gap-2">
          <button type="button" class="sy-btn" onClick={() => props.onClose()}>
            Cancel
          </button>
          <button
            type="button"
            class="sy-btn sy-btn-primary"
            data-testid="dispatch-submit"
            disabled={submitting() || !canSubmit()}
            onClick={submitFromFooter}
          >
            {submitting() ? 'Starting…' : 'Start session'}
          </button>
        </div>
      </Show>
    </ModalDialog>
  );
}

export default SessionDispatchModal;
