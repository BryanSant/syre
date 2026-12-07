import { For, Match, Show, Switch, createMemo, createSignal, onSettled } from 'solid-js';
import { useApp } from '../core/app-context';
import type {
  ShellPolicyMode,
  ShellPolicySettings as ShellPolicySettingsModel,
} from '../core/models/activity.models';
import { Tooltip } from '../shared/Tooltip';

/** The modes, in the order offered, with what each one does in plain words. */
export const SHELL_POLICY_MODES: ReadonlyArray<{
  id: ShellPolicyMode;
  label: string;
  hint: (minutes: number) => string;
}> = [
  {
    id: 'remind',
    label: 'Remind me',
    hint: (m) =>
      `After ${m} min idle, one Decisions item per session: Kill all, Ask agent to clean up, or Keep running.`,
  },
  {
    id: 'ask',
    label: 'Ask the agent',
    hint: () =>
      'When a session ends with shells left, Syre asks its agent once to stop what it started (not while you are in control).',
  },
  {
    id: 'stop',
    label: 'Stop after idle',
    hint: (m) =>
      `Kills the shells of a session idle for ${m} min, audit-logged. Never when it is pinned with Keep.`,
  },
];

export function shellModeLabel(mode: string): string {
  return SHELL_POLICY_MODES.find((m) => m.id === mode)?.label ?? mode;
}

function normalize(p: ShellPolicySettingsModel): ShellPolicySettingsModel {
  return {
    mode: p.mode || 'remind',
    idle_minutes: p.idle_minutes || 30,
    projects: { ...(p.projects ?? {}) },
  };
}

/**
 * Settings → Shells left running (SYR-DCEZV): what Syre does about shells (dev servers,
 * watchers) a finished session leaves running: a global mode and idle period, and a mode
 * per project.
 */
