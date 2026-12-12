import {
  For,
  Match,
  Show,
  Switch,
  createEffect,
  createMemo,
  createSignal,
  onSettled,
  untrack,
} from 'solid-js';
import type { JSX } from '@solidjs/web';
import { useApp } from '../../core/app-context';
import type { AgentLoginEvent, LoginFlowKind } from '../../core/models/agent-chat.models';
import { providerVendor } from '../../core/models/subscription.models';
import { isApplePlatform, shortcutLabel } from '../../layout/hotkey.service';
import { AutoHeight } from '../../shared/AutoHeight';
import { createCopied } from '../../shared/copied';
import { Icon } from '../../shared/Icon';
import { ModalDialog } from '../../shared/ModalDialog';
import { openSafeUrl, safeHttpUrl } from '../../shared/safe-url';
import type { ReloginRequest } from './relogin.service';
import './ReloginDialog.css';

/** One step the user walks through. */
type LoginStep = 'copy' | 'open' | 'paste' | 'wait';

/** Where the login itself is: running (starting or in steps), or past it. */
type LoginPhase = 'running' | 'finishing' | 'success' | 'fallback';

/** What the dialog shows: `starting` and `steps` split the running login by readiness. */
type DialogPhase = 'starting' | 'steps' | 'finishing' | 'success' | 'fallback';

/** The copy step's button: as it was, just copied (about to move on), or refused. */
type CopyState = 'idle' | 'copied' | 'failed';

/** How long "Copied" shows before the copy step moves on. */
const COPIED_ADVANCE_MS = 600;

/** The steps of a flow kind, in order. Derived from the kind only, never from events. */
function stepsFor(kind: LoginFlowKind): readonly LoginStep[] {
  switch (kind) {
    case 'device_code':
      return ['copy', 'open', 'wait'];
    case 'device_link':
      return ['open', 'wait'];
    case 'paste_back':
      return ['open', 'paste'];
    case 'browser_link':
      return ['open', 'wait'];
  }
}

/** Whether the flow's first step has what it shows. */
function firstStepReady(kind: LoginFlowKind, url: string, userCode: string): boolean {
  switch (kind) {
    case 'device_code':
    case 'device_link':
      return !!url && !!userCode;
    case 'paste_back':
    case 'browser_link':
      return !!url;
  }
}

