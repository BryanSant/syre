import { For, Match, Show, Switch, createMemo, createSignal, onSettled } from 'solid-js';
import { useApp } from '../core/app-context';
import {
  AGENT_CLIS,
  type AgentCli,
  type AgentUpdateEntry,
  type AgentUpdateFleetStatus,
  type AgentUpdateSettings as AgentUpdateSettingsModel,
  agentUpdateStateLabel,
} from '../core/models/agent-update.models';

/** The settings with the opt-out in AGENT_CLIS order, so a save sends a stable list. */
function normalize(s: AgentUpdateSettingsModel): AgentUpdateSettingsModel {
  const off = s.opt_out ?? [];
  return {
    enabled: s.enabled,
    interval_hours: s.interval_hours || 6,
    opt_out: AGENT_CLIS.map((a) => a.id).filter((id) => off.includes(id)),
  };
}

/**
 * Settings → Agent CLI updates (docs/design/agent-cli-updates.md): the fleet-wide switch,
 * how often the hub checks, and the agents Syre never auto-updates. A machine's own
 * opt-out is in its policy (MachinePolicyEditor); each machine's state shows under its
 * agent.
 */
export function AgentUpdateSettings() {
  const app = useApp();

  const [draft, setDraft] = createSignal<AgentUpdateSettingsModel | null>(null);
  const [entries, setEntries] = createSignal<AgentUpdateEntry[]>([]);
  const [saving, setSaving] = createSignal(false);
  const [note, setNote] = createSignal('');
  const [error, setError] = createSignal('');

  const byAgent = createMemo(() => {
    const out = new Map<AgentCli, AgentUpdateEntry[]>();
    for (const e of entries()) out.set(e.agent, [...(out.get(e.agent) ?? []), e]);
    return out;
  });

  function load(st: AgentUpdateFleetStatus): void {
    setDraft(normalize(st.settings));
    setEntries(st.entries ?? []);
  }

  onSettled(() => {
    let active = true;
    void app.api
      .getAgentUpdates()
      .then((st) => {
        if (active) load(st);
      })
      .catch((e) => {
        if (active) setError(e instanceof Error ? e.message : 'Could not load agent CLI updates');
      });
    return () => {
      active = false;
    };
  });

  function edit(next: Partial<AgentUpdateSettingsModel>): void {
    setDraft((d) => (d ? { ...d, ...next } : d));
    setNote('');
  }

  function setAgent(id: AgentCli, on: boolean): void {
    setDraft((d) => {
      if (!d) return d;
      const rest = d.opt_out.filter((x) => x !== id);
      return { ...d, opt_out: on ? rest : [...rest, id] };
    });
    setNote('');
  }

  async function save(): Promise<void> {
    const d = draft();
    if (!d) return;
    setSaving(true);
    setError('');
    try {
      load(await app.api.putAgentUpdateSettings(normalize(d)));
      setNote('Saved');
    } catch (e) {
      setError(e instanceof Error ? e.message : 'Could not save agent CLI updates');
    } finally {
      setSaving(false);
    }
  }

  return (
    <section
      id="settings-agent-updates"
      class="rounded-[var(--sy-radius-lg)] bg-[var(--sy-surface-card)] p-4 space-y-3 fs-12"
      data-testid="settings-agent-updates"
      aria-labelledby="sy-agent-updates-title"
    >
      <div
        id="sy-agent-updates-title"
        class="fs-11 font-semibold uppercase tracking-wider text-[var(--sy-text-muted)]"
      >
        Agent CLI updates
      </div>
      <p class="m-0 fs-11.5 text-[var(--sy-text-muted)]">
        Syre updates the coding-agent CLIs on every machine while no session runs them, one
        machine at a time, through the installer that put each one there.
      </p>

      <Switch>
        <Match when={draft()}>
          {(d) => (
            <>
              <div class="grid grid-cols-[1fr_auto] items-center gap-2">
                <label for="sy-agent-updates-enabled" class="text-[var(--sy-text)]">
                  Keep agent CLIs up to date
                </label>
                <input
                  id="sy-agent-updates-enabled"
                  type="checkbox"
                  role="switch"
                  data-testid="agent-updates-enabled"
                  checked={d().enabled}
                  onChange={(e) => edit({ enabled: e.currentTarget.checked })}
                />
                <label for="sy-agent-updates-interval" class="text-[var(--sy-text)]">
                  Check every
                </label>
                <span class="flex items-center gap-1.5">
                  <input
                    id="sy-agent-updates-interval"
                    type="number"
                    min="1"
                    max="168"
                    class="sy-field sy-field-sm w-20 font-mono-ide"
                    data-testid="agent-updates-interval"
                    value={d().interval_hours}
                    disabled={!d().enabled}
                    onInput={(e) =>
                      edit({ interval_hours: Math.round(Number(e.currentTarget.value)) || 0 })
                    }
                  />
                  <span class="fs-10.5 text-[var(--sy-text-muted)]">hours</span>
                </span>
              </div>

              <fieldset
                class="m-0 p-0 border-0 space-y-1.5"
                data-testid="agent-updates-agents"
                disabled={!d().enabled}
              >
                <legend class="mb-1 text-[var(--sy-text-secondary)]">
                  Per agent, on every machine
                </legend>
                <For each={AGENT_CLIS}>
                  {(a) => (
                    <div class="flex flex-col gap-0.5">
                      <label class="flex items-center justify-between gap-2">
                        <span class="text-[var(--sy-text)]">{a.label}</span>
                        <input
                          type="checkbox"
                          role="switch"
                          data-testid={`agent-updates-agent-${a.id}`}
                          aria-label={`Auto-update ${a.label}`}
                          checked={!d().opt_out.includes(a.id)}
                          onChange={(e) => setAgent(a.id, e.currentTarget.checked)}
                        />
                      </label>
                      <Show when={byAgent().get(a.id)}>
                        {(list) => (
                          <ul
                            class="m-0 p-0 list-none flex flex-wrap gap-x-3 fs-10.5 text-[var(--sy-text-muted)]"
                            data-testid={`agent-updates-machines-${a.id}`}
                          >
                            <For each={list()} keyed={(e) => e.worker_id}>
                              {(e) => (
                                <li title={e().detail || undefined}>
                                  {e().worker_name || e().worker_id}:{' '}
                                  {agentUpdateStateLabel(e().state)}
                                  {e().version ? ` (${e().version})` : ''}
                                </li>
                              )}
                            </For>
                          </ul>
                        )}
                      </Show>
                    </div>
                  )}
                </For>
                <p class="m-0 fs-10.5 text-[var(--sy-text-muted)]">
                  To turn one agent off on one machine, edit that machine&apos;s policy.
                </p>
              </fieldset>

              <div class="flex items-center gap-2">
                <button
                  type="button"
                  class="sy-btn sy-btn-sm sy-btn-primary"
                  data-testid="agent-updates-save"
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

export default AgentUpdateSettings;
