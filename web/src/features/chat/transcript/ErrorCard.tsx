import { For, Show, createEffect, createMemo, createSignal } from 'solid-js';
import { useApp } from '../../../core/app-context';
import type { AgentAccount, AgentChatError } from '../../../core/models/agent-chat.models';
import { formatCountdown, formatResetTime, outOfUsageText } from '../../../core/models/agent-usage';
import { DisclosureButton } from '../../../shared/disclosure/Disclosure';
import { Icon } from '../../../shared/Icon';
import { safeHttpUrl } from '../../../shared/safe-url';
import { Collapse } from '../../../shared/motion/Collapse';
import { reloginRequest } from '../relogin.service';

export interface ErrorCardView {
  icon: string;
  title: string;
  detail: string;
  tone: 'red' | 'amber';
}

/** Headline per AgentChatError.kind (pure, for tests). */
export function errorCardView(
  err: AgentChatError,
  ctx: { agent?: string; accountLabel?: string; now?: Date } = {},
): ErrorCardView {
  const who = ctx.accountLabel || ctx.agent || 'The agent';
  const now = ctx.now ?? new Date();
  switch (err.kind) {
    case 'usage_limit':
      return {
        icon: 'clock',
        title: outOfUsageText(err.window, err.resets_at, now),
        detail: err.resets_at ? '' : err.message,
        tone: 'amber',
      };
    case 'auth':
      return {
        icon: 'key',
        title: `${who} needs you to sign in again`,
        detail: err.message,
        tone: 'red',
      };
    case 'exit':
      return {
        icon: 'alert',
        title: `${ctx.agent || 'The agent'} exited${err.exit_code !== undefined && err.exit_code !== null ? ` with code ${err.exit_code}` : ''}`,
        detail: err.message,
        tone: 'red',
      };
    case 'timeout':
      return {
        icon: 'clock',
        title: 'No progress for a while',
        detail:
          err.message ||
          'The agent has not reported anything recently. It may still be working.',
        tone: 'amber',
      };
    case 'rate_limit':
      return { icon: 'clock', title: 'The service is busy', detail: err.message, tone: 'amber' };
    case 'not_installed':
      return {
        icon: 'alert',
        title: `${ctx.agent || 'The agent'} is not installed on this machine`,
        detail: err.message,
        tone: 'red',
      };
    case 'model':
      return {
        icon: 'alert',
        title: 'That model is not available',
        detail: `${err.message} Pick another model below.`,
        tone: 'red',
      };
    case 'protocol':
      return {
        icon: 'alert',
        title: 'The agent sent something Syre could not read',
        detail: err.message,
        tone: 'red',
      };
    default:
      return { icon: 'alert', title: 'Something went wrong', detail: err.message, tone: 'red' };
  }
}

export interface ErrorCardProps {
  error: AgentChatError;
  agent?: string;
  accountLabel?: string;
  accountId?: string;
  /** Other logged-in accounts of the same agent. */
  alternatives?: readonly AgentAccount[];
  onRetry?: () => void;
  onSwitchAccount?: (account: AgentAccount) => void;
  onKeepWaiting?: () => void;
  onStop?: () => void;
  class?: string;
}

