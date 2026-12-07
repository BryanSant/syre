import { Match, Show, Switch, createEffect, createMemo, createSignal, onSettled } from 'solid-js';
import { useApp } from '../../core/app-context';
import type { AgentLoginEvent } from '../../core/models/agent-chat.models';
import { Icon } from '../../shared/Icon';
import { ModalDialog } from '../../shared/ModalDialog';
import { Tooltip } from '../../shared/Tooltip';
import type { ReloginRequest } from './relogin.service';

type LoginPhase = 'starting' | 'active' | 'finishing' | 'fallback';

function isSafeHttpUrl(raw: string | undefined): raw is string {
  if (!raw) return false;
  try {
    const u = new URL(raw);
    return u.protocol === 'https:' || u.protocol === 'http:';
  } catch {
    return false;
  }
}

function makeLoginId(): string {
  if (typeof crypto !== 'undefined' && typeof crypto.randomUUID === 'function') {
    return crypto.randomUUID();
  }
  return `login-${Date.now().toString(36)}-${Math.random().toString(36).slice(2, 10)}`;
}

/**
 * Sign-in dialog for a signed-out subscription (from the footer alert, account picker or
 * composer warning). Runs the vault's sign-in for the subscription's credential profile
 * (agent.login.* over the socket) on a machine with its CLI; the new login replaces the
 * profile's sealed bundle across machines (SYR-2Q6YJ).
 */