export function ShellPolicySettings() {
  const app = useApp();

  const [draft, setDraft] = createSignal<ShellPolicySettingsModel | null>(null);
  const [saving, setSaving] = createSignal(false);
  const [note, setNote] = createSignal('');
  const [error, setError] = createSignal('');

  const projects = createMemo(() =>
    [...app.fleet.projects()].sort((a, b) => a.name.localeCompare(b.name)),
  );
  const overrides = createMemo(
    () => Object.values(draft()?.projects ?? {}).filter(Boolean).length,
  );
  const hint = createMemo(() => {
    const d = draft();
    const m = SHELL_POLICY_MODES.find((x) => x.id === d?.mode);
    return m && d ? m.hint(d.idle_minutes) : '';
  });

  onSettled(() => {
    let active = true;
    void app.api
      .getShellPolicy()
      .then((res) => {
        if (active) setDraft(normalize(res));
      })
      .catch((e) => {
        if (active) {
          setError(e instanceof Error ? e.message : 'Could not load the shell policy');
        }
      });
    return () => {
      active = false;
    };
  });

  function setMode(mode: ShellPolicyMode): void {
    setDraft((d) => (d ? { ...d, mode } : d));
    setNote('');
  }

  function setIdle(v: string): void {
    setDraft((d) => (d ? { ...d, idle_minutes: Math.round(Number(v)) || 0 } : d));
    setNote('');
  }

  function setProject(id: string, mode: ShellPolicyMode | ''): void {
    setDraft((d) => {
      if (!d) return d;
      const next = { ...d.projects };
      if (mode) next[id] = mode;
      else delete next[id];
      return { ...d, projects: next };
    });
    setNote('');
  }

  async function save(): Promise<void> {
    const d = draft();
    if (!d) return;
    setSaving(true);
    setError('');
    try {
      setDraft(normalize(await app.api.setShellPolicy(d)));
      setNote('Saved');
    } catch (e) {
      setError(e instanceof Error ? e.message : 'Could not save the shell policy');
    } finally {
      setSaving(false);
    }
  }

  return (
    <section
      class="rounded-[var(--sy-radius-lg)] bg-[var(--sy-surface-card)] p-4 space-y-3 fs-12"
      data-testid="settings-shells"
      aria-labelledby="sy-shells-title"
    >
      <div
        id="sy-shells-title"
        class="fs-11 font-semibold uppercase tracking-wider text-[var(--sy-text-muted)]"
      >
        Shells left running
      </div>
      <p class="m-0 fs-11.5 text-[var(--sy-text-muted)]">
        Dev servers and watchers a session started and left running after it ended.
      </p>

      <Switch>
        <Match when={draft()}>
          {(d) => (
            <>
              <div class="grid grid-cols-[1fr_auto] items-center gap-2">
                <label for="sy-shells-mode" class="text-[var(--sy-text)]">
                  By default
                </label>
                <select
                  id="sy-shells-mode"
                  class="sy-field sy-field-sm w-44"
                  data-testid="shells-mode"
                  value={d().mode}
                  onChange={(e) => setMode(e.currentTarget.value as ShellPolicyMode)}
                >
                  <For each={SHELL_POLICY_MODES}>
                    {(m) => (
                      <option value={m.id} selected={m.id === d().mode}>
                        {m.label}
                      </option>
                    )}
                  </For>
                </select>
                <label for="sy-shells-idle" class="text-[var(--sy-text)]">
                  Idle period
                </label>
                <span class="flex items-center gap-1.5">
                  <input
                    id="sy-shells-idle"
                    type="number"
                    min="1"
                    max="10080"
                    class="sy-field sy-field-sm w-20 font-mono-ide"
                    data-testid="shells-idle"
                    value={d().idle_minutes}
                    onInput={(e) => setIdle(e.currentTarget.value)}
                  />
                  <span class="fs-10.5 text-[var(--sy-text-muted)]">min</span>
                </span>
              </div>

              <p
                class="m-0 fs-11.5 leading-relaxed text-[var(--sy-text-secondary)]"
                data-testid="shells-hint"
              >
                {hint()}
              </p>

              <Show when={projects().length > 0}>
                <details
                  class="rounded-[var(--sy-radius-md)] bg-[var(--sy-surface-card)]"
                  data-testid="shells-projects"
                  open={overrides() > 0}
                >
                  <summary class="cursor-pointer list-none px-3 py-2 fs-12 text-[var(--sy-text-secondary)] hover:text-[var(--sy-text)]">
                    Per project{overrides() ? ` (${overrides()} set)` : ''}
                  </summary>
                  <div class="px-3 pb-3 space-y-1.5">
                    <For each={projects()} keyed={(p) => p.id}>
                      {(p) => (
                        <label class="flex items-center gap-2">
                          <Tooltip text={p().name} triggerClass="flex-1 min-w-0">
                            <span class="truncate text-[var(--sy-text)]">{p().name}</span>
                          </Tooltip>
                          <select
                            class="sy-field sy-field-sm w-44"
                            data-testid={`shells-project-${p().sid}`}
                            value={d().projects[p().id] || ''}
                            onChange={(e) =>
                              setProject(p().id, e.currentTarget.value as ShellPolicyMode | '')
                            }
                          >
                            <option value="" selected={!d().projects[p().id]}>
                              Default ({shellModeLabel(d().mode)})
                            </option>
                            <For each={SHELL_POLICY_MODES}>
                              {(m) => (
                                <option value={m.id} selected={d().projects[p().id] === m.id}>
                                  {m.label}
                                </option>
                              )}
                            </For>
                          </select>
                        </label>
                      )}
                    </For>
                  </div>
                </details>
              </Show>

              <div class="flex items-center gap-2">
                <button
                  type="button"
                  class="sy-btn sy-btn-sm sy-btn-primary"
                  data-testid="shells-save"
                  disabled={saving()}
                  onClick={() => void save()}
                >
                  Save
                </button>
                <Show when={note()}>
                  {(msg) => (
                    <span class="fs-11 text-[#9ece6a]" role="status">
                      {msg()}
                    </span>
                  )}
                </Show>
              </div>
            </>
          )}
        </Match>
        <Match when={!error()}>
          <p class="m-0 text-[var(--sy-text-muted)]">Loading…</p>
        </Match>
      </Switch>

      <Show when={error()}>
        {(err) => (
          <p class="m-0 fs-11.5 text-[var(--sy-red)]" role="alert">
            {err()}
          </p>
        )}
      </Show>
    </section>
  );
}

export default ShellPolicySettings;
