import { For, Match, Show, Switch, createMemo, untrack } from 'solid-js';
import type { JSX } from '@solidjs/web';
import type { LoginFlowKind } from '../../core/models/agent-chat.models';
import { Icon } from '../../shared/Icon';

/** One step the user walks through. */
export type LoginStep = 'copy' | 'open' | 'paste' | 'wait';

/** The copy step's button: as it was, just copied (about to move on), or refused. */
export type CopyState = 'idle' | 'copied' | 'failed';

/** What the body shows, short of the fallback (whose text varies, so it is never reserved). */
export type LoginViewPhase = 'starting' | 'steps' | 'finishing' | 'success';

/** One state of the body: a phase, and for `steps` the flow kind and where in it the user is. */
export interface LoginViewState {
  phase: LoginViewPhase;
  kind: LoginFlowKind | null;
  current: number;
  furthest: number;
}

/** A state the dialog may show, laid out hidden so the body is always as tall as the tallest. */
export interface GhostState extends LoginViewState {
  key: string;
}

/** A step as the body shows it: folded to a row (finished), or the current step's card. */
interface StepView {
  step: LoginStep;
  index: number;
  folded: boolean;
}

/** What a ghost shows where the login has not said yet: as long as the real thing. */
export const PLACEHOLDER_HOST = 'accounts.example.com';
export const PLACEHOLDER_CODE = 'XXXX-XXXX';