/** A classified failure with the action that fixes it. */
export function ErrorCard(props: ErrorCardProps) {
  const app = useApp();
  const [showStderr, setShowStderr] = createSignal(false);

  const account = createMemo(() =>
    props.accountId ? app.agentAccounts.find(props.accountId) : undefined,
  );
  const view = createMemo(() =>
    errorCardView(props.error, {
      agent: props.agent ?? '',
      accountLabel: props.accountLabel ?? '',
    }),
  );
  // The countdown ticks while the limit has not reset yet.
  const [now, setNow] = createSignal(new Date());
  createEffect(
    () => props.error.resets_at,
    (resetsAt) => {
      setNow(new Date());
      if (!resetsAt || !(Date.parse(resetsAt) > Date.now())) return;
      const t = setInterval(() => setNow(new Date()), 30_000);
      return () => clearInterval(t);
    },
  );
  const countdown = createMemo(() => formatCountdown(props.error.resets_at, now()));
  const resetAt = createMemo(() => formatResetTime(props.error.resets_at));
  const alternatives = () => props.alternatives ?? [];

  const hasActions = createMemo(() => {
    const e = props.error;
    return (
      e.kind === 'timeout' ||
      !!e.retryable ||
      !!safeHttpUrl(e.billing_url) ||
      ((e.kind === 'usage_limit' || e.kind === 'rate_limit') && alternatives().length > 0)
    );
  });

  const signIn = (a: AgentAccount) => {
    app.relogin.show(reloginRequest(a));
  };

  return (
    <section
      role="alert"
      class={[
        'rounded-[var(--sy-radius-lg)] p-3.5 space-y-2.5',
        {
          'bg-[var(--sy-red-soft)]': view().tone === 'red',
          'bg-[var(--sy-amber-soft)]': view().tone === 'amber',
        },
        props.class,
      ]}
      data-error-kind={props.error.kind}
    >
      <div class="flex items-start gap-2.5">
        <span
          class={[
            'mt-0.5 shrink-0',
            {
              'text-[var(--sy-red)]': view().tone === 'red',
              'text-[var(--sy-amber)]': view().tone === 'amber',
            },
          ]}
        >
          <Icon name={view().icon} size={16} />
        </span>
        <div class="flex-1 min-w-0">
          <h2
            class="fs-13 font-semibold text-[var(--sy-text)] leading-snug"
            data-testid="error-title"
          >
            {view().title}
          </h2>
          <Show when={props.error.kind === 'usage_limit' && props.error.resets_at}>
            <div class="fs-12 text-[#f3d29b]" data-testid="error-reset">
              Resets {countdown()} · {resetAt()}
            </div>
          </Show>
          <Show when={view().detail && view().detail !== view().title}>
            <p class="mt-0.5 fs-12 text-[var(--sy-text-secondary)] break-words">{view().detail}</p>
          </Show>
        </div>
      </div>

      <Show when={props.error.kind === 'auth'}>
        <Show
          when={account()}
          fallback={
            <p class="fs-11.5 text-[var(--sy-text-secondary)]">
              Add a subscription in{' '}
              <a href="/subscriptions" class="text-[var(--sy-blue)]" data-testid="error-subscriptions-link">
                Subscriptions
              </a>
              .
            </p>
          }
        >
          {(a) => (
            <Show
              when={a().auth?.method !== 'api_key'}
              fallback={
                <p class="fs-11.5 text-[var(--sy-text-secondary)]">
                  Update your API key in{' '}
                  <a href="/subscriptions" class="text-[var(--sy-blue)]" data-testid="error-subscriptions-link">
                    Subscriptions
                  </a>
                  .
                </p>
              }
            >
              <div class="flex flex-wrap items-center gap-1.5">
                <button
                  type="button"
                  class="sy-btn sy-btn-sm sy-btn-soft"
                  data-testid="error-sign-in"
                  onClick={() => signIn(a())}
                >
                  <Icon name="key" size={13} />
                  Sign in again
                </button>
              </div>
            </Show>
          )}
        </Show>
      </Show>

      <Show when={props.error.kind === 'exit' && props.error.stderr}>
        {(stderr) => (
          <div>
            <DisclosureButton
              class="sy-btn sy-btn-sm gap-1.5"
              expanded={showStderr()}
              onClick={() => setShowStderr((v) => !v)}
            >
              Error output
            </DisclosureButton>
            <Collapse when={showStderr()}>
              <pre
                class="mt-1.5 max-h-60 overflow-auto rounded-[var(--sy-radius-md)] bg-[var(--sy-surface-well)] p-2.5 font-mono-ide fs-11 text-[var(--sy-text-code)] whitespace-pre-wrap break-words"
                data-testid="error-stderr"
              >
                {stderr()}
              </pre>
            </Collapse>
          </div>
        )}
      </Show>

      <Show when={hasActions()}>
        <div class="flex flex-wrap items-center gap-1.5">
          <Show when={safeHttpUrl(props.error.billing_url)}>
            {(url) => (
              <a
                href={url()}
                target="_blank"
                rel="noopener noreferrer"
                class="sy-btn sy-btn-sm sy-btn-soft"
                data-testid="error-top-up"
              >
                Top up credits →
              </a>
            )}
          </Show>
          <Show when={props.error.kind === 'usage_limit' || props.error.kind === 'rate_limit'}>
            <For each={alternatives()} keyed={(alt) => alt.id}>
              {(alt) => (
                <button
                  type="button"
                  class="sy-btn sy-btn-sm sy-btn-soft"
                  data-switch={alt().id}
                  onClick={() => props.onSwitchAccount?.(alt())}
                >
                  <Icon name={alt().agent} size={14} />
                  Switch to {alt().label}
                </button>
              )}
            </For>
          </Show>
          <Show when={props.error.kind === 'timeout'}>
            <button
              type="button"
              class="sy-btn sy-btn-sm sy-btn-soft"
              onClick={() => props.onKeepWaiting?.()}
            >
              Keep waiting
            </button>
            <button
              type="button"
              class="sy-btn sy-btn-sm sy-btn-danger"
              onClick={() => props.onStop?.()}
            >
              Stop
            </button>
          </Show>
          <Show when={props.error.retryable && props.error.kind !== 'timeout'}>
            <button
              type="button"
              class="sy-btn sy-btn-sm sy-btn-soft"
              onClick={() => props.onRetry?.()}
            >
              <Icon name="refresh" size={14} />
              Retry
            </button>
          </Show>
        </div>
      </Show>
    </section>
  );
}

export default ErrorCard;