function openStepCopy(kind: LoginFlowKind, vendor: string): { title: string; body: string } {
  switch (kind) {
    case 'device_code':
      return { title: `Approve on ${vendor}'s website`, body: 'Sign in, enter the code, and approve.' };
    case 'device_link':
      return {
        title: `Approve on ${vendor}'s website`,
        body: 'Sign in and approve. The link already carries your code.',
      };
    case 'browser_link':
      return { title: `Approve on ${vendor}'s website`, body: 'Sign in and approve.' };
    case 'paste_back':
      return {
        title: `Sign in on ${vendor}'s website`,
        body: 'Approve access, then copy the code it shows you.',
      };
  }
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

function isTypingTarget(el: Element | null): boolean {
  return (
    el instanceof HTMLElement &&
    (el instanceof HTMLInputElement || el instanceof HTMLTextAreaElement || el.isContentEditable)
  );
}

/** A step as the body shows it: folded to a row (finished), or the current step's card. */
interface StepView {
  step: LoginStep;
  index: number;
  folded: boolean;
}

/**
 * Signs a subscription in (or in again) as a guided stepper: one sign-in for the whole fleet,
 * so no machine is ever named. The worker says which kind of flow its agent uses
 * (`AgentLoginEvent.flow`), and the steps come from that kind alone:
 *   - device_code (Codex, Copilot): copy the one-time code, open the site, wait.
 *   - device_link (Grok device): open the link (it carries the code), wait; the wait shows
 *     the code to check against the page.
 *   - paste_back (Claude, Antigravity): open the site, paste the authorization code back.
 *     Antigravity may finish without asking for the code: that is simply success.
 *   - browser_link (Grok browser): open the link, wait (with the localhost callback relay).
 * The dialog leaves "Getting a sign-in link…" once the first step has what it shows. The
 * current step is a card; finished steps fold into rows above it that reopen the step when
 * clicked (finishing a reopened step returns to the furthest one reached); steps not reached
 * are not shown. The body's height glides between states (AutoHeight) under a fixed top
 * edge (ModalDialog `align="top"`).
 *
 * Success comes from the login's done event or from the account probe seeing the
 * subscription signed in again after it was seen signed out; a reauth whose done event
 * arrives before the probe agrees verifies it first ("finishing"). URL, code and pasted
 * values are cleared whenever the login ends, and the login is canceled on close/unmount.
 */
export function ReloginDialog() {
  const app = useApp();

  const [phase, setPhase] = createSignal<LoginPhase>('running');
  const [flow, setFlow] = createSignal<LoginFlowKind | null>(null);
  const [url, setUrl] = createSignal('');
  const [userCode, setUserCode] = createSignal('');
  const [current, setCurrent] = createSignal(0);
  const [furthest, setFurthest] = createSignal(0);
  const [copyState, setCopyState] = createSignal<CopyState>('idle');
  const [codeInput, setCodeInput] = createSignal('');
  const [submittingCode, setSubmittingCode] = createSignal(false);
  const { copy } = createCopied<'code' | 'url'>();
  const [stepError, setStepError] = createSignal('');
  const [errorMessage, setErrorMessage] = createSignal('');
  // Internal only (the handover terminal needs it): the dialog never names a machine.
  const [workerId, setWorkerId] = createSignal('');
  const [showCallbackHelper, setShowCallbackHelper] = createSignal(false);
  const [callbackInput, setCallbackInput] = createSignal('');
  const [submittingCallback, setSubmittingCallback] = createSignal(false);

  let codeInputRef: HTMLInputElement | undefined;
  let codeTextRef: HTMLElement | undefined;
  let bodyRef: HTMLDivElement | undefined;

  const host = createMemo(() => urlHost(url()));
  const steps = createMemo<readonly LoginStep[]>(() => {
    const kind = flow();
    return kind ? stepsFor(kind) : [];
  });
  const dialogPhase = createMemo<DialogPhase>(() => {
    const p = phase();
    if (p !== 'running') return p;
    const kind = flow();
    return kind && firstStepReady(kind, url(), userCode()) ? 'steps' : 'starting';
  });
  const currentStep = createMemo<LoginStep | null>(() =>
    dialogPhase() === 'steps' ? (steps()[current()] ?? null) : null,
  );
  /** Finished steps fold into rows; the current step is a card; later steps stay hidden. */
  const visibleSteps = createMemo<StepView[]>(() => {
    const list = steps();
    const cur = current();
    const far = Math.min(furthest(), list.length - 1);
    const out: StepView[] = [];
    for (let i = 0; i <= far; i++) {
      const step = list[i];
      if (!step) continue;
      if (i === cur) out.push({ step, index: i, folded: false });
      else if (i < far) out.push({ step, index: i, folded: true });
    }
    return out;
  });

  let activeLoginId = '';
  let activeReq: ReloginRequest | null = null;
  let seenSignedOut = false;
  let successTimer: ReturnType<typeof setTimeout> | null = null;
  let copyTimer: ReturnType<typeof setTimeout> | null = null;

  const clearTimers = () => {
    if (successTimer) {
      clearTimeout(successTimer);
      successTimer = null;
    }
    if (copyTimer) {
      clearTimeout(copyTimer);
      copyTimer = null;
    }
  };

  const clearSensitiveState = () => {
    setUrl('');
    setUserCode('');
    setCodeInput('');
    setSubmittingCode(false);
    setStepError('');
    setCopyState('idle');
    setShowCallbackHelper(false);
    setCallbackInput('');
    setSubmittingCallback(false);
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
    setFlow(null);
    setCurrent(0);
    setFurthest(0);
    setPhase('running');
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
    if (ev.flow) setFlow(ev.flow);

    switch (ev.kind) {
      case 'url': {
        const safe = safeHttpUrl(ev.url);
        if (safe) setUrl(safe);
        break;
      }
      case 'user_code':
        if (ev.user_code) setUserCode(ev.user_code);
        break;
      case 'needs_code':
        // The paste step comes from the flow kind; a rejected code arrives as a handover.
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
    // Back from the browser with the code on the clipboard: the paste field is ready.
    const onWindowFocus = () => {
      if (currentStep() === 'paste' && !submittingCode()) codeInputRef?.focus();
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

  // Where the dialog is: a new step (or phase) moves focus to its primary action, unless
  // the person is typing in a field.
  const focusKey = createMemo(() => {
    const p = dialogPhase();
    return p === 'steps' ? `steps:${current()}:${currentStep() ?? ''}` : p;
  });
  createEffect(focusKey, () => {
    queueMicrotask(() => {
      const root = bodyRef;
      if (!root?.isConnected) return;
      const active = document.activeElement;
      if (isTypingTarget(active) && root.contains(active)) return;
      root.querySelector<HTMLElement>('[data-relogin-focus]')?.focus({ preventScroll: true });
    });
  });

  /** Finishes the current step: on to the next, or back to the furthest one reached. */
  const advance = () => {
    const last = steps().length - 1;
    const cur = current();
    const far = furthest();
    const next = cur < far ? far : Math.min(cur + 1, last);
    setCurrent(next);
    setFurthest(Math.max(far, next));
    setStepError('');
    setCopyState('idle');
  };

  const reopen = (index: number) => {
    if (copyTimer) {
      clearTimeout(copyTimer);
      copyTimer = null;
    }
    setCurrent(index);
    setStepError('');
    setCopyState('idle');
  };

  const selectUserCode = () => {
    const el = codeTextRef;
    const sel = typeof window !== 'undefined' ? window.getSelection() : null;
    if (!el || !sel) return;
    const range = document.createRange();
    range.selectNodeContents(el);
    sel.removeAllRanges();
    sel.addRange(range);
  };

  const copyUserCode = async () => {
    const code = userCode();
    if (!code || copyState() === 'copied') return;
    if (await copy('code', code)) {
      setCopyState('copied');
      copyTimer = setTimeout(() => {
        copyTimer = null;
        advance();
      }, COPIED_ADVANCE_MS);
      return;
    }
    // No clipboard (an insecure context, a denied permission): select it for Ctrl+C.
    selectUserCode();
    setCopyState('failed');
  };

  const copyLoginUrl = async () => {
    const loginUrl = url();
    if (!loginUrl) return;
    if (await copy('url', loginUrl)) advance();
    else setStepError(`Could not copy the link. Use Open ${host() || 'sign-in page'} instead.`);
  };

  const submitCode = () => {
    const req = app.relogin.request();
    const code = codeInput().trim();
    if (!req || !activeLoginId || !code || submittingCode()) return;
    setSubmittingCode(true);
    setStepError('');
    const sent = app.socket.submitAgentLoginCode({
      login_id: activeLoginId,
      code,
    });
    setCodeInput('');
    if (!sent) {
      setSubmittingCode(false);
      setStepError('Connection lost. Try again or cancel.');
    }
  };

  const submitCallback = () => {
    const cb = callbackInput().trim();
    if (!activeLoginId || !cb) return;
    setSubmittingCallback(true);
    setStepError('');
    const sent = app.socket.submitAgentLoginCallback({
      login_id: activeLoginId,
      callback_url: cb,
    });
    setCallbackInput('');
    if (!sent) {
      setSubmittingCallback(false);
      setStepError('Connection lost. Try again or cancel.');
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
        const vendor = () => providerVendor(req().provider);
        const hostLabel = () => host() || 'sign-in page';
        const copyShortcut = () => shortcutLabel('c', false, isApplePlatform());

        const stepError$ = () => (
          <Show when={stepError()}>
            {(err) => (
              <div
                role="alert"
                class="rounded-[var(--sy-radius-md)] bg-[var(--sy-red-soft)] px-3.5 py-2.5 fs-12.5 text-[var(--sy-red)]"
                data-testid="relogin-step-error"
              >
                {err()}
              </div>
            )}
          </Show>
        );

        const openAgain = (testId: string) => (
          <button
            type="button"
            class="sy-relogin-quiet"
            data-testid={testId}
            onClick={() => openSafeUrl(url())}
          >
            Open {hostLabel()} again
          </button>
        );

        const stepHead = (icon: string, title: JSX.Element, body: string) => (
          <div class="flex items-start gap-4">
            <div class="flex h-[52px] w-[52px] shrink-0 items-center justify-center rounded-[14px] bg-[var(--sy-blue-soft)] text-[var(--sy-blue)]">
              <Icon name={icon} size={26} />
            </div>
            <div class="flex min-w-0 flex-col gap-1 pt-[3px]">
              {title}
              <p class="m-0 fs-13.5 leading-normal text-[var(--sy-text-secondary)]">{body}</p>
            </div>
          </div>
        );

        const cardClass =
          'sy-relogin-enter flex flex-col gap-[18px] rounded-[14px] border border-[var(--sy-hairline)] bg-[var(--sy-surface-card)] p-6';
        const titleClass = 'block fs-18 font-semibold text-[var(--sy-text)]';

        const copyCard = () => (
          <div class={cardClass} data-testid="relogin-step-copy">
            {stepHead(
              'key',
              <h3 class={`m-0 ${titleClass}`}>Copy your one-time code</h3>,
              `You'll enter it on ${vendor()}'s website next.`,
            )}
            <div class="flex flex-wrap items-center gap-3 rounded-[var(--sy-radius-lg)] bg-[var(--sy-surface-well)] py-3.5 pr-3.5 pl-[22px]">
              <code
                ref={(el) => {
                  codeTextRef = el;
                }}
                class="min-w-0 flex-1 font-mono-ide fs-26 font-semibold tracking-[0.14em] text-[var(--sy-text)] select-all"
                data-testid="relogin-user-code"
              >
                {userCode()}
              </code>
              <button
                type="button"
                class="sy-btn sy-btn-primary sy-relogin-btn"
                data-testid="relogin-copy-code"
                data-relogin-focus=""
                onClick={() => void copyUserCode()}
              >
                <Icon name={copyState() === 'copied' ? 'check' : 'copy'} size={16} />
                {copyState() === 'copied' ? 'Copied' : 'Copy code'}
              </button>
            </div>
            <Show when={copyState() === 'failed'}>
              <div class="flex flex-wrap items-center justify-between gap-3">
                <p
                  class="m-0 fs-13 text-[var(--sy-text-secondary)]"
                  data-testid="relogin-copy-manual"
                >
                  Press {copyShortcut()} to copy it
                </p>
                <button
                  type="button"
                  class="sy-btn sy-relogin-btn-secondary"
                  data-testid="relogin-copy-continue"
                  onClick={advance}
                >
                  Continue
                </button>
              </div>
            </Show>
            {stepError$()}
          </div>
        );

        const openCard = (kind: LoginFlowKind) => {
          const text = () => openStepCopy(kind, vendor());
          return (
            <div class={cardClass} data-testid="relogin-step-open">
              {stepHead(
                'globe',
                <h3 class={`m-0 ${titleClass}`}>{text().title}</h3>,
                text().body,
              )}
              <div class="flex flex-col gap-3">
                <div class="flex flex-wrap gap-2.5">
                  <a
                    class="sy-btn sy-btn-primary sy-relogin-btn no-underline"
                    data-testid="relogin-open-url"
                    data-relogin-focus=""
                    href={url()}
                    target="_blank"
                    rel="noopener noreferrer"
                    onClick={advance}
                  >
                    Open {hostLabel()}
                    <Icon name="external-link" size={15} />
                  </a>
                  <button
                    type="button"
                    class="sy-btn sy-relogin-btn-secondary"
                    data-testid="relogin-copy-url"
                    onClick={() => void copyLoginUrl()}
                  >
                    Copy link
                  </button>
                </div>
                <p class="m-0 fs-12 text-[var(--sy-text-muted)]">
                  Signing in with another browser profile? Copy the link and open it there.
                </p>
              </div>
              {stepError$()}
            </div>
          );
        };

        const pasteCard = () => (
          <form
            class={cardClass}
            data-testid="relogin-step-paste"
            onSubmit={(ev) => {
              ev.preventDefault();
              submitCode();
            }}
          >
            {stepHead(
              'clipboard',
              <label class={titleClass} for="sy-relogin-code-input">
                Paste your authorization code
              </label>,
              `${vendor()} shows it once you approve.`,
            )}
            <div class="flex gap-2.5">
              <input
                ref={(el) => {
                  codeInputRef = el;
                }}
                id="sy-relogin-code-input"
                type="text"
                autocomplete="off"
                autocapitalize="off"
                spellcheck="false"
                data-testid="relogin-code-input"
                data-relogin-focus=""
                class="sy-field h-11 min-w-0 flex-1 px-3.5 font-mono-ide fs-14"
                placeholder="Paste code"
                value={codeInput()}
                onInput={(ev) => setCodeInput(ev.currentTarget.value)}
                disabled={submittingCode()}
              />
              <button
                type="submit"
                class={[
                  'sy-btn sy-btn-primary sy-relogin-btn',
                  { 'sy-relogin-checking': submittingCode() },
                ]}
                data-testid="relogin-code-submit"
                disabled={submittingCode() || !codeInput().trim()}
              >
                <Show when={submittingCode()}>
                  <span
                    class="sy-relogin-spinner"
                    style={{ width: '14px', height: '14px', 'border-width': '2px' }}
                    data-testid="relogin-spinner"
                    aria-hidden="true"
                  />
                </Show>
                {submittingCode() ? 'Checking' : 'Connect'}
              </button>
            </div>
            {stepError$()}
            <div>{openAgain('relogin-open-again')}</div>
          </form>
        );

        const waitCard = (kind: LoginFlowKind) => (
          <div class={`${cardClass} items-center text-center`} data-testid="relogin-step-wait">
            <div
              role="status"
              tabindex="-1"
              data-relogin-focus=""
              class="flex flex-col items-center gap-3.5 outline-none"
            >
              <span
                class="sy-relogin-spinner"
                style={{ width: '34px', height: '34px' }}
                data-testid="relogin-spinner"
                aria-hidden="true"
              />
              <div class="fs-18 font-semibold text-[var(--sy-text)]">Waiting for {vendor()}…</div>
              <p class="m-0 max-w-[360px] fs-13.5 leading-normal text-[var(--sy-text-secondary)]">
                Finish in your browser. This moves on by itself once {vendor()} confirms.
              </p>
            </div>
            <Show when={kind === 'device_link' && userCode()}>
              {(code) => (
                <div
                  class="flex items-center gap-2.5 rounded-[10px] bg-[var(--sy-surface-well)] px-3.5 py-2"
                  data-testid="relogin-check-code"
                >
                  <span class="fs-12.5 text-[var(--sy-text-secondary)]">The page should show</span>
                  <code
                    class="font-mono-ide fs-15 font-semibold tracking-[0.12em] text-[var(--sy-text)]"
                    data-testid="relogin-user-code"
                  >
                    {code()}
                  </code>
                </div>
              )}
            </Show>
            {openAgain('relogin-open-again')}
            <Show when={kind === 'browser_link'}>
              <div class="flex w-full flex-col items-center gap-2 text-left">
                <button
                  type="button"
                  class="sy-relogin-quiet fs-12"
                  aria-expanded={showCallbackHelper() ? 'true' : 'false'}
                  data-testid="relogin-callback-toggle"
                  onClick={() => setShowCallbackHelper((v) => !v)}
                >
                  {showCallbackHelper()
                    ? 'Hide localhost callback relay'
                    : 'Browser redirected to a localhost page that failed to load?'}
                </button>
                <Show when={showCallbackHelper()}>
                  <form
                    class="w-full space-y-2 rounded-[var(--sy-radius-md)] bg-[var(--sy-surface-well)] p-3"
                    data-testid="relogin-callback-form"
                    onSubmit={(ev) => {
                      ev.preventDefault();
                      submitCallback();
                    }}
                  >
                    <label class="block fs-12 text-[var(--sy-text-secondary)]" for="sy-relogin-callback">
                      Copy the <code class="font-mono-ide">http://localhost:…</code> address from
                      your browser and paste it here so Syre can finish signing in.
                    </label>
                    <div class="flex items-center gap-2">
                      <input
                        id="sy-relogin-callback"
                        type="text"
                        autocomplete="off"
                        spellcheck="false"
                        class="sy-field min-w-0 flex-1 font-mono-ide"
                        placeholder="http://localhost:.../callback?code=..."
                        value={callbackInput()}
                        onInput={(ev) => setCallbackInput(ev.currentTarget.value)}
                        disabled={submittingCallback()}
                      />
                      <button
                        type="submit"
                        class="sy-btn sy-btn-soft shrink-0"
                        disabled={!callbackInput().trim() || submittingCallback()}
                      >
                        {submittingCallback() ? 'Relaying…' : 'Relay'}
                      </button>
                    </div>
                  </form>
                </Show>
              </div>
            </Show>
            {stepError$()}
          </div>
        );

        const doneSummary = (step: LoginStep): string => {
          switch (step) {
            case 'copy':
              return 'Code copied';
            case 'open':
              return `Opened ${host() || 'the sign-in page'}`;
            case 'paste':
              return 'Code pasted';
            case 'wait':
              return 'Approved';
          }
        };

        const doneRow = (view: StepView) => (
          <button
            type="button"
            class="sy-relogin-done-row sy-relogin-row-enter"
            data-testid="relogin-done-row"
            data-step={view.step}
            onClick={() => reopen(view.index)}
          >
            <span class="text-[var(--sy-green)]">
              <Icon name="check" size={18} />
            </span>
            <span class="flex-1 fs-13 text-[var(--sy-text-secondary)]">{doneSummary(view.step)}</span>
            <Show when={view.step === 'copy' && userCode()}>
              {(code) => (
                <span class="font-mono-ide fs-12 text-[var(--sy-text-secondary)]">{code()}</span>
              )}
            </Show>
          </button>
        );

        const stepCard = (step: LoginStep, kind: LoginFlowKind): JSX.Element => {
          switch (step) {
            case 'copy':
              return copyCard();
            case 'open':
              return openCard(kind);
            case 'paste':
              return pasteCard();
            case 'wait':
              return waitCard(kind);
          }
        };

        return (
          <ModalDialog
            open={true}
            onOpenChange={(open) => {
              if (!open) cancel();
            }}
            labelledBy="sy-relogin-title"
            align="top"
            panelClass="w-[calc(100vw-24px)] max-w-[520px] max-h-[calc(100dvh-12vh-12px)]"
          >
            {/* Header */}
            <div data-dialog-header="" class="flex items-center gap-3.5 px-6 pt-[22px] pb-[18px]">
              <div class="flex h-11 w-11 shrink-0 items-center justify-center rounded-[var(--sy-radius-lg)] border border-[var(--sy-hairline)] bg-[var(--sy-surface-well)] text-[var(--sy-text)]">
                <Icon name={req().provider} size={24} />
              </div>
              <div class="min-w-0 flex-1">
                <h2 id="sy-relogin-title" class="m-0 truncate fs-17 font-semibold text-[var(--sy-text)]">
                  {req().label} subscription
                </h2>
                <p class="m-0 mt-0.5 fs-12.5 text-[var(--sy-text-secondary)]">
                  {req().mode === 'add'
                    ? 'Sign in to use it across your fleet.'
                    : 'Sign in again to renew it for your whole fleet.'}
                </p>
              </div>
              <button
                type="button"
                class="sy-icon-btn shrink-0"
                aria-label="Close"
                data-testid="relogin-close"
                onClick={cancel}
              >
                <Icon name="close" size={16} />
              </button>
            </div>

            <AutoHeight>
              <div
                ref={(el) => {
                  bodyRef = el;
                }}
              >
                <Show when={dialogPhase() === 'steps' && steps().length > 0}>
                  <div class="flex flex-col gap-2 px-6 pb-[18px]" data-testid="relogin-progress">
                    <div class="flex gap-1.5" aria-hidden="true">
                      <For each={steps()} keyed={false}>
                        {(_, i) => (
                          <div
                            class={[
                              'h-1 flex-1 rounded-sm transition-colors duration-200',
                              i === current()
                                ? 'bg-[var(--sy-blue)]'
                                : i < furthest()
                                  ? 'bg-[var(--sy-green)]'
                                  : 'bg-[var(--sy-raised-strong)]',
                            ]}
                            data-state={
                              i === current() ? 'current' : i < furthest() ? 'done' : 'upcoming'
                            }
                          />
                        )}
                      </For>
                    </div>
                    <div class="fs-11.5 font-medium text-[var(--sy-text-muted)]">
                      Step {current() + 1} of {steps().length}
                    </div>
                  </div>
                </Show>

                <div class="flex flex-col gap-2.5 px-6 pb-6">
                  <Switch>
                    <Match when={dialogPhase() === 'starting'}>
                      <div
                        class="flex flex-col items-center gap-3.5 pt-10 pb-7"
                        role="status"
                        data-testid="relogin-starting"
                      >
                        <span
                          class="sy-relogin-spinner"
                          style={{ width: '28px', height: '28px' }}
                          data-testid="relogin-spinner"
                          aria-hidden="true"
                        />
                        <span class="fs-14 text-[var(--sy-text-secondary)]">
                          Getting a sign-in link…
                        </span>
                      </div>
                    </Match>

                    <Match when={dialogPhase() === 'steps' && flow()}>
                      {(kind) => (
                        <div class="flex flex-col gap-2.5" data-testid="relogin-flow">
                          <For each={visibleSteps()} keyed={(v) => `${v.index}:${v.folded ? 'row' : 'card'}`}>
                            {(view) => (
                              <Show when={view().folded} fallback={stepCard(view().step, kind())}>
                                {doneRow(view())}
                              </Show>
                            )}
                          </For>
                        </div>
                      )}
                    </Match>

                    <Match when={dialogPhase() === 'finishing'}>
                      <div
                        class="flex flex-col items-center gap-3.5 pt-10 pb-7"
                        role="status"
                        data-testid="relogin-finishing"
                      >
                        <span
                          class="sy-relogin-spinner"
                          style={{ width: '28px', height: '28px' }}
                          data-testid="relogin-spinner"
                          aria-hidden="true"
                        />
                        <span class="fs-14 text-[var(--sy-text-secondary)]">
                          Checking {req().label}'s sign-in…
                        </span>
                      </div>
                    </Match>

                    <Match when={dialogPhase() === 'success'}>
                      <div
                        class="sy-relogin-enter flex flex-col items-center gap-3 pt-7 pb-3 text-center"
                        role="status"
                        data-testid="relogin-success"
                      >
                        <div class="flex h-16 w-16 items-center justify-center rounded-full bg-[var(--sy-green-soft)] text-[var(--sy-green)]">
                          <Icon name="check" size={32} />
                        </div>
                        <div class="fs-18 font-semibold text-[var(--sy-text)]">
                          {req().label} is connected
                        </div>
                        <div class="fs-13.5 text-[var(--sy-text-secondary)]">Saved to Agents.</div>
                      </div>
                    </Match>

                    <Match when={dialogPhase() === 'fallback'}>
                      <div class="sy-relogin-enter flex flex-col gap-4">
                        <Show when={errorMessage()}>
                          {(err) => (
                            <div
                              role="alert"
                              class="rounded-[var(--sy-radius-md)] bg-[var(--sy-red-soft)] px-3.5 py-2.5 fs-13 text-[var(--sy-red)]"
                              data-testid="relogin-fallback-reason"
                            >
                              {err()}
                            </div>
                          )}
                        </Show>
                        <p
                          class="m-0 fs-13 leading-relaxed text-[var(--sy-text-secondary)]"
                          data-testid="relogin-subscriptions-hint"
                        >
                          You can also replace this subscription&apos;s login in{' '}
                          <a
                            href="/agents"
                            class="font-medium text-[var(--sy-blue)]"
                            data-testid="relogin-subscriptions-link"
                            onClick={cancel}
                          >
                            Agents
                          </a>
                          , or import an active login from a connected machine.
                        </p>
                        <div class="flex justify-end gap-2.5">
                          <button
                            type="button"
                            class="sy-btn sy-relogin-btn-secondary"
                            data-testid="relogin-cancel"
                            onClick={cancel}
                          >
                            Close
                          </button>
                          <button
                            type="button"
                            class="sy-btn sy-btn-primary sy-relogin-btn"
                            data-testid="relogin-retry"
                            data-relogin-focus=""
                            onClick={retry}
                          >
                            Try again
                          </button>
                        </div>
                      </div>
                    </Match>
                  </Switch>
                </div>
              </div>
            </AutoHeight>
          </ModalDialog>
        );
      }}
    </Show>
  );
}

export default ReloginDialog;