/** The steps of a flow kind, in order. Derived from the kind only, never from events. */
export function stepsFor(kind: LoginFlowKind): readonly LoginStep[] {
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

/** Finished steps fold into rows; the current step is a card; later steps stay hidden. */
function visibleSteps(list: readonly LoginStep[], cur: number, furthest: number): StepView[] {
  const far = Math.min(furthest, list.length - 1);
  const out: StepView[] = [];
  for (let i = 0; i <= far; i++) {
    const step = list[i];
    if (!step) continue;
    if (i === cur) out.push({ step, index: i, folded: false });
    else if (i < far) out.push({ step, index: i, folded: true });
  }
  return out;
}

/**
 * Every state the body can show for the candidate flow kinds: starting, each step of each
 * kind as it looks then (the rows folded above it included, and a step reopened from a later
 * one), finishing and success. Two positions that look the same are laid out once.
 */
export function ghostStatesFor(kinds: readonly LoginFlowKind[]): GhostState[] {
  const plain = (phase: LoginViewPhase): GhostState => ({ key: phase, phase, kind: null, current: 0, furthest: 0 });
  const out: GhostState[] = [plain('starting')];
  const seen = new Set<string>();
  for (const kind of kinds) {
    const list = stepsFor(kind);
    for (let far = 0; far < list.length; far++) {
      for (let cur = 0; cur <= far; cur++) {
        const key = `${kind}:${visibleSteps(list, cur, far)
          .map((v) => `${v.folded ? 'row' : 'card'}-${v.step}`)
          .join(',')}`;
        if (seen.has(key)) continue;
        seen.add(key);
        out.push({ key, phase: 'steps', kind, current: cur, furthest: far });
      }
    }
  }
  out.push(plain('finishing'), plain('success'));
  return out;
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

function doneSummary(step: LoginStep, host: string): string {
  switch (step) {
    case 'copy':
      return 'Code copied';
    case 'open':
      return `Opened ${host || 'the sign-in page'}`;
    case 'paste':
      return 'Code pasted';
    case 'wait':
      return 'Approved';
  }
}

/** The live body's state and actions. A ghost has none: no handlers, ids, test ids or focus. */
export interface LoginViewControls {
  url: () => string;
  copyState: () => CopyState;
  codeInput: () => string;
  submittingCode: () => boolean;
  stepError: () => string;
  showCallbackHelper: () => boolean;
  callbackInput: () => string;
  submittingCallback: () => boolean;
  copyShortcut: () => string;
  copyCode: () => void;
  continueAfterCopy: () => void;
  openUrl: () => void;
  copyUrl: () => void;
  openAgain: () => void;
  setCodeInput: (value: string) => void;
  submitCode: () => void;
  toggleCallbackHelper: () => void;
  setCallbackInput: (value: string) => void;
  submitCallback: () => void;
  reopen: (index: number) => void;
  codeTextRef: (el: HTMLElement) => void;
  codeInputRef: (el: HTMLInputElement) => void;
}

interface LoginViewProps {
  state: LoginViewState;
  vendor: string;
  label: string;
  host: string;
  userCode: string;
  /** Set for the live body; absent for a ghost. Read once: a view never changes between them. */
  live?: LoginViewControls;
}

const CARD_CLASS =
  'flex flex-col gap-[18px] rounded-[14px] border border-[var(--sy-hairline)] bg-[var(--sy-surface-card)] p-6';
const TITLE_CLASS = 'block fs-18 font-semibold text-[var(--sy-text)]';

/**
 * The body of the sign-in dialog in one state (short of the fallback), pure presentation:
 * the live body passes `live` (its state and actions); a ghost passes none and renders the
 * same boxes with no handlers, ids, test ids, roles or focus targets.
 */
export function LoginView(props: LoginViewProps) {
  const steps = createMemo<readonly LoginStep[]>(() => (props.state.kind ? stepsFor(props.state.kind) : []));
  const views = createMemo(() => visibleSteps(steps(), props.state.current, props.state.furthest));

  // A view is live or a ghost for its whole life: read once.
  const live = untrack(() => props.live);
  /** An attribute (or handler) only the live body carries. */
  const only = <T,>(value: T): T | undefined => (live ? value : undefined);
  const ghostTab = live ? undefined : -1;
  /** An icon; a ghost's is an empty box of its size (Icon carries a test id). */
  const glyph = (name: string, size: number) =>
    live ? (
      <Icon name={name} size={size} />
    ) : (
      <span class="sy-icon inline-flex shrink-0 align-[-0.125em]" style={{ '--sy-icon': String(size) }}>
        <svg width={size} height={size} />
      </span>
    );
  const hostLabel = () => props.host || 'sign-in page';
  const copyState = () => live?.copyState() ?? 'idle';
  const submittingCode = () => live?.submittingCode() ?? false;
  const showCallbackHelper = () => live?.showCallbackHelper() ?? false;

  const stepError = () => (
    <Show when={live?.stepError()}>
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

  const openAgain = () => (
    <button
      type="button"
      class="sy-relogin-quiet"
      tabindex={ghostTab}
      data-testid={only('relogin-open-again')}
      onClick={live?.openAgain}
    >
      Open {hostLabel()} again
    </button>
  );

  const stepHead = (icon: string, title: JSX.Element, body: string) => (
    <div class="flex items-start gap-4">
      <div class="flex h-[52px] w-[52px] shrink-0 items-center justify-center rounded-[14px] bg-[var(--sy-blue-soft)] text-[var(--sy-blue)]">
        {glyph(icon, 26)}
      </div>
      <div class="flex min-w-0 flex-col gap-1 pt-[3px]">
        {title}
        <p class="m-0 fs-13.5 leading-normal text-[var(--sy-text-secondary)]">{body}</p>
      </div>
    </div>
  );

  const copyCard = () => (
    <div class={CARD_CLASS} data-testid={only('relogin-step-copy')}>
      {stepHead(
        'key',
        <h3 class={`m-0 ${TITLE_CLASS}`}>Copy your one-time code</h3>,
        `You'll enter it on ${props.vendor}'s website next.`,
      )}
      <div class="flex flex-wrap items-center gap-3 rounded-[var(--sy-radius-lg)] bg-[var(--sy-surface-well)] py-3.5 pr-3.5 pl-[22px]">
        <code
          ref={live?.codeTextRef}
          class="min-w-0 flex-1 font-mono-ide fs-26 font-semibold tracking-[0.14em] text-[var(--sy-text)] select-all"
          data-testid={only('relogin-user-code')}
        >
          {props.userCode}
        </code>
        <button
          type="button"
          class="sy-btn sy-btn-primary sy-relogin-btn"
          tabindex={ghostTab}
          data-testid={only('relogin-copy-code')}
          data-relogin-focus={only('')}
          onClick={live?.copyCode}
        >
          {glyph(copyState() === 'copied' ? 'check' : 'copy', 16)}
          {copyState() === 'copied' ? 'Copied' : 'Copy code'}
        </button>
      </div>
      <Show when={live && copyState() === 'failed'}>
        <div class="flex flex-wrap items-center justify-between gap-3">
          <p class="m-0 fs-13 text-[var(--sy-text-secondary)]" data-testid="relogin-copy-manual">
            Press {live?.copyShortcut()} to copy it
          </p>
          <button
            type="button"
            class="sy-btn sy-relogin-btn-secondary"
            data-testid="relogin-copy-continue"
            onClick={live?.continueAfterCopy}
          >
            Continue
          </button>
        </div>
      </Show>
      {stepError()}
    </div>
  );

  const openCard = (kind: LoginFlowKind) => {
    const text = () => openStepCopy(kind, props.vendor);
    return (
      <div class={CARD_CLASS} data-testid={only('relogin-step-open')}>
        {stepHead('globe', <h3 class={`m-0 ${TITLE_CLASS}`}>{text().title}</h3>, text().body)}
        <div class="flex flex-col gap-3">
          <div class="flex flex-wrap gap-2.5">
            <a
              class="sy-btn sy-btn-primary sy-relogin-btn no-underline"
              tabindex={ghostTab}
              data-testid={only('relogin-open-url')}
              data-relogin-focus={only('')}
              href={live?.url()}
              target={only('_blank')}
              rel={only('noopener noreferrer')}
              onClick={live?.openUrl}
            >
              Open {hostLabel()}
              {glyph('external-link', 15)}
            </a>
            <button
              type="button"
              class="sy-btn sy-relogin-btn-secondary"
              tabindex={ghostTab}
              data-testid={only('relogin-copy-url')}
              onClick={live?.copyUrl}
            >
              Copy link
            </button>
          </div>
          <p class="m-0 fs-12 text-[var(--sy-text-muted)]">
            Signing in with another browser profile? Copy the link and open it there.
          </p>
        </div>
        {stepError()}
      </div>
    );
  };

  const pasteCard = () => (
    <form
      class={CARD_CLASS}
      data-testid={only('relogin-step-paste')}
      onSubmit={
        live
          ? (ev) => {
              ev.preventDefault();
              live.submitCode();
            }
          : undefined
      }
    >
      {stepHead(
        'clipboard',
        <Show when={live} fallback={<span class={TITLE_CLASS}>Paste your authorization code</span>}>
          <label class={TITLE_CLASS} for="sy-relogin-code-input">
            Paste your authorization code
          </label>
        </Show>,
        `${props.vendor} shows it once you approve.`,
      )}
      <div class="flex gap-2.5">
        <input
          ref={live?.codeInputRef}
          id={only('sy-relogin-code-input')}
          type="text"
          autocomplete="off"
          autocapitalize="off"
          spellcheck="false"
          tabindex={ghostTab}
          data-testid={only('relogin-code-input')}
          data-relogin-focus={only('')}
          class="sy-field h-11 min-w-0 flex-1 px-3.5 font-mono-ide fs-14"
          placeholder="Paste code"
          value={live?.codeInput() ?? ''}
          onInput={live ? (ev) => live.setCodeInput(ev.currentTarget.value) : undefined}
          disabled={!live || submittingCode()}
        />
        <button
          type="submit"
          class={['sy-btn sy-btn-primary sy-relogin-btn', { 'sy-relogin-checking': submittingCode() }]}
          tabindex={ghostTab}
          data-testid={only('relogin-code-submit')}
          disabled={!live || submittingCode() || !live.codeInput().trim()}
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
      {stepError()}
      <div>{openAgain()}</div>
    </form>
  );

  const waitCard = (kind: LoginFlowKind) => (
    <div class={`${CARD_CLASS} items-center text-center`} data-testid={only('relogin-step-wait')}>
      <div
        role={only('status')}
        tabindex={only(-1)}
        data-relogin-focus={only('')}
        class="flex flex-col items-center gap-3.5 outline-none"
      >
        <span
          class="sy-relogin-spinner"
          style={{ width: '34px', height: '34px' }}
          data-testid={only('relogin-spinner')}
          aria-hidden="true"
        />
        <div class="fs-18 font-semibold text-[var(--sy-text)]">Waiting for {props.vendor}…</div>
        <p class="m-0 max-w-[360px] fs-13.5 leading-normal text-[var(--sy-text-secondary)]">
          Finish in your browser. This moves on by itself once {props.vendor} confirms.
        </p>
      </div>
      <Show when={kind === 'device_link' && props.userCode}>
        {(code) => (
          <div
            class="flex items-center gap-2.5 rounded-[10px] bg-[var(--sy-surface-well)] px-3.5 py-2"
            data-testid={only('relogin-check-code')}
          >
            <span class="fs-12.5 text-[var(--sy-text-secondary)]">The page should show</span>
            <code
              class="font-mono-ide fs-15 font-semibold tracking-[0.12em] text-[var(--sy-text)]"
              data-testid={only('relogin-user-code')}
            >
              {code()}
            </code>
          </div>
        )}
      </Show>
      {openAgain()}
      <Show when={kind === 'browser_link'}>
        <div class="flex w-full flex-col items-center gap-2 text-left">
          <button
            type="button"
            class="sy-relogin-quiet fs-12"
            tabindex={ghostTab}
            aria-expanded={only(showCallbackHelper() ? 'true' : 'false')}
            data-testid={only('relogin-callback-toggle')}
            onClick={live?.toggleCallbackHelper}
          >
            {showCallbackHelper()
              ? 'Hide localhost callback relay'
              : 'Browser redirected to a localhost page that failed to load?'}
          </button>
          <Show when={live && showCallbackHelper()}>
            <form
              class="w-full space-y-2 rounded-[var(--sy-radius-md)] bg-[var(--sy-surface-well)] p-3"
              data-testid="relogin-callback-form"
              onSubmit={
                live
                  ? (ev) => {
                      ev.preventDefault();
                      live.submitCallback();
                    }
                  : undefined
              }
            >
              <label class="block fs-12 text-[var(--sy-text-secondary)]" for="sy-relogin-callback">
                Copy the <code class="font-mono-ide">http://localhost:…</code> address from your browser
                and paste it here so Syre can finish signing in.
              </label>
              <div class="flex items-center gap-2">
                <input
                  id="sy-relogin-callback"
                  type="text"
                  autocomplete="off"
                  spellcheck="false"
                  class="sy-field min-w-0 flex-1 font-mono-ide"
                  placeholder="http://localhost:.../callback?code=..."
                  value={live?.callbackInput() ?? ''}
                  onInput={live ? (ev) => live.setCallbackInput(ev.currentTarget.value) : undefined}
                  disabled={live?.submittingCallback()}
                />
                <button
                  type="submit"
                  class="sy-btn sy-btn-soft shrink-0"
                  disabled={!live?.callbackInput().trim() || live.submittingCallback()}
                >
                  {live?.submittingCallback() ? 'Relaying…' : 'Relay'}
                </button>
              </div>
            </form>
          </Show>
        </div>
      </Show>
      {stepError()}
    </div>
  );

  const doneRow = (view: StepView) => (
    <button
      type="button"
      class="sy-relogin-done-row"
      tabindex={ghostTab}
      data-testid={only('relogin-done-row')}
      data-step={only(view.step)}
      onClick={live ? () => live.reopen(view.index) : undefined}
    >
      <span class="text-[var(--sy-green)]">
        {glyph('check', 18)}
      </span>
      <span class="flex-1 fs-13 text-[var(--sy-text-secondary)]">{doneSummary(view.step, props.host)}</span>
      <Show when={view.step === 'copy' && props.userCode}>
        {(code) => <span class="font-mono-ide fs-12 text-[var(--sy-text-secondary)]">{code()}</span>}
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

  const pending = (text: JSX.Element, testId: string) => (
    <div
      class="flex flex-col items-center gap-3.5 pt-10 pb-7"
      role={only('status')}
      data-testid={only(testId)}
    >
      <span
        class="sy-relogin-spinner"
        style={{ width: '28px', height: '28px' }}
        data-testid={only('relogin-spinner')}
        aria-hidden="true"
      />
      <span class="fs-14 text-[var(--sy-text-secondary)]">{text}</span>
    </div>
  );

  return (
    <>
      <Show when={props.state.phase === 'steps' && steps().length > 0}>
        <div class="flex flex-col gap-2 pb-[18px]" data-testid={only('relogin-progress')}>
          <div class="flex gap-1.5" aria-hidden="true">
            <For each={steps()} keyed={false}>
              {(_, i) => (
                <div
                  class={[
                    'h-1 flex-1 rounded-sm transition-colors duration-200',
                    i === props.state.current
                      ? 'bg-[var(--sy-blue)]'
                      : i < props.state.furthest
                        ? 'bg-[var(--sy-green)]'
                        : 'bg-[var(--sy-raised-strong)]',
                  ]}
                  data-state={
                    i === props.state.current ? 'current' : i < props.state.furthest ? 'done' : 'upcoming'
                  }
                />
              )}
            </For>
          </div>
          <div class="fs-11.5 font-medium text-[var(--sy-text-muted)]">
            Step {props.state.current + 1} of {steps().length}
          </div>
        </div>
      </Show>

      <div class="sy-relogin-center flex flex-col gap-2.5">
        <Switch>
          <Match when={props.state.phase === 'starting'}>
            {pending('Getting a sign-in link…', 'relogin-starting')}
          </Match>

          <Match when={props.state.phase === 'steps' && props.state.kind}>
            {(kind) => (
              <div class="flex flex-col gap-2.5" data-testid={only('relogin-flow')}>
                <For each={views()} keyed={(v) => `${v.index}:${v.folded ? 'row' : 'card'}`}>
                  {(view) => (
                    <Show when={view().folded} fallback={stepCard(view().step, kind())}>
                      {doneRow(view())}
                    </Show>
                  )}
                </For>
              </div>
            )}
          </Match>

          <Match when={props.state.phase === 'finishing'}>
            {pending(<>Checking {props.label}'s sign-in…</>, 'relogin-finishing')}
          </Match>

          <Match when={props.state.phase === 'success'}>
            <div
              class="flex flex-col items-center gap-3 pt-7 pb-3 text-center"
              role={only('status')}
              data-testid={only('relogin-success')}
            >
              <div class="flex h-16 w-16 items-center justify-center rounded-full bg-[var(--sy-green-soft)] text-[var(--sy-green)]">
                {glyph('check', 32)}
              </div>
              <div class="fs-18 font-semibold text-[var(--sy-text)]">{props.label} is connected</div>
              <div class="fs-13.5 text-[var(--sy-text-secondary)]">Saved to Agents.</div>
            </div>
          </Match>
        </Switch>
      </div>
    </>
  );
}
