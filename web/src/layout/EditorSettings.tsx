import { For, Match, Show, Switch, createMemo, createSignal, onSettled } from 'solid-js';
import { useApp } from '../core/app-context';
import type { EditorMachine, EditorSettings as EditorSettingsModel } from '../core/models/file-view.models';
import { ApiError } from '../core/services/api-client.service';
import {
  type DeviceEditor,
  LINK_EDITORS,
  loadDeviceEditor,
  saveDeviceEditor,
  validHost,
} from '../shared/file-viewer/editor-links';

function message(err: unknown, fallback: string): string {
  return err instanceof ApiError || err instanceof Error ? err.message || fallback : fallback;
}

/**
 * Settings → Editor (SYR-1KFC1, SYR-X4DDA, SYR-6AWRA): what "Open in editor" starts on the
 * hub's machine, the SSH host each other machine is reached at for remote opens, and, in
 * a browser elsewhere, what this device opens files with.
 */
export function EditorSettings() {
  const container = useApp();

  const [s, setS] = createSignal<EditorSettingsModel | null>(null);
  const [editorApp, setEditorApp] = createSignal('auto');
  const [command, setCommand] = createSignal('');
  const [saving, setSaving] = createSignal(false);
  const [error, setError] = createSignal('');
  const [hostDraft, setHostDraft] = createSignal<Record<string, string>>({});
  const [testing, setTesting] = createSignal<Record<string, boolean>>({});
  const [tests, setTests] = createSignal<Record<string, { ok: boolean; text: string }>>({});
  const [device, setDeviceState] = createSignal<DeviceEditor>(loadDeviceEditor());
  const [deviceHostError, setDeviceHostError] = createSignal('');

  const autoName = createMemo(() => s()?.detected[0]?.name ?? 'system default app');

  /** The saved editor when it is no longer installed. */
  const missingChoice = createMemo(() => {
    const st = s();
    const a = editorApp();
    if (!st || ['auto', 'system', 'custom'].includes(a) || st.detected.some((e) => e.id === a)) {
      return null;
    }
    return st.editors.find((e) => e.id === a) ?? null;
  });

  const remoteMachines = createMemo(() => (s()?.machines ?? []).filter((m) => !m.local));

  const dirty = createMemo(() => {
    const st = s();
    if (!st) return false;
    return editorApp() !== st.app || (editorApp() === 'custom' && command().trim() !== st.command);
  });

  function apply(st: EditorSettingsModel): void {
    setS(st);
    setEditorApp(st.app);
    setCommand(st.command);
  }

  onSettled(() => {
    let active = true;
    void container.api
      .getEditorSettings()
      .then((res) => {
        if (active) apply(res);
      })
      .catch((err) => {
        if (active) setError(message(err, 'The editor settings could not be loaded.'));
      });
    return () => {
      active = false;
    };
  });

  function pickApp(v: string): void {
    setEditorApp(v);
    setError('');
  }

  async function save(): Promise<void> {
    const st = s();
    if (!st) return;
    setSaving(true);
    setError('');
    const chosen = editorApp();
    const cmd = command();
    try {
      const saved = await container.api.setEditorSettings(
        chosen,
        chosen === 'custom' && st.local ? cmd.trim() : undefined,
      );
      setS(saved);
      // Keep what the user changed while the save was in flight.
      if (editorApp() === chosen) setEditorApp(saved.app);
      if (command() === cmd) setCommand(saved.command);
    } catch (err) {
      setError(message(err, 'The editor could not be saved.'));
    } finally {
      setSaving(false);
    }
  }

  function updateHostDraft(id: string, v: string): void {
    setHostDraft((d) => ({ ...d, [id]: v }));
  }

  async function saveHost(m: EditorMachine): Promise<void> {
    const v = (hostDraft()[m.worker_id] ?? '').trim();
    setError('');
    try {
      const st = await container.api.setMachineSSHHost(m.worker_id, v);
      setS(st);
      setHostDraft((d) => {
        const { [m.worker_id]: _removed, ...rest } = d;
        return rest;
      });
      setTests((t) => {
        const { [m.worker_id]: _removed, ...rest } = t;
        return rest;
      });
    } catch (err) {
      setError(message(err, 'The SSH host could not be saved.'));
    }
  }

  async function testMachine(m: EditorMachine): Promise<void> {
    setTesting((t) => ({ ...t, [m.worker_id]: true }));
    try {
      const r = await container.api.testMachineSSH(m.worker_id);
      setTests((t) => ({
        ...t,
        [m.worker_id]: r.ok
          ? { ok: true, text: `Reached ${r.host} over SSH.` }
          : { ok: false, text: `${r.host}: ${r.error || 'unreachable'}` },
      }));
    } catch (err) {
      setTests((t) => ({
        ...t,
        [m.worker_id]: { ok: false, text: message(err, 'The test failed.') },
      }));
    } finally {
      setTesting((t) => ({ ...t, [m.worker_id]: false }));
    }
  }

  function setDevice(patch: Partial<DeviceEditor>): void {
    const next = { ...device(), ...patch };
    setDeviceState(next);
    saveDeviceEditor(next);
  }

  function setDeviceHost(id: string, v: string): void {
    const h = v.trim();
    if (h && !validHost(h)) {
      setDeviceHostError(
        `“${h}” isn’t an SSH host name ([user@]host, no port: put ports in ~/.ssh/config).`,
      );
      return;
    }
    setDeviceHostError('');
    const hosts = { ...device().hosts };
    if (h) hosts[id] = h;
    else delete hosts[id];
    setDevice({ hosts });
  }

  return (
    <section
      class="rounded-[var(--sy-radius-lg)] bg-[var(--sy-surface-card)] p-4 space-y-3 fs-12"
      data-testid="settings-editor"
      aria-labelledby="sy-editor-title"
    >
      <div
        id="sy-editor-title"
        class="fs-11 font-semibold uppercase tracking-wider text-[var(--sy-text-muted)]"
      >
        Editor
      </div>

      <Switch>
        <Match when={s()}>
          {(st) => (
            <>
              <p class="m-0 fs-11.5 text-[var(--sy-text-muted)]">
                What “Open in editor” starts on the hub’s machine. Files on other machines open over
                SSH in editors that can (VS Code with Remote-SSH, Cursor, Windsurf, Zed, Kate,
                Neovim), otherwise as a read-only copy.
              </p>

              <div class="grid grid-cols-[1fr_auto] items-center gap-2">
                <label for="sy-editor-app" class="text-[var(--sy-text)]">
                  On the hub’s machine
                </label>
                <select
                  id="sy-editor-app"
                  class="sy-field sy-field-sm w-64"
                  data-testid="editor-app"
                  value={editorApp()}
                  onChange={(e) => pickApp(e.currentTarget.value)}
                >
                  <option value="auto" selected={editorApp() === 'auto'}>
                    Automatic ({autoName()})
                  </option>
                  <For each={st().detected}>
                    {(e) => (
                      <option value={e.id} selected={editorApp() === e.id}>
                        {e.name}
                      </option>
                    )}
                  </For>
                  <Show when={missingChoice()}>
                    {(m) => (
                      <option value={m().id} selected>
                        {m().name} (not found)
                      </option>
                    )}
                  </Show>
                  <option value="system" selected={editorApp() === 'system'}>
                    System default app
                  </option>
                  <option
                    value="custom"
                    selected={editorApp() === 'custom'}
                    disabled={!st().local && st().app !== 'custom'}
                  >
                    Custom command…
                  </option>
                </select>
              </div>

              <Show when={editorApp() === 'custom'}>
                <div class="space-y-1">
                  <input
                    aria-label="Custom editor command"
                    class="sy-field sy-field-sm w-full font-mono-ide"
                    data-testid="editor-command"
                    placeholder="code -g {path}:{line}"
                    value={command()}
                    readonly={!st().local}
                    onInput={(e) => setCommand(e.currentTarget.value)}
                  />
                  <p class="m-0 fs-11 text-[var(--sy-text-muted)]">
                    Run directly, without a shell. {'{path}'} and {'{line}'} are filled in; with no{' '}
                    {'{path}'}, the path goes last.
                    <Show when={!st().local}>
                      {' '}
                      It can be changed only from a browser on the hub’s machine.
                    </Show>
                  </p>
                </div>
              </Show>

              <div class="flex items-center gap-2">
                <button
                  type="button"
                  class="sy-btn sy-btn-sm sy-btn-primary"
                  data-testid="editor-save"
                  disabled={saving() || !dirty()}
                  onClick={() => void save()}
                >
                  Save
                </button>
                <span class="fs-11.5 text-[var(--sy-text-muted)]" data-testid="editor-resolved">
                  Opens in {st().resolved.name}
                </span>
              </div>

              <Show when={remoteMachines().length > 0}>
                <details
                  class="rounded-[var(--sy-radius-md)] bg-[var(--sy-surface-card)]"
                  data-testid="editor-machines"
                >
                  <summary class="cursor-pointer list-none px-3 py-2 fs-12 text-[var(--sy-text-secondary)] hover:text-[var(--sy-text)]">
                    SSH hosts for remote opens
                  </summary>
                  <div class="px-3 pb-3 space-y-2">
                    <p class="m-0 fs-11 text-[var(--sy-text-muted)]">
                      The hub uses your own ssh setup (~/.ssh/config, keys, agent).
                      <Show when={!st().local}>
                        {' '}
                        Hosts can be changed only from a browser on the hub’s machine.
                      </Show>
                    </p>
                    <For each={remoteMachines()}>
                      {(m) => (
                        <div
                          class="grid grid-cols-[8rem_1fr_auto_auto] items-center gap-2"
                          data-testid={`editor-machine-${m.worker_id}`}
                        >
                          <span class="truncate text-[var(--sy-text)]">{m.name}</span>
                          <input
                            class="sy-field sy-field-sm font-mono-ide"
                            aria-label={`SSH host for ${m.name}`}
                            placeholder={m.default_ssh_host}
                            value={hostDraft()[m.worker_id] ?? (m.override ? m.ssh_host : '')}
                            readonly={!st().local}
                            onInput={(e) => updateHostDraft(m.worker_id, e.currentTarget.value)}
                          />
                          <button
                            type="button"
                            class="sy-btn sy-btn-sm"
                            disabled={!st().local || hostDraft()[m.worker_id] === undefined}
                            onClick={() => void saveHost(m)}
                          >
                            Save
                          </button>
                          <button
                            type="button"
                            class="sy-btn sy-btn-sm"
                            data-testid={`editor-test-${m.worker_id}`}
                            disabled={!!testing()[m.worker_id]}
                            onClick={() => void testMachine(m)}
                          >
                            Test
                          </button>
                          <Show when={tests()[m.worker_id]}>
                            {(r) => (
                              <span
                                class={[
                                  'col-span-4 fs-11',
                                  {
                                    'text-[var(--sy-green)]': r().ok,
                                    'text-[var(--sy-amber)]': !r().ok,
                                  },
                                ]}
                                role="status"
                              >
                                {r().text}
                              </span>
                            )}
                          </Show>
                        </div>
                      )}
                    </For>
                  </div>
                </details>
              </Show>

              <Show when={!st().local}>
                <div
                  class="rounded-[var(--sy-radius-md)] bg-[var(--sy-surface-card)] p-3 space-y-2"
                  data-testid="editor-device"
                >
                  <div class="fs-11 font-semibold uppercase tracking-wider text-[var(--sy-text-muted)]">
                    This device
                  </div>
                  <p class="m-0 fs-11 text-[var(--sy-text-muted)]">
                    This browser isn’t on the hub’s machine, so files open in this device’s own
                    editor through its link. Saved in this browser only.
                  </p>
                  <div class="grid grid-cols-[1fr_auto] items-center gap-2">
                    <label for="sy-editor-device-app" class="text-[var(--sy-text)]">
                      Open files with
                    </label>
                    <select
                      id="sy-editor-device-app"
                      class="sy-field sy-field-sm w-56"
                      data-testid="editor-device-app"
                      value={device().app}
                      onChange={(e) => setDevice({ app: e.currentTarget.value })}
                    >
                      <option value="" selected={!device().app}>
                        Not set
                      </option>
                      <For each={LINK_EDITORS}>
                        {(e) => (
                          <option value={e.id} selected={device().app === e.id}>
                            {e.name}
                          </option>
                        )}
                      </For>
                    </select>
                    <label for="sy-editor-device-machine" class="text-[var(--sy-text)]">
                      This device is
                    </label>
                    <select
                      id="sy-editor-device-machine"
                      class="sy-field sy-field-sm w-56"
                      data-testid="editor-device-machine"
                      value={device().machineId}
                      onChange={(e) => setDevice({ machineId: e.currentTarget.value })}
                    >
                      <option value="" selected={!device().machineId}>
                        Not a fleet machine
                      </option>
                      <For each={st().machines}>
                        {(m) => (
                          <option value={m.worker_id} selected={device().machineId === m.worker_id}>
                            {m.name}
                          </option>
                        )}
                      </For>
                    </select>
                  </div>
                  <Show when={device().app && device().app !== 'download'}>
                    <details class="rounded-[var(--sy-radius-md)] bg-[var(--sy-surface-card)]">
                      <summary class="cursor-pointer list-none px-3 py-2 fs-12 text-[var(--sy-text-secondary)] hover:text-[var(--sy-text)]">
                        SSH hosts as this device knows them
                      </summary>
                      <div class="px-3 pb-3 space-y-1.5">
                        <For each={st().machines}>
                          {(m) => (
                            <Show when={m.worker_id !== device().machineId}>
                              <label class="grid grid-cols-[8rem_1fr] items-center gap-2">
                                <span class="truncate text-[var(--sy-text)]">{m.name}</span>
                                <input
                                  class="sy-field sy-field-sm font-mono-ide"
                                  placeholder={m.ssh_host}
                                  value={device().hosts[m.worker_id] || ''}
                                  onChange={(e) =>
                                    setDeviceHost(m.worker_id, e.currentTarget.value)
                                  }
                                />
                              </label>
                            </Show>
                          )}
                        </For>
                        <Show when={deviceHostError()}>
                          {(err) => (
                            <p class="m-0 fs-11 text-[var(--sy-amber)]" role="alert">
                              {err()}
                            </p>
                          )}
                        </Show>
                      </div>
                    </details>
                  </Show>
                </div>
              </Show>

              <Show when={error()}>
                {(err) => (
                  <p class="m-0 fs-11.5 text-[var(--sy-red)]" role="alert" data-testid="editor-error">
                    {err()}
                  </p>
                )}
              </Show>
            </>
          )}
        </Match>
        <Match when={error()}>
          {(err) => (
            <p class="m-0 fs-11.5 text-[var(--sy-red)]" role="alert">
              {err()}
            </p>
          )}
        </Match>
      </Switch>
    </section>
  );
}

export default EditorSettings;
