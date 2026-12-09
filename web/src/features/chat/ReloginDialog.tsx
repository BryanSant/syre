import {
  Match,
  Show,
  Switch,
  createEffect,
  createMemo,
  createSignal,
  onSettled,
  untrack,
} from 'solid-js';
import { useApp } from '../../core/app-context';
import type { AgentLoginEvent } from '../../core/models/agent-chat.models';
import { SUBSCRIPTION_PROVIDERS } from '../../core/models/subscription.models';
import { Icon } from '../../shared/Icon';
import { ModalDialog } from '../../shared/ModalDialog';
import { openSafeUrl, safeHttpUrl } from '../../shared/safe-url';
import type { ReloginRequest } from './relogin.service';

type LoginPhase = 'starting' | 'active' | 'finishing' | 'success' | 'fallback';

function providerDisplayName(provider: string): string {
  const id = provider.toLowerCase();
  return SUBSCRIPTION_PROVIDERS.find((p) => p.id === id)?.label ?? provider;
}

function urlHost(raw: string): string {
  try {
    return new URL(raw).hostname;
  } catch {
    return '';
  }
}

function makeLoginId(): string {
  if (typeof crypto !== 'undefined' && typeof crypto.randomUUID === 'function') {
    return crypto.randomUUID();
  }
  return `login-${Date.now().toString(36)}-${Math.random().toString(36).slice(2, 10)}`;
}

