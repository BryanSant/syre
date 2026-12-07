import { Match, Show, Switch, createEffect, createMemo, createSignal } from 'solid-js';
import { BRANCH_VARS, branchTemplateError, renderBranch } from './branch-template';

function slug(s: string): string {
  return s
    .toLowerCase()
    .replace(/[^a-z0-9]+/g, '-')
    .replace(/^-+|-+$/g, '');
}

const VARS_HINT = BRANCH_VARS.map((v) => `{${v}}`).join(' ');

export interface BranchTemplateInputProps {
  value?: string;
  placeholder?: string;
  label?: string;
  testId?: string;
  /** What `{user}` means (the hub's user), for the live preview. */
  user?: string;
  projectName?: string;
  /** Emitted with a valid template when the field is committed (Enter or blur/change). */
  onValueChange?: (template: string) => void;
  class?: string;
}

/**
 * A branch-name template field with a live preview, for the fleet default in Settings
 * and a project's own in Projects. Empty means "the default" (placeholder).
 */
export function BranchTemplateInput(props: BranchTemplateInputProps) {
  const [draft, setDraft] = createSignal('');

  const placeholder = createMemo(() => props.placeholder ?? '{type}/{ref}-{slug}');
  const label = createMemo(() => props.label ?? 'Branch name template');
  const testId = createMemo(() => props.testId ?? 'branch-template');

  // Through a memo, so a parent that rebuilds its value does not wipe a template being typed.
  const value = createMemo(() => props.value ?? '');
  createEffect(
    value,
    (val) => {
      setDraft(val);
    },
  );

  const error = createMemo(() => branchTemplateError(draft().trim()));

  const preview = createMemo(() =>
    renderBranch(draft().trim() || placeholder(), {
      type: 'feat',
      ref: 'SYR-A1B23',
      sid: 'ia1b2c',
      slug: 'fix-login-redirect',
      user: props.user ?? '',
      project: props.projectName ? slug(props.projectName) : 'web',
      date: new Date().toISOString().slice(0, 10),
    }),
  );

  const commit = () => {
    const v = draft().trim();
    if (error() || v === (props.value ?? '')) return;
    props.onValueChange?.(v);
  };

  return (
    <div class={['space-y-1', props.class]}>
      <input
        type="text"
        class="sy-field sy-field-sm font-mono-ide w-full"
        spellcheck="false"
        autocomplete="off"
        placeholder={placeholder()}
        aria-label={label()}
        aria-invalid={error() ? 'true' : undefined}
        data-testid={testId()}
        value={draft()}
        onInput={(ev) => setDraft(ev.currentTarget.value)}
        onChange={commit}
        onKeyDown={(ev) => {
          if (ev.key === 'Enter') commit();
        }}
      />
      <Switch>
        <Match when={error()}>
          {(err) => (
            <p
              class="m-0 fs-11 text-[var(--sy-red)]"
              role="alert"
              data-testid={`${testId()}-error`}
            >
              {err()}
            </p>
          )}
        </Match>
        <Match when={preview()}>
          {(p) => (
            <p
              class="m-0 fs-11 text-[var(--sy-text-muted)]"
              data-testid={`${testId()}-preview`}
            >
              e.g. <code class="font-mono-ide text-[var(--sy-text-secondary)]">{p()}</code>
            </p>
          )}
        </Match>
      </Switch>
      <Show when={VARS_HINT}>
        <p class="m-0 fs-10.5 text-[var(--sy-text-muted)]">{VARS_HINT}</p>
      </Show>
    </div>
  );
}

export default BranchTemplateInput;
