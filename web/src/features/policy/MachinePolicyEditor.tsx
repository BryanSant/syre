import { For, Match, Show, Switch, createEffect, createMemo, createSignal } from 'solid-js';
import { useApp } from '../../core/app-context';
import { AGENT_CLIS, type AgentCli, type AgentPinDraft } from '../../core/models/agent-update.models';
import type { MachineMeters as Meters, MachinePolicy, WorkClass, Worker } from '../../core/models/syre.models';
import { AgentPinPicker } from '../../shared/AgentPinPicker';
import { MachineMeters } from '../../shared/MachineMeters';
import { SHARE_PRESETS } from '../../shared/share-logic';
import {
  DAYS,
  type PolicyDraft,
  WORK_CLASSES,
  draftFromPolicy,
  policyFromDraft,
  roleAllows,
  roleWork,
  timeZones,
} from './machine-policy';
import { errorText } from '../../shared/error-text';

export interface MachinePolicyEditorProps {
  worker: Worker;
  class?: string;
}

/**
 * A machine's policy (SYR-V4RER): every field of `protocol.MachinePolicy` except the role,
 * which machine detail edits on its own row. Saved with `PUT /api/workers/{id}/policy`;
 * the hub's validation errors show here.
 */
export function MachinePolicyEditor(props: MachinePolicyEditorProps) {
  const app = useApp();

  const zones = timeZones();
  const [draft, setDraft] = createSignal<PolicyDraft>(draftFromPolicy(null));
  const [busy, setBusy] = createSignal(false);
  const [error, setError] = createSignal('');
  const [saved, setSaved] = createSignal(false);

  let loadedFor = '';

  /** The role (edited on machine detail's own row): it sets the default work. */
  const role = createMemo(() => props.worker.policy?.role || 'dedicated');
  /**
   * The meters under the draft policy, from the hub (the same computation as the live
   * meters, with the draft in place of the saved policy); null until the first answer.
   * Asked again when the draft changes and with each heartbeat (the meters change).
   */
  const [preview, setPreview] = createSignal<Meters | null>(null);
  const draftPolicy = createMemo(() => policyFromDraft(draft(), props.worker.policy).policy ?? null);
  let previewSeq = 0;
  createEffect(
    () => ({ id: props.worker.id, policy: draftPolicy(), live: props.worker.meters }),
    ({ id, policy }) => {
      if (!policy) return;
      const seq = ++previewSeq;
      const timer = setTimeout(() => {
        void app.api
          .previewWorkerMeters(id, policy)
          .then((m) => {
            if (seq === previewSeq) setPreview(m);
          })
          .catch(() => {
            // An invalid draft: the save shows the hub's error; keep the last preview.
          });
      }, 200);
      return () => clearTimeout(timer);
    },
  );

  // Seed from the machine's policy when it changes machine (not on every heartbeat).
  createEffect(
    () => props.worker.id,
    (workerId) => {
      if (workerId === loadedFor) return;
      loadedFor = workerId;
      setDraft(draftFromPolicy(props.worker.policy));
      setError('');
    },
  );

  // A role change resets the allowed work (machine detail drops it): show the new
  // role's defaults rather than the old role's list.
  createEffect(
    () => role(),
    () => {
      const work = props.worker.policy?.allowed_work ?? [];
      setDraft((d) => ({ ...d, allowedWork: [...work] }));
    },
  );

  function set<K extends keyof PolicyDraft>(key: K, value: PolicyDraft[K]): void {
    setDraft((d) => ({ ...d, [key]: value }));
    setSaved(false);
  }

  /** Whether the role lets the machine run `id` at all. */
  function canRun(id: WorkClass): boolean {
    return roleAllows(role(), id);
  }

  /** No class picked means the role's defaults. */
  function workOn(id: WorkClass): boolean {
    if (!canRun(id)) return false;
    const w = draft().allowedWork;
    return (w.length ? w : roleWork(role())).includes(id);
  }

  function toggleWork(id: WorkClass, on: boolean): void {
    const defaults = roleWork(role());
    const cur = draft().allowedWork.length ? draft().allowedWork : defaults;
    const next = WORK_CLASSES.map((c) => c.id).filter(
      (x) => (x === id ? on : cur.includes(x)) && canRun(x),
    );
    const same = next.length === defaults.length && next.every((x) => defaults.includes(x));
    set('allowedWork', same ? [] : next);
  }

  function setAgentPin(id: AgentCli, pin: AgentPinDraft): void {
    set('agentUpdatePin', { ...draft().agentUpdatePin, [id]: pin });
  }

  function addWindow(): void {
    set('quietHours', [...draft().quietHours, { start: '22:00', end: '07:00', days: [] }]);
  }

  function removeWindow(i: number): void {
    set(
      'quietHours',
      draft().quietHours.filter((_, j) => j !== i),
    );
  }

  function setWindow(i: number, key: 'start' | 'end', value: string): void {
    set(
      'quietHours',
      draft().quietHours.map((w, j) => (j === i ? { ...w, [key]: value } : w)),
    );
  }

  function toggleDay(i: number, day: string): void {
    set(
      'quietHours',
      draft().quietHours.map((w, j) =>
        j === i
          ? {
              ...w,
              days: w.days.includes(day) ? w.days.filter((x) => x !== day) : [...w.days, day],
            }
          : w,
      ),
    );
  }

  async function save(event: SubmitEvent): Promise<void> {
    event.preventDefault();
    setError('');
    setSaved(false);
    setBusy(true);
    try {
      // The role and anything else the hub has: read fresh so a role change isn't undone.
      const { policy: current } = await app.api.getWorkerPolicy(props.worker.id);
      const res = policyFromDraft(draft(), current as MachinePolicy);
      if (res.error || !res.policy) {
        setError(res.error ?? 'Could not build the policy');
        return;
      }
      await app.api.setWorkerPolicy(props.worker.id, res.policy);
      setSaved(true);
    } catch (err) {
      setError(errorText(err, 'Could not save the policy'));
    } finally {
      setBusy(false);
    }
  }

  return (
    <div class={['block', props.class]}>
      <form
        novalidate
        class="flex flex-col gap-3 fs-11.5"
        data-testid="machine-policy"
        onSubmit={(e) => void save(e)}
      >
        <div
          class="rounded-[var(--sy-radius-md)] bg-[var(--sy-surface-2)] border border-[var(--sy-hairline)] p-3 flex flex-col gap-2.5"
          data-testid="policy-share-section"
        >
          <div class="flex items-center justify-between gap-2">
            <div>
              <div class="font-semibold text-[var(--sy-text)]">Syre Share</div>
              <div class="fs-10.5 text-[var(--sy-text-muted)]">
                How much of {props.worker.name} Syre may use for agents and builds
              </div>
            </div>
            <span
              class="font-mono-ide fs-13 font-semibold text-[var(--sy-text)]"
              data-testid="policy-share-value"
            >
              {draft().sharePct}%
            </span>
          </div>

          <div class="flex flex-wrap gap-1.5">
            <For each={SHARE_PRESETS}>
              {(p) => (
                <button
                  type="button"
                  class={[
                    'sy-btn sy-btn-sm',
                    {
                      'sy-btn-soft !text-[var(--sy-blue)]': draft().sharePct === p.pct,
                    },
                  ]}
                  data-testid={`policy-share-preset-${p.id}`}
                  onClick={() => set('sharePct', p.pct)}
                >
                  {p.label} {p.pct}%
                </button>
              )}
            </For>
          </div>

          <input
            type="range"
            min="0"
            max="100"
            step="5"
            class="w-full accent-[var(--sy-blue)]"
            data-testid="policy-share-slider"
            aria-label="Syre Share"
            value={draft().sharePct}
            onInput={(e) => set('sharePct', Number(e.currentTarget.value))}
          />

          <MachineMeters
            variant="full"
            meters={preview() ?? props.worker.meters}
            testId="policy-meters-preview"
          />

          <div class="border-t border-[var(--sy-hairline)] pt-2 flex flex-col gap-1.5">
            <label class="flex items-center justify-between gap-2 cursor-pointer">
              <span class="font-medium text-[var(--sy-text)]">Boost when I&apos;m away</span>
              <input
                type="checkbox"
                data-testid="policy-boost-away"
                checked={draft().boostWhenAway}
                onChange={(e) => set('boostWhenAway', e.currentTarget.checked)}
              />
            </label>
            <p class="m-0 fs-10.5 text-[var(--sy-text-muted)]">
              Automatically expands to {draft().awaySharePct}% after{' '}
              {Math.round(draft().awayAfterS / 60)}m without keyboard/mouse activity, and holds
              smoothly when you return.
            </p>
            <Show when={draft().boostWhenAway}>
              <div class="flex flex-wrap items-center gap-3 pt-0.5">
                <label class="inline-flex items-center gap-1.5 text-[var(--sy-text-secondary)]">
                  Away share
                  <select
                    class="sy-field sy-field-sm"
                    data-testid="policy-away-share"
                    value={String(draft().awaySharePct)}
                    onChange={(e) => set('awaySharePct', Number(e.currentTarget.value))}
                  >
                    <option value="75">75%</option>
                    <option value="100">100%</option>
                  </select>
                </label>
                <label class="inline-flex items-center gap-1.5 text-[var(--sy-text-secondary)]">
                  Idle delay
                  <select
                    class="sy-field sy-field-sm"
                    data-testid="policy-away-after"
                    value={String(draft().awayAfterS)}
                    onChange={(e) => set('awayAfterS', Number(e.currentTarget.value))}
                  >
                    <option value="180">3 minutes</option>
                    <option value="300">5 minutes</option>
                    <option value="600">10 minutes</option>
                    <option value="900">15 minutes</option>
                  </select>
                </label>
              </div>
            </Show>
          </div>
        </div>

        <details
          class="rounded-[var(--sy-radius-md)] border border-[var(--sy-hairline)] px-3 py-2"
          data-testid="policy-advanced"
        >
          <summary class="select-none font-medium text-[var(--sy-text-secondary)]">
            Advanced overrides (RAM, CPU, load, sessions, quiet hours, agent updates)
          </summary>
          <div class="flex flex-col gap-2.5 pt-2.5">
            <div class="grid grid-cols-2 sm:grid-cols-3 gap-2">
              <label class="flex flex-col gap-0.5 text-[var(--sy-text-muted)]">
                <span>Max sessions</span>
                <input
                  type="number"
                  min="0"
                  step="1"
                  class="sy-field sy-field-sm"
                  data-testid="policy-max-sessions"
                  placeholder="no limit"
                  value={draft().maxSessions}
                  onInput={(e) => set('maxSessions', e.currentTarget.value)}
                />
              </label>
              <label class="flex flex-col gap-0.5 text-[var(--sy-text-muted)]">
                <span>Max load average</span>
                <input
                  type="number"
                  min="0"
                  step="0.1"
                  class="sy-field sy-field-sm"
                  data-testid="policy-max-loadavg"
                  placeholder="no limit"
                  value={draft().maxLoadAvg}
                  onInput={(e) => set('maxLoadAvg', e.currentTarget.value)}
                />
              </label>
              <label class="flex flex-col gap-0.5 text-[var(--sy-text-muted)]">
                <span>Cores kept for you</span>
                <input
                  type="number"
                  min="0"
                  step="0.5"
                  class="sy-field sy-field-sm"
                  data-testid="policy-reserve-cpu"
                  placeholder="none"
                  value={draft().reserveCpu}
                  onInput={(e) => set('reserveCpu', e.currentTarget.value)}
                />
              </label>
              <label class="flex flex-col gap-0.5 text-[var(--sy-text-muted)]">
                <span>Free RAM (MB)</span>
                <input
                  type="number"
                  min="0"
                  step="256"
                  class="sy-field sy-field-sm"
                  data-testid="policy-min-free-ram"
                  placeholder="none"
                  value={draft().minFreeRamMb}
                  onInput={(e) => set('minFreeRamMb', e.currentTarget.value)}
                />
              </label>
              <label class="flex flex-col gap-0.5 text-[var(--sy-text-muted)]">
                <span>Reserved RAM (MB)</span>
                <input
                  type="number"
                  min="0"
                  step="256"
                  class="sy-field sy-field-sm"
                  data-testid="policy-reserve-ram"
                  placeholder="none"
                  value={draft().reserveRamMb}
                  onInput={(e) => set('reserveRamMb', e.currentTarget.value)}
                />
              </label>
            </div>

            <p class="m-0 text-[var(--sy-text-muted)]">
              RAM kept free comes on top of the guardrails&apos; survival reserve, never instead of
              it.
            </p>

            <label class="flex items-center justify-between gap-2 cursor-pointer">
              <span class="text-[var(--sy-text-secondary)]">Admit work by these limits only</span>
              <input
                type="checkbox"
                data-testid="policy-admit-by-limits"
                checked={draft().admitByLimits}
                onChange={(e) => set('admitByLimits', e.currentTarget.checked)}
              />
            </label>
            <p class="m-0 text-[var(--sy-text-muted)]">
              Off, automatic work also waits for measured RAM headroom, a cooler load and a pause
              between launches. On, only the limits here, the disk floor and a cooldown after a
              memory-pressure shed hold it.
            </p>

            <fieldset
              class="flex flex-wrap items-center gap-3 m-0 p-0 border-0"
              data-testid="policy-work"
            >
              <legend class="text-[var(--sy-text-muted)] mb-1">Runs</legend>
              <For each={WORK_CLASSES}>
                {(c) => (
                  <label
                    class={[
                      'inline-flex items-center gap-1.5',
                      {
                        'text-[var(--sy-text)]': canRun(c.id),
                        'text-[var(--sy-text-muted)]': !canRun(c.id),
                      },
                    ]}
                  >
                    <input
                      type="checkbox"
                      data-testid={`policy-work-${c.id}`}
                      checked={workOn(c.id)}
                      disabled={!canRun(c.id)}
                      onChange={(e) => toggleWork(c.id, e.currentTarget.checked)}
                    />
                    {c.label}
                  </label>
                )}
              </For>
              <Switch>
                <Match when={role() === 'serving'}>
                  <span
                    class="basis-full fs-10.5 text-[var(--sy-text-muted)]"
                    data-testid="policy-work-note"
                  >
                    A serving machine takes deploys only.
                  </span>
                </Match>
                <Match when={role() === 'control_only'}>
                  <span
                    class="basis-full fs-10.5 text-[var(--sy-text-muted)]"
                    data-testid="policy-work-note"
                  >
                    A control-only machine runs no work.
                  </span>
                </Match>
              </Switch>
            </fieldset>

            <fieldset
              class="flex flex-col gap-1.5 m-0 p-0 border-0"
              data-testid="policy-quiet-hours"
            >
              <legend class="text-[var(--sy-text-muted)] mb-1">Quiet hours: no new work</legend>
              <For each={draft().quietHours} keyed={false}>
                {(w, i) => (
                  <div class="flex flex-wrap items-center gap-1.5">
                    <input
                      type="time"
                      class="sy-field sy-field-sm"
                      aria-label={`Quiet window ${i + 1} start`}
                      data-testid={`quiet-start-${i}`}
                      value={w().start}
                      onInput={(e) => setWindow(i, 'start', e.currentTarget.value)}
                    />
                    <span class="text-[var(--sy-text-muted)]">to</span>
                    <input
                      type="time"
                      class="sy-field sy-field-sm"
                      aria-label={`Quiet window ${i + 1} end`}
                      data-testid={`quiet-end-${i}`}
                      value={w().end}
                      onInput={(e) => setWindow(i, 'end', e.currentTarget.value)}
                    />
                    <span
                      class="flex gap-0.5"
                      role="group"
                      aria-label={`Days of quiet window ${i + 1}`}
                    >
                      <For each={DAYS}>
                        {(day) => (
                          <button
                            type="button"
                            class={[
                              'sy-btn sy-btn-sm !px-1.5 capitalize',
                              { 'sy-btn-soft': w().days.includes(day) },
                            ]}
                            aria-pressed={w().days.includes(day) ? 'true' : 'false'}
                            onClick={() => toggleDay(i, day)}
                          >
                            {day.slice(0, 2)}
                          </button>
                        )}
                      </For>
                    </span>
                    <button
                      type="button"
                      class="sy-btn sy-btn-sm"
                      aria-label={`Remove quiet window ${i + 1}`}
                      onClick={() => removeWindow(i)}
                    >
                      Remove
                    </button>
                  </div>
                )}
              </For>
              <div class="flex flex-wrap items-center gap-2">
                <button
                  type="button"
                  class="sy-btn sy-btn-sm"
                  data-testid="quiet-add"
                  onClick={addWindow}
                >
                  Add quiet hours
                </button>
                <Show when={draft().quietHours.length > 0}>
                  <label class="inline-flex items-center gap-1.5 text-[var(--sy-text-muted)]">
                    Time zone
                    <select
                      class="sy-field sy-field-sm max-w-[200px]"
                      data-testid="policy-time-zone"
                      value={draft().timeZone}
                      onChange={(e) => set('timeZone', e.currentTarget.value)}
                    >
                      <For each={zones}>
                        {(z) => (
                          <option value={z} selected={z === draft().timeZone}>
                            {z}
                          </option>
                        )}
                      </For>
                    </select>
                  </label>
                  <span class="text-[var(--sy-text-muted)]">No days picked: every day.</span>
                </Show>
              </div>
            </fieldset>

            <fieldset
              class="grid grid-cols-[auto_1fr] items-center gap-x-3 gap-y-1.5 m-0 p-0 border-0"
              data-testid="policy-agent-updates"
            >
              <legend class="text-[var(--sy-text-muted)] mb-1">
                Agent CLI pins on {props.worker.name}
              </legend>
              <For each={AGENT_CLIS}>
                {(a) => (
                  <>
                    <span class="text-[var(--sy-text)]">{a.label}</span>
                    <AgentPinPicker
                      label={a.label}
                      value={draft().agentUpdatePin[a.id]}
                      unpinnedLabel="Fleet setting"
                      testId={`policy-agent-pin-${a.id}`}
                      onChange={(p) => setAgentPin(a.id, p)}
                    />
                  </>
                )}
              </For>
              <span class="col-span-2 fs-10.5 text-[var(--sy-text-muted)]">
                A pin here replaces the agent&apos;s pin in Settings → Agent updates on this
                machine. Syre pins an agent here itself when it rolls one back.
              </span>
            </fieldset>
          </div>
        </details>

        <div class="flex items-center gap-2">
          <button
            type="submit"
            class="sy-btn sy-btn-sm sy-btn-soft"
            data-testid="policy-save"
            disabled={busy()}
          >
            {busy() ? 'Saving…' : 'Save policy'}
          </button>
          <Show when={saved()}>
            <span class="text-[var(--sy-green)]" role="status" data-testid="policy-saved">
              Saved
            </span>
          </Show>
        </div>

        <Show when={error()}>
          {(err) => (
            <p role="alert" class="m-0 text-[var(--sy-red)]" data-testid="policy-error">
              {err()}
            </p>
          )}
        </Show>
      </form>
    </div>
  );
}

export default MachinePolicyEditor;