export function ReloginDialog() {
  const app = useApp();

  const [phase, setPhase] = createSignal<LoginPhase>('starting');
  const [url, setUrl] = createSignal('');
  const [userCode, setUserCode] = createSignal('');
  const [needsCode, setNeedsCode] = createSignal(false);
  const [codeInput, setCodeInput] = createSignal('');
  const [submittingCode, setSubmittingCode] = createSignal(false);
  const [copiedCode, setCopiedCode] = createSignal(false);
  const [codeError, setCodeError] = createSignal('');
  const [errorMessage, setErrorMessage] = createSignal('');
  const [workerId, setWorkerId] = createSignal('');

  const hostName = createMemo(() => {
    const id = workerId();
    return (id && app.fleet.workersById()[id]?.name) || '';
  });

  let activeLoginId = '';
  let activeReq: ReloginRequest | null = null;
  let watchedReq: ReloginRequest | null = null;
  let seenSignedOut = false;
  let copyTimer: ReturnType<typeof setTimeout> | null = null;

  const clearSensitiveState = () => {
    setUrl('');
    setUserCode('');
    setNeedsCode(false);
    setCodeInput('');
    setSubmittingCode(false);
    setCopiedCode(false);
    setCodeError('');
    if (copyTimer) {
      clearTimeout(copyTimer);
      copyTimer = null;
    }
  };

  const cancelActiveLogin = () => {
    if (!activeLoginId || !activeReq) return;
    const loginId = activeLoginId;
    activeLoginId = '';
    app.socket.cancelAgentLogin({ login_id: loginId });
  };

  const enterFallback = (message: string) => {
    clearSensitiveState();
    setErrorMessage(message);
    setPhase('fallback');
  };

  const startLogin = (req: ReloginRequest) => {
    clearSensitiveState();
    setErrorMessage('');
    setPhase('starting');
    setWorkerId('');

    const loginId = makeLoginId();
    const sent = app.socket.startAgentLogin({
      login_id: loginId,
      account_id: req.accountId,
      provider: req.provider,
      profile_name: req.profileName,
    });
    if (!sent) {
      enterFallback('The live connection to the hub is down.');
      return;
    }
    activeLoginId = loginId;
  };

  const verifySignedIn = async (req: ReloginRequest) => {
    await app.agentAccounts.refresh(req.accountId);
    if (app.relogin.request() !== req) return;
    const acct = app.agentAccounts.find(req.accountId);
    if (acct && acct.auth?.state !== 'logged_out') {
      activeReq = null;
      app.relogin.request.set(null);
      return;
    }
    enterFallback('Sign-in finished, but the subscription still appears signed out.');
  };

  const onEvent = (ev: AgentLoginEvent) => {
    if (!activeLoginId || ev.login_id !== activeLoginId) return;
    const req = app.relogin.request();
    if (!req) return;
    if (ev.worker_id) setWorkerId(ev.worker_id);

    switch (ev.kind) {
      case 'url':
        if (isSafeHttpUrl(ev.url)) {
          setUrl(ev.url);
          setPhase('active');
        }
        break;
      case 'user_code':
        if (ev.user_code) {
          setUserCode(ev.user_code);
          setPhase('active');
        }
        break;
      case 'needs_code':
        setNeedsCode(ev.needs_code !== false);
        setSubmittingCode(false);
        setPhase('active');
        break;
      case 'handover': {
        const loginId = activeLoginId;
        activeLoginId = '';
        activeReq = null;
        clearSensitiveState();
        if (ev.pty_id) {
          app.relogin.openHandover({
            ptyId: ev.pty_id,
            loginId,
            workerId: ev.worker_id || workerId(),
            accountId: req.accountId,
            label: req.label,
            message: ev.message,
          });
        } else {
          enterFallback(ev.message || '');
        }
        break;
      }
      case 'done': {
        activeLoginId = '';
        clearSensitiveState();
        const acct = app.agentAccounts.find(req.accountId);
        if (acct && acct.auth?.state !== 'logged_out') {
          activeReq = null;
          app.relogin.request.set(null);
          return;
        }
        setPhase('finishing');
        void verifySignedIn(req);
        break;
      }
      case 'error':
        activeLoginId = '';
        enterFallback(ev.message || '');
        break;
    }
  };

  onSettled(() => {
    const unsub = app.socket.onAgentLoginEvent(onEvent);
    return () => {
      unsub();
      cancelActiveLogin();
      clearSensitiveState();
    };
  });

  // Start a fresh login session whenever the dialog opens for a request.
  createEffect(
    () => app.relogin.request(),
    (req) => {
      if (!req) {
        cancelActiveLogin();
        activeReq = null;
        clearSensitiveState();
        return;
      }
      if (activeReq === req) return;
      cancelActiveLogin();
      activeReq = req;
      startLogin(req);
    },
  );

  // Close automatically once the status probe reports the account signed in again.
  createEffect(
    () => {
      const req = app.relogin.request();
      if (!req) return null;
      const state = app.agentAccounts.find(req.accountId)?.auth?.state;
      return { req, state };
    },
    (info) => {
      if (!info) return;
      const { req, state } = info;
      if (watchedReq !== req) {
        watchedReq = req;
        seenSignedOut = false;
      }
      if (state === 'logged_out') {
        seenSignedOut = true;
        return;
      }
      if (!seenSignedOut || state === undefined) return;
      activeLoginId = '';
      activeReq = null;
      clearSensitiveState();
      app.relogin.request.set(null);
    },
  );

  const submitCode = () => {
    const req = app.relogin.request();
    const code = codeInput().trim();
    if (!req || !activeLoginId || !code) return;
    setSubmittingCode(true);
    setCodeError('');
    const sent = app.socket.submitAgentLoginCode({
      login_id: activeLoginId,
      code,
    });
    setCodeInput('');
    if (!sent) {
      setSubmittingCode(false);
      setCodeError('Connection lost. Try again or cancel.');
    }
  };

  const copyUserCode = async () => {
    const code = userCode();
    if (!code) return;
    try {
      await navigator.clipboard.writeText(code);
      setCopiedCode(true);
      if (copyTimer) clearTimeout(copyTimer);
      copyTimer = setTimeout(() => {
        copyTimer = null;
        setCopiedCode(false);
      }, 1500);
    } catch {
      setCodeError('Copy failed: select the code and copy it manually.');
    }
  };

  const cancel = () => {
    cancelActiveLogin();
    activeReq = null;
    clearSensitiveState();
    app.relogin.request.set(null);
  };

  const retry = () => {
    const req = app.relogin.request();
    if (!req) return;
    cancelActiveLogin();
    activeReq = req;
    startLogin(req);
  };

  return (
    <Show when={app.relogin.request()}>
      {(req) => (
        <ModalDialog
          open={true}
          onOpenChange={(open) => {
            if (!open) cancel();
          }}
          labelledBy="sy-relogin-title"
          panelClass="w-full max-w-md rounded-[var(--sy-radius-xl)] bg-[var(--sy-surface-2)] p-5 space-y-4 shadow-[var(--sy-shadow-popover)]"
        >
          <div data-dialog-header="" class="flex items-start gap-3">
            <span class="mt-0.5 text-[var(--sy-red)]">
              <Icon name="key" size={16} />
            </span>
            <div class="flex-1 min-w-0">
              <h2 id="sy-relogin-title" class="fs-14 font-semibold text-[var(--sy-text)]">
                {req().label} needs you to sign in again
              </h2>
              <p class="fs-12 text-[var(--sy-text-secondary)]">
                Chats and runs with this subscription are blocked until it is signed in.
              </p>
            </div>
            <button
              type="button"
              class="sy-icon-btn sy-icon-btn-sm"
              aria-label="Close"
              onClick={cancel}
            >
              <Icon name="close" size={13} />
            </button>
          </div>

          <Switch>
            <Match when={phase() === 'starting'}>
              <div
                class="flex items-center gap-2.5 py-2 fs-12.5 text-[var(--sy-text-secondary)]"
                role="status"
                data-testid="relogin-starting"
              >
                <span class="sy-spinner" style={{ width: '13px', height: '13px' }} />
                <span>Starting sign-in{hostName() ? ` on ${hostName()}` : ''}…</span>
              </div>
              <div class="flex justify-end gap-1.5 pt-1">
                <button
                  type="button"
                  class="sy-btn sy-btn-sm"
                  data-testid="relogin-cancel"
                  onClick={cancel}
                >
                  Cancel
                </button>
              </div>
            </Match>

            <Match when={phase() === 'active'}>
              <div class="space-y-3" data-testid="relogin-flow">
                <Show when={url()}>
                  {(loginUrl) => (
                    <div class="space-y-1.5">
                      <div class="fs-11.5 text-[var(--sy-text-secondary)]">
                        1. Open the sign-in page in your browser:
                      </div>
                      <a
                        class="sy-btn sy-btn-sm sy-btn-primary inline-flex items-center gap-1.5"
                        data-testid="relogin-open-url"
                        href={loginUrl()}
                        target="_blank"
                        rel="noopener noreferrer"
                      >
                        <Icon name="globe" size={13} />
                        Open sign-in page
                      </a>
                    </div>
                  )}
                </Show>

                <Show when={userCode()}>
                  {(code) => (
                    <div class="space-y-1.5">
                      <div class="fs-11.5 text-[var(--sy-text-secondary)]">
                        {url()
                          ? '2. Enter this code on the sign-in page:'
                          : 'Enter this code on the sign-in page:'}
                      </div>
                      <div class="flex items-center gap-1 rounded-[var(--sy-radius-md)] bg-[var(--sy-surface-well)] pl-3 pr-1 py-1.5">
                        <code
                          class="flex-1 min-w-0 truncate font-mono-ide fs-14 font-semibold tracking-wider text-[var(--sy-text)]"
                          data-testid="relogin-user-code"
                        >
                          {code()}
                        </code>
                        <Tooltip text={copiedCode() ? 'Copied' : 'Copy code'}>
                          <button
                            type="button"
                            class="sy-icon-btn sy-icon-btn-sm"
                            data-testid="relogin-copy-code"
                            aria-label={copiedCode() ? 'Copied' : 'Copy code'}
                            onClick={() => void copyUserCode()}
                          >
                            <Icon name={copiedCode() ? 'check' : 'copy'} size={13} />
                          </button>
                        </Tooltip>
                      </div>
                    </div>
                  )}
                </Show>

                <Show when={needsCode()}>
                  <form
                    class="space-y-1.5"
                    data-testid="relogin-code-form"
                    onSubmit={(ev) => {
                      ev.preventDefault();
                      submitCode();
                    }}
                  >
                    <label
                      class="block fs-11.5 text-[var(--sy-text-secondary)]"
                      for="sy-relogin-code-input"
                    >
                      Paste the authorization code shown after signing in:
                    </label>
                    <div class="flex items-center gap-1.5">
                      <input
                        id="sy-relogin-code-input"
                        type="text"
                        autocomplete="off"
                        autocapitalize="off"
                        spellcheck="false"
                        data-testid="relogin-code-input"
                        class="flex-1 min-w-0 h-8 rounded-[var(--sy-radius-md)] bg-[var(--sy-surface-well)] px-3 font-mono-ide fs-12.5 text-[var(--sy-text)] placeholder-[var(--sy-field-placeholder)] outline-none focus-visible:bg-[var(--sy-focus-bg)]"
                        placeholder="Paste code…"
                        value={codeInput()}
                        onInput={(ev) => setCodeInput(ev.currentTarget.value)}
                        disabled={submittingCode()}
                      />
                      <button
                        type="submit"
                        class="sy-btn sy-btn-sm sy-btn-primary"
                        data-testid="relogin-code-submit"
                        disabled={!codeInput().trim() || submittingCode()}
                      >
                        {submittingCode() ? 'Submitting…' : 'Submit'}
                      </button>
                    </div>
                  </form>
                </Show>

                <Show when={codeError()}>
                  {(err) => (
                    <div role="alert" class="fs-11.5 text-[var(--sy-red)]">
                      {err()}
                    </div>
                  )}
                </Show>

                <div
                  class="flex items-center gap-2 fs-11.5 text-[var(--sy-text-muted)]"
                  role="status"
                >
                  <span class="sy-spinner" style={{ width: '10px', height: '10px' }} />
                  <span>
                    {submittingCode() ? 'Completing sign-in…' : 'Waiting for sign-in to finish…'}
                  </span>
                </div>
              </div>

              <div class="flex justify-end gap-1.5 pt-1">
                <button
                  type="button"
                  class="sy-btn sy-btn-sm"
                  data-testid="relogin-cancel"
                  onClick={cancel}
                >
                  Cancel
                </button>
              </div>
            </Match>

            <Match when={phase() === 'finishing'}>
              <div
                class="flex items-center gap-2.5 py-2 fs-12.5 text-[var(--sy-text-secondary)]"
                role="status"
                data-testid="relogin-finishing"
              >
                <span class="sy-spinner" style={{ width: '13px', height: '13px' }} />
                <span>Verifying sign-in…</span>
              </div>
            </Match>

            <Match when={phase() === 'fallback'}>
              <Show when={errorMessage()}>
                {(err) => (
                  <div
                    role="alert"
                    class="fs-11.5 text-[var(--sy-text-muted)]"
                    data-testid="relogin-fallback-reason"
                  >
                    {err()}
                  </div>
                )}
              </Show>
              <p class="fs-11.5 text-[var(--sy-text-secondary)]" data-testid="relogin-vault-hint">
                You can also replace this subscription&apos;s login in Settings → Credential Vault,
                for example by importing it from a machine that is signed in.
              </p>
              <div class="flex justify-end gap-1.5 pt-1">
                <button
                  type="button"
                  class="sy-btn sy-btn-sm"
                  data-testid="relogin-cancel"
                  onClick={cancel}
                >
                  Close
                </button>
                <button
                  type="button"
                  class="sy-btn sy-btn-sm sy-btn-primary"
                  data-testid="relogin-retry"
                  onClick={retry}
                >
                  Try again
                </button>
              </div>
            </Match>
          </Switch>
        </ModalDialog>
      )}
    </Show>
  );
}

export default ReloginDialog;
