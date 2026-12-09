import { For, Match, Show, Switch, createMemo, createSignal, onSettled } from 'solid-js';
import { useApp } from '../core/app-context';
import {
  AGENT_CLIS,
  type AgentCli,
  type AgentPinDraft,
  type AgentUpdateEntry,
  type AgentUpdateSettings as AgentUpdateSettingsModel,
  agentUpdateStateLabel,
  pinDrafts,
  pinsFromDrafts,
} from '../core/models/agent-update.models';
import { AgentPinPicker } from '../shared/AgentPinPicker';

interface Draft {
  enabled: boolean;
  interval_hours: number;
  pins: Record<AgentCli, AgentPinDraft>;
}

function draftOf(s: AgentUpdateSettingsModel): Draft {
  return { enabled: s.enabled, interval_hours: s.interval_hours || 6, pins: pinDrafts(s.pin) };
}

/** A machine's line under its agent: its state, version and where a pin comes from. */
export function entryLine(e: AgentUpdateEntry): string {
  const who = e.worker_name || e.worker_id;
  const ver = e.version ? ` (${e.version})` : '';
  const here = e.pin_scope === 'machine' && e.state !== 'rolled_back' ? ', this machine' : '';
  return `${who}: ${agentUpdateStateLabel(e.state)}${ver}${here}`;
}

/**
 * Settings → Agent CLI updates (docs/design/agent-cli-updates.md): the fleet-wide switch,
 * how often the hub checks, and each agent's pin on every machine. Updates are automatic;
 * pinning is how a version is kept. A machine's own pins are in its policy
 * (MachinePolicyEditor). Each machine's state shows under its agent and follows the hub's
 * agent_update.status frames live.
 */
export function AgentUpdateSettings() {
  const app = useApp();
  const store = app.agentUpdates;

  const [draft, setDraft] = createSignal<Draft | null>(null);
  const [saving, setSaving] = createSignal(false);
  const [note, setNote] = createSignal('');
  const [error, setError] = createSignal('');

  const byAgent = createMemo(() => {
    const out = new Map<AgentCli, AgentUpdateEntry[]>();
    for (const e of store.status()?.entries ?? []) out.set(e.agent, [...(out.get(e.agent) ?? []), e]);
    return out;
  });

  onSettled(() => {
    let active = true;
    void store.load().then(() => {
      if (!active) return;
      const st = store.status();
      if (st) setDraft(draftOf(st.settings));
      else setError(store.error() || 'Could not load agent CLI updates');
    });
    return () => {
      active = false;
    };
  });

  function edit(next: Partial<Draft>): void {
    setDraft((d) => (d ? { ...d, ...next } : d));
    setNote('');
  }

  function setPin(id: AgentCli, pin: AgentPinDraft): void {
    setDraft((d) => (d ? { ...d, pins: { ...d.pins, [id]: pin } } : d));
    setNote('');
  }

  async function save(): Promise<void> {
    const d = draft();
    if (!d) return;
    const res = pinsFromDrafts(d.pins);
    if ('error' in res) {
      setError(res.error);
      return;
    }
    setSaving(true);
    setError('');
    try {
      await store.save({ enabled: d.enabled, interval_hours: d.interval_hours || 6, pin: res.pins });
      const st = store.status();
      if (st) setDraft(draftOf(st.settings));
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
        Syre updates the coding-agent CLIs on every machine as soon as a release is out, while
        no session runs them, one machine at a time. It keeps the version that worked and rolls
        back to it when a new one fails its health check. Pin an agent to keep a version.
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

              <fieldset class="m-0 p-0 border-0 space-y-2" data-testid="agent-updates-agents">
                <legend class="mb-1 text-[var(--sy-text-secondary)]">
                  Per agent, on every machine
                </legend>
                <For each={AGENT_CLIS}>
                  {(a) => (
                    <div class="flex flex-col gap-0.5">
                      <div class="flex flex-wrap items-center justify-between gap-2">
                        <span class="text-[var(--sy-text)]">{a.label}</span>
                        <AgentPinPicker
                          label={a.label}
                          value={d().pins[a.id]}
                          unpinnedLabel="Auto-update"
                          testId={`agent-updates-pin-${a.id}`}
                          onChange={(p) => setPin(a.id, p)}
                        />
                      </div>
                      <Show when={byAgent().get(a.id)}>
                        {(list) => (
                          <ul
                            class="m-0 p-0 list-none flex flex-wrap gap-x-3 fs-10.5 text-[var(--sy-text-muted)]"
                            data-testid={`agent-updates-machines-${a.id}`}
                          >
                            <For each={list()} keyed={(e) => e.worker_id}>
                              {(e) => (
                                <li
                                  title={e().detail || undefined}
                                  data-testid={`agent-updates-entry-${e().worker_id}-${a.id}`}
                                  data-state={e().state}
                                  class={{
                                    'text-[var(--sy-red)]': e().state === 'failed',
                                    'text-[var(--sy-amber)]': e().state === 'rolled_back',
                                  }}
                                >
                                  {entryLine(e())}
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
                  To pin an agent on one machine, edit that machine&apos;s policy. A machine
                  that rolls back is pinned there to the version that works.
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
                    <span class="fs-11 text-[var(--sy-green)]" role="status">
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