/**
 * Guided, self-documenting sign-in and reauthorization dialog for subscriptions.
 * Adapts its steps automatically to the agent's real login flow:
 *   - OAuth + paste-back code (Claude, Antigravity): Step 1 open link, Step 2 paste code + Authorize
 *   - Device code (Codex, Copilot, Grok): Step 1 copy code, Step 2 approve in browser
 *   - Direct browser link (Grok browser flow): Step 1 open link (auto-completes)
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
  const [copiedUrl, setCopiedUrl] = createSignal(false);
  const [codeError, setCodeError] = createSignal('');
  const [errorMessage, setErrorMessage] = createSignal('');
  const [workerId, setWorkerId] = createSignal('');
  const [showCallbackHelper, setShowCallbackHelper] = createSignal(false);
  const [callbackInput, setCallbackInput] = createSignal('');
  const [submittingCallback, setSubmittingCallback] = createSignal(false);
  const [openedLink, setOpenedLink] = createSignal(false);

  let codeInputRef: HTMLInputElement | undefined;

  const hostName = createMemo(() => {
    const id = workerId();
    return (id && app.fleet.workersById()[id]?.name) || '';
  });

  const targetHost = createMemo(() => urlHost(url()));

  let activeLoginId = '';
  let activeReq: ReloginRequest | null = null;
  let seenSignedOut = false;
  let copyCodeTimer: ReturnType<typeof setTimeout> | null = null;
  let copyUrlTimer: ReturnType<typeof setTimeout> | null = null;
  let successTimer: ReturnType<typeof setTimeout> | null = null;

  const clearTimers = () => {
    if (copyCodeTimer) {
      clearTimeout(copyCodeTimer);
      copyCodeTimer = null;
    }
    if (copyUrlTimer) {
      clearTimeout(copyUrlTimer);
      copyUrlTimer = null;
    }
    if (successTimer) {
      clearTimeout(successTimer);
      successTimer = null;
    }
  };

  const clearSensitiveState = () => {
    setUrl('');
    setUserCode('');
    setNeedsCode(false);
    setCodeInput('');
    setSubmittingCode(false);
    setCopiedCode(false);
    setCopiedUrl(false);
    setCodeError('');
    setShowCallbackHelper(false);
    setCallbackInput('');
    setSubmittingCallback(false);
    setOpenedLink(false);
    clearTimers();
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

  const completeWithSuccess = (req: ReloginRequest) => {
    // The login's done event and the account probe can both report success: finish once.
    if (phase() === 'success') return;
    activeLoginId = '';
    clearSensitiveState();
    setPhase('success');
    void app.subscriptions.refresh();
    req.onDone?.();
    successTimer = setTimeout(() => {
      successTimer = null;
      if (app.relogin.request() === req) {
        activeReq = null;
        app.relogin.request.set(null);
      }
    }, 900);
  };

  const startLogin = (req: ReloginRequest) => {
    clearSensitiveState();
    setErrorMessage('');
    setPhase('starting');
    setWorkerId(req.workerId || '');

    const loginId = makeLoginId();
    const sent = app.socket.startAgentLogin({
      login_id: loginId,
      worker_id: req.workerId || undefined,
      account_id: req.accountId || undefined,
      provider: req.provider,
      subscription_name: req.subscriptionName,
    });
    if (!sent) {
      enterFallback('The live connection to the hub is down.');
      return;
    }
    activeLoginId = loginId;
  };

  const verifySignedIn = async (req: ReloginRequest) => {
    if (req.mode === 'add' || !req.accountId) {
      completeWithSuccess(req);
      return;
    }
    const delays = [0, 600, 1200];
    for (const delayMs of delays) {
      if (delayMs > 0) {
        await new Promise((resolve) => setTimeout(resolve, delayMs));
      }
      if (app.relogin.request() !== req || phase() === 'success') return;
      await app.agentAccounts.refresh(req.accountId);
      if (app.relogin.request() !== req || phase() === 'success') return;
      const acct = app.agentAccounts.find(req.accountId);
      if (acct && acct.auth?.state !== 'logged_out') {
        completeWithSuccess(req);
        return;
      }
    }
    enterFallback('Sign-in finished, but the subscription still appears signed out.');
  };

  const onEvent = (ev: AgentLoginEvent) => {
    if (!activeLoginId || ev.login_id !== activeLoginId) return;
    const req = app.relogin.request();
    if (!req) return;
    if (ev.worker_id) setWorkerId(ev.worker_id);

    switch (ev.kind) {
      case 'url': {
        const safe = safeHttpUrl(ev.url);
        if (safe) {
          setUrl(safe);
          setPhase('active');
        }
        break;
      }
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
        if (req.mode === 'add' || !req.accountId) {
          completeWithSuccess(req);
          return;
        }
        const acct = app.agentAccounts.find(req.accountId);
        if (acct && acct.auth?.state !== 'logged_out') {
          completeWithSuccess(req);
          return;
        }
        clearSensitiveState();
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
    const onWindowFocus = () => {
      if (phase() === 'active' && needsCode() && openedLink() && !submittingCode()) {
        codeInputRef?.focus();
      }
    };
    window.addEventListener('focus', onWindowFocus);
    return () => {
      unsub();
      window.removeEventListener('focus', onWindowFocus);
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
      seenSignedOut = false;
      startLogin(req);
    },
  );

  // The reconnecting account's auth state. A memo, so the effect below runs when the
  // state changes, not on every account-list update (an effect's apply reruns whenever
  // its compute does, even with an equal value).
  const watchedAuthState = createMemo(() => {
    const req = app.relogin.request();
    if (!req || req.mode === 'add' || !req.accountId) return null;
    return app.agentAccounts.find(req.accountId)?.auth?.state ?? null;
  });

  // Close automatically once the status probe reports the account signed in again
  // (after it was seen signed out, so a stale "ok" doesn't close it at once).
  createEffect(watchedAuthState, (state) => {
    const req = untrack(() => app.relogin.request());
    if (!req || state === null) return;
    if (state === 'logged_out') {
      seenSignedOut = true;
      return;
    }
    if (seenSignedOut) completeWithSuccess(req);
  });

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

  const submitCallback = () => {
    const cb = callbackInput().trim();
    if (!activeLoginId || !cb) return;
    setSubmittingCallback(true);
    setCodeError('');
    const sent = app.socket.submitAgentLoginCallback({
      login_id: activeLoginId,
      callback_url: cb,
    });
    setCallbackInput('');
    if (!sent) {
      setSubmittingCallback(false);
      setCodeError('Connection lost. Try again or cancel.');
    }
  };

  const copyUserCode = async () => {
    const code = userCode();
    if (!code) return;
    try {
      await navigator.clipboard.writeText(code);
      setCopiedCode(true);
      if (copyCodeTimer) clearTimeout(copyCodeTimer);
      copyCodeTimer = setTimeout(() => {
        copyCodeTimer = null;
        setCopiedCode(false);
      }, 1800);
    } catch {
      setCodeError('Copy failed: select the code and copy it manually.');
    }
  };

  const copyCodeAndOpen = async () => {
    const code = userCode();
    if (code) {
      try {
        await navigator.clipboard.writeText(code);
        setCopiedCode(true);
        if (copyCodeTimer) clearTimeout(copyCodeTimer);
        copyCodeTimer = setTimeout(() => {
          copyCodeTimer = null;
          setCopiedCode(false);
        }, 1800);
      } catch {
        // Still open the link even if clipboard permission was denied.
      }
    }
    const loginUrl = url();
    if (loginUrl) {
      setOpenedLink(true);
      openSafeUrl(loginUrl);
    }
  };

  const copyLoginUrl = async () => {
    const loginUrl = url();
    if (!loginUrl) return;
    try {
      await navigator.clipboard.writeText(loginUrl);
      setCopiedUrl(true);
      setOpenedLink(true);
      if (copyUrlTimer) clearTimeout(copyUrlTimer);
      copyUrlTimer = setTimeout(() => {
        copyUrlTimer = null;
        setCopiedUrl(false);
      }, 1800);
    } catch {
      setCodeError('Could not copy the link. Click Open instead.');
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
      {(req) => {
        const isAdd = () => req().mode === 'add';
        const providerName = () => providerDisplayName(req().provider);

        return (
          <ModalDialog
            open={true}
            onOpenChange={(open) => {
              if (!open) cancel();
            }}
            labelledBy="sy-relogin-title"
            panelClass="w-full max-w-xl rounded-[var(--sy-radius-xl)] bg-[var(--sy-surface-2)] p-6 space-y-5 shadow-[var(--sy-shadow-popover)]"
          >
            {/* Header */}
            <div data-dialog-header="" class="flex items-start gap-3.5">
              <div class="flex h-10 w-10 shrink-0 items-center justify-center rounded-[var(--sy-radius-lg)] bg-[var(--sy-surface-well)] text-[var(--sy-accent)]">
                <Icon name="key" size={18} />
              </div>
              <div class="flex-1 min-w-0 space-y-1">
                <div class="flex flex-wrap items-center gap-2">
                  <h2 id="sy-relogin-title" class="fs-16 font-semibold text-[var(--sy-text)] m-0">
                    {isAdd() ? `Sign in to ${req().label}` : `Reconnect ${req().label}`}
                  </h2>
                  <span class="rounded-full bg-[var(--sy-surface-well)] px-2.5 py-0.5 fs-11 font-medium text-[var(--sy-text-secondary)]">
                    {providerName()}
                  </span>
                </div>
                <p class="fs-13 text-[var(--sy-text-secondary)] m-0 leading-relaxed">
                  {isAdd()
                    ? `Sign in to authorize ${req().label} and save it to your Subscriptions.`
                    : `Sign in again to renew ${req().label}'s login. Once connected, new chats and runs use it, and the sessions running on it get it in place.`}
                </p>
              </div>
              <button
                type="button"
                class="sy-icon-btn sy-icon-btn-sm shrink-0"
                aria-label="Close"
                onClick={cancel}
              >
                <Icon name="close" size={14} />
              </button>
            </div>

            <Switch>
              {/* Starting */}
              <Match when={phase() === 'starting'}>
                <div
                  class="flex items-center gap-3 rounded-[var(--sy-radius-lg)] bg-[var(--sy-surface-well)] px-4 py-5 fs-13 text-[var(--sy-text-secondary)]"
                  role="status"
                  data-testid="relogin-starting"
                >
                  <span class="sy-spinner" style={{ width: '15px', height: '15px' }} />
                  <span>
                    Preparing {providerName()} sign-in{hostName() ? ` on ${hostName()}` : ''}…
                  </span>
                </div>
                <div class="flex justify-end pt-2 border-t border-[var(--sy-hairline)]">
                  <button
                    type="button"
                    class="sy-btn"
                    data-testid="relogin-cancel"
                    onClick={cancel}
                  >
                    Cancel
                  </button>
                </div>
              </Match>

              {/* Active guided flow */}
              <Match when={phase() === 'active'}>
                <div class="space-y-4" data-testid="relogin-flow">
                  {/* Device-code flow (Codex, Copilot, Grok device) */}
                  <Show when={userCode() && !needsCode()}>
                    <div class="rounded-[var(--sy-radius-lg)] border border-[var(--sy-hairline)] bg-[var(--sy-surface-card)] divide-y divide-[var(--sy-hairline)]">
                      {/* Step 1: Copy one-time code */}
                      <div class="p-4 flex items-start gap-3.5">
                        <span class="flex h-6 w-6 shrink-0 items-center justify-center rounded-full bg-[var(--sy-accent-soft,var(--sy-surface-well))] fs-12 font-semibold text-[var(--sy-accent)] mt-0.5">
                          1
                        </span>
                        <div class="flex-1 min-w-0 space-y-2.5">
                          <div>
                            <div class="fs-13.5 font-medium text-[var(--sy-text)]">
                              Copy your one-time code
                            </div>
                            <p class="m-0 mt-0.5 fs-12.5 text-[var(--sy-text-secondary)]">
                              You&apos;ll enter this code on {targetHost() || 'the sign-in page'} to
                              confirm your session.
                            </p>
                          </div>
                          <div class="flex items-center justify-between gap-3 rounded-[var(--sy-radius-md)] bg-[var(--sy-surface-well)] px-4 py-3">
                            <code
                              class="font-mono-ide fs-18 font-semibold tracking-[0.18em] text-[var(--sy-text)] select-all"
                              data-testid="relogin-user-code"
                            >
                              {userCode()}
                            </code>
                            <button
                              type="button"
                              class="sy-btn sy-btn-sm sy-btn-soft inline-flex items-center gap-1.5 shrink-0"
                              data-testid="relogin-copy-code"
                              onClick={() => void copyUserCode()}
                            >
                              <Icon name={copiedCode() ? 'check' : 'copy'} size={13} />
                              {copiedCode() ? 'Copied' : 'Copy code'}
                            </button>
                          </div>
                        </div>
                      </div>

                      {/* Step 2: Open sign-in page */}
                      <Show when={url()}>
                        {(loginUrl) => (
                          <div class="p-4 flex items-start gap-3.5">
                            <span class="flex h-6 w-6 shrink-0 items-center justify-center rounded-full bg-[var(--sy-accent-soft,var(--sy-surface-well))] fs-12 font-semibold text-[var(--sy-accent)] mt-0.5">
                              2
                            </span>
                            <div class="flex-1 min-w-0 space-y-2.5">
                              <div>
                                <div class="fs-13.5 font-medium text-[var(--sy-text)]">
                                  Approve on {targetHost() || providerName()}
                                </div>
                                <p class="m-0 mt-0.5 fs-12.5 text-[var(--sy-text-secondary)]">
                                  Paste the code when prompted, complete sign-in, and return here.
                                  This window updates automatically.
                                </p>
                              </div>
                              <div class="flex flex-wrap items-center gap-2">
                                <button
                                  type="button"
                                  class="sy-btn sy-btn-primary inline-flex items-center gap-2"
                                  data-testid="relogin-open-url"
                                  onClick={() => void copyCodeAndOpen()}
                                >
                                  <Icon name="globe" size={14} />
                                  Copy code &amp; open {targetHost() || 'sign-in page'}
                                </button>
                                <button
                                  type="button"
                                  class="sy-btn sy-btn-soft inline-flex items-center gap-1.5"
                                  data-testid="relogin-copy-url"
                                  onClick={() => void copyLoginUrl()}
                                >
                                  <Icon name={copiedUrl() ? 'check' : 'copy'} size={13} />
                                  {copiedUrl() ? 'Link copied' : 'Copy link'}
                                </button>
                              </div>
                              <div class="fs-11.5 text-[var(--sy-text-muted)]">
                                Using another browser profile for {req().label}? Copy the link and
                                open it there.
                              </div>
                              <a
                                class="sr-only"
                                href={loginUrl()}
                                target="_blank"
                                rel="noopener noreferrer"
                              >
                                {loginUrl()}
                              </a>
                            </div>
                          </div>
                        )}
                      </Show>
                    </div>
                  </Show>

                  {/* OAuth paste-back flow (Claude, Antigravity) OR direct browser link (Grok) */}
                  <Show when={!userCode() || needsCode()}>
                    <div class="rounded-[var(--sy-radius-lg)] border border-[var(--sy-hairline)] bg-[var(--sy-surface-card)] divide-y divide-[var(--sy-hairline)]">
                      {/* Step 1: Open sign-in link */}
                      <Show when={url()}>
                        {(loginUrl) => (
                          <div class="p-4 flex items-start gap-3.5">
                            <span class="flex h-6 w-6 shrink-0 items-center justify-center rounded-full bg-[var(--sy-accent-soft,var(--sy-surface-well))] fs-12 font-semibold text-[var(--sy-accent)] mt-0.5">
                              1
                            </span>
                            <div class="flex-1 min-w-0 space-y-2.5">
                              <div>
                                <div class="fs-13.5 font-medium text-[var(--sy-text)]">
                                  Open {targetHost() || 'the sign-in page'}
                                </div>
                                <p class="m-0 mt-0.5 fs-12.5 text-[var(--sy-text-secondary)]">
                                  {needsCode()
                                    ? `Sign in to the account for ${req().label}, then copy the authorization code shown at the end.`
                                    : `Sign in to the account for ${req().label} in your browser. This window will close automatically once connected.`}
                                </p>
                              </div>
                              <div class="flex flex-wrap items-center gap-2">
                                <a
                                  class="sy-btn sy-btn-primary inline-flex items-center gap-2"
                                  data-testid="relogin-open-url"
                                  href={loginUrl()}
                                  target="_blank"
                                  rel="noopener noreferrer"
                                  onClick={() => setOpenedLink(true)}
                                >
                                  <Icon name="globe" size={14} />
                                  Open {targetHost() || 'sign-in page'}
                                </a>
                                <button
                                  type="button"
                                  class="sy-btn sy-btn-soft inline-flex items-center gap-1.5"
                                  data-testid="relogin-copy-url"
                                  onClick={() => void copyLoginUrl()}
                                >
                                  <Icon name={copiedUrl() ? 'check' : 'copy'} size={13} />
                                  {copiedUrl() ? 'Link copied' : 'Copy link'}
                                </button>
                              </div>
                            </div>
                          </div>
                        )}
                      </Show>

                      {/* Step 2: Paste authorization code (ONLY when agent requires it) */}
                      <Show when={needsCode()}>
                        <form
                          id="sy-relogin-code-form"
                          class="p-4 flex items-start gap-3.5"
                          data-testid="relogin-code-form"
                          onSubmit={(ev) => {
                            ev.preventDefault();
                            submitCode();
                          }}
                        >
                          <span class="flex h-6 w-6 shrink-0 items-center justify-center rounded-full bg-[var(--sy-accent-soft,var(--sy-surface-well))] fs-12 font-semibold text-[var(--sy-accent)] mt-0.5">
                            {url() ? '2' : '1'}
                          </span>
                          <div class="flex-1 min-w-0 space-y-2.5">
                            <div>
                              <label
                                class="block fs-13.5 font-medium text-[var(--sy-text)]"
                                for="sy-relogin-code-input"
                              >
                                Paste the authorization code
                              </label>
                              <p class="m-0 mt-0.5 fs-12.5 text-[var(--sy-text-secondary)]">
                                Paste the code from {targetHost() || providerName()} below and click
                                Authorize.
                              </p>
                            </div>
                            <input
                              ref={codeInputRef}
                              id="sy-relogin-code-input"
                              type="text"
                              autocomplete="off"
                              autocapitalize="off"
                              spellcheck="false"
                              data-testid="relogin-code-input"
                              class="w-full h-10 rounded-[var(--sy-radius-md)] border border-[var(--sy-hairline)] bg-[var(--sy-surface-well)] px-3.5 font-mono-ide fs-13 text-[var(--sy-text)] placeholder-[var(--sy-field-placeholder)] outline-none focus-visible:border-[var(--sy-accent)] focus-visible:bg-[var(--sy-focus-bg)]"
                              placeholder="Paste authorization code…"
                              value={codeInput()}
                              onInput={(ev) => setCodeInput(ev.currentTarget.value)}
                              disabled={submittingCode()}
                            />
                          </div>
                        </form>
                      </Show>
                    </div>
                  </Show>

                  {/* Collapsible loopback callback helper for direct-link flows on remote machines */}
                  <Show when={url() && !needsCode() && !userCode()}>
                    <div class="space-y-2">
                      <button
                        type="button"
                        class="fs-12 text-[var(--sy-text-muted)] hover:text-[var(--sy-text-secondary)] underline underline-offset-2 bg-transparent border-0 p-0 cursor-pointer"
                        onClick={() => setShowCallbackHelper((v) => !v)}
                      >
                        {showCallbackHelper()
                          ? 'Hide localhost callback relay'
                          : 'Browser redirected to a localhost page that failed to load?'}
                      </button>
                      <Show when={showCallbackHelper()}>
                        <form
                          class="rounded-[var(--sy-radius-md)] border border-[var(--sy-hairline)] bg-[var(--sy-surface-well)] p-3 space-y-2"
                          onSubmit={(ev) => {
                            ev.preventDefault();
                            submitCallback();
                          }}
                        >
                          <div class="fs-12 text-[var(--sy-text-secondary)]">
                            Copy the <code class="font-mono-ide">http://localhost:…</code> URL from
                            your browser&apos;s address bar and paste it here so Syre can complete
                            sign-in on {hostName() || 'the remote machine'}:
                          </div>
                          <div class="flex items-center gap-2">
                            <input
                              type="text"
                              autocomplete="off"
                              spellcheck="false"
                              class="flex-1 min-w-0 h-9 rounded-[var(--sy-radius-md)] border border-[var(--sy-hairline)] bg-[var(--sy-surface-card)] px-3 font-mono-ide fs-12 text-[var(--sy-text)] placeholder-[var(--sy-field-placeholder)] outline-none focus-visible:border-[var(--sy-accent)]"
                              placeholder="http://localhost:.../callback?code=..."
                              value={callbackInput()}
                              onInput={(ev) => setCallbackInput(ev.currentTarget.value)}
                              disabled={submittingCallback()}
                            />
                            <button
                              type="submit"
                              class="sy-btn sy-btn-sm sy-btn-soft shrink-0"
                              disabled={!callbackInput().trim() || submittingCallback()}
                            >
                              {submittingCallback() ? 'Relaying…' : 'Relay'}
                            </button>
                          </div>
                        </form>
                      </Show>
                    </div>
                  </Show>

                  <Show when={codeError()}>
                    {(err) => (
                      <div
                        role="alert"
                        class="rounded-[var(--sy-radius-md)] bg-[var(--sy-red-soft)] px-3.5 py-2.5 fs-12.5 text-[var(--sy-red)]"
                      >
                        {err()}
                      </div>
                    )}
                  </Show>
                </div>

                {/* Footer bar */}
                <div class="flex flex-wrap items-center justify-between gap-3 pt-3 border-t border-[var(--sy-hairline)]">
                  <div
                    class="flex items-center gap-2 fs-12 text-[var(--sy-text-muted)]"
                    role="status"
                  >
                    <Show
                      when={!needsCode() || submittingCode()}
                      fallback={<span>Paste the code above and click Authorize.</span>}
                    >
                      <span class="sy-spinner" style={{ width: '12px', height: '12px' }} />
                      <span>
                        {submittingCode()
                          ? 'Verifying authorization code…'
                          : 'Waiting for browser sign-in…'}
                      </span>
                    </Show>
                  </div>
                  <div class="flex items-center gap-2">
                    <button
                      type="button"
                      class="sy-btn"
                      data-testid="relogin-cancel"
                      onClick={cancel}
                    >
                      Cancel
                    </button>
                    <Show when={needsCode()}>
                      <button
                        type="submit"
                        form="sy-relogin-code-form"
                        class="sy-btn sy-btn-primary"
                        data-testid="relogin-code-submit"
                        disabled={!codeInput().trim() || submittingCode()}
                      >
                        {submittingCode() ? 'Authorizing…' : 'Authorize'}
                      </button>
                    </Show>
                  </div>
                </div>
              </Match>

              {/* Finishing */}
              <Match when={phase() === 'finishing'}>
                <div
                  class="flex items-center gap-3 rounded-[var(--sy-radius-lg)] bg-[var(--sy-surface-well)] px-4 py-5 fs-13 text-[var(--sy-text-secondary)]"
                  role="status"
                  data-testid="relogin-finishing"
                >
                  <span class="sy-spinner" style={{ width: '15px', height: '15px' }} />
                  <span>Verifying {req().label} credentials…</span>
                </div>
              </Match>

              {/* Brief success confirmation */}
              <Match when={phase() === 'success'}>
                <div
                  class="flex items-center gap-3 rounded-[var(--sy-radius-lg)] bg-[var(--sy-green-soft)] px-4 py-5 text-[var(--sy-green)]"
                  role="status"
                  data-testid="relogin-success"
                >
                  <Icon name="check" size={18} />
                  <div>
                    <div class="fs-13.5 font-semibold">{req().label} is connected</div>
                    <div class="fs-12 text-[var(--sy-text-secondary)]">
                      Saved to Subscriptions. Closing…
                    </div>
                  </div>
                </div>
              </Match>

              {/* Fallback / error */}
              <Match when={phase() === 'fallback'}>
                <div class="space-y-3">
                  <Show when={errorMessage()}>
                    {(err) => (
                      <div
                        role="alert"
                        class="rounded-[var(--sy-radius-md)] bg-[var(--sy-red-soft)] px-3.5 py-2.5 fs-12.5 text-[var(--sy-red)]"
                        data-testid="relogin-fallback-reason"
                      >
                        {err()}
                      </div>
                    )}
                  </Show>
                  <p
                    class="m-0 fs-12.5 text-[var(--sy-text-secondary)] leading-relaxed"
                    data-testid="relogin-subscriptions-hint"
                  >
                    You can also replace this subscription&apos;s login in{' '}
                    <a
                      href="/subscriptions"
                      class="font-medium text-[var(--sy-blue)]"
                      data-testid="relogin-subscriptions-link"
                      onClick={cancel}
                    >
                      Subscriptions
                    </a>
                    , or import an active login from a connected machine.
                  </p>
                </div>
                <div class="flex justify-end gap-2 pt-3 border-t border-[var(--sy-hairline)]">
                  <button
                    type="button"
                    class="sy-btn"
                    data-testid="relogin-cancel"
                    onClick={cancel}
                  >
                    Close
                  </button>
                  <button
                    type="button"
                    class="sy-btn sy-btn-primary"
                    data-testid="relogin-retry"
                    onClick={retry}
                  >
                    Try again
                  </button>
                </div>
              </Match>
            </Switch>
          </ModalDialog>
        );
      }}
    </Show>
  );
}

export default ReloginDialog;
