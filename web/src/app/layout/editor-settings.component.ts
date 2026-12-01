import { ChangeDetectionStrategy, Component, OnInit, computed, inject, signal } from '@angular/core';
import type { EditorMachine, EditorSettings } from '../core/models/file-view.models';
import { ApiClientService, ApiError } from '../core/services/api-client.service';
import { DeviceEditor, LINK_EDITORS, loadDeviceEditor, saveDeviceEditor, validHost } from '../shared/file-viewer/editor-links';

/**
 * Settings → Editor (SYR-1KFC1, SYR-X4DDA, SYR-6AWRA): what "Open in editor" starts on the
 * hub's machine, the SSH host each other machine is reached at for remote opens, and, in
 * a browser elsewhere, what this device opens files with.
 */
@Component({
  selector: 'sy-editor-settings',
  standalone: true,
  changeDetection: ChangeDetectionStrategy.OnPush,
  template: `
    <section class="rounded-[var(--sy-radius-lg)] bg-[var(--sy-surface-card)] p-4 space-y-3 fs-12" data-testid="settings-editor" aria-labelledby="sy-editor-title">
      <div id="sy-editor-title" class="fs-11 font-semibold uppercase tracking-wider text-[var(--sy-text-muted)]">Editor</div>
      @if (s(); as st) {
        <p class="m-0 fs-11.5 text-[var(--sy-text-muted)]">
          What “Open in editor” starts on the hub’s machine. Files on other machines open over SSH in editors that can
          (VS Code with Remote-SSH, Cursor, Windsurf, Zed, Kate, Neovim), otherwise as a read-only copy.
        </p>
        <div class="grid grid-cols-[1fr_auto] items-center gap-2">
          <label for="sy-editor-app" class="text-[var(--sy-text)]">On the hub’s machine</label>
          <select id="sy-editor-app" class="sy-field sy-field-sm w-64" data-testid="editor-app" [value]="app()" (change)="pickApp($any($event.target).value)">
            <option value="auto" [selected]="app() === 'auto'">Automatic ({{ autoName() }})</option>
            @for (e of st.detected; track e.id) {
              <option [value]="e.id" [selected]="app() === e.id">{{ e.name }}</option>
            }
            @if (missingChoice(); as m) {
              <option [value]="m.id" selected>{{ m.name }} (not found)</option>
            }
            <option value="system" [selected]="app() === 'system'">System default app</option>
            <option value="custom" [selected]="app() === 'custom'" [disabled]="!st.local && st.app !== 'custom'">Custom command…</option>
          </select>
        </div>
        @if (app() === 'custom') {
          <div class="space-y-1">
            <input
              aria-label="Custom editor command"
              class="sy-field sy-field-sm w-full font-mono-ide"
              data-testid="editor-command"
              placeholder="code -g {path}:{line}"
              [value]="command()"
              [readOnly]="!st.local"
              (input)="command.set($any($event.target).value)"
            />
            <p class="m-0 fs-11 text-[var(--sy-text-muted)]">
              Run directly, without a shell. {{ '{' }}path{{ '}' }} and {{ '{' }}line{{ '}' }} are filled in; with no {{ '{' }}path{{ '}' }}, the path goes last.
              @if (!st.local) {
                It can be changed only from a browser on the hub’s machine.
              }
            </p>
          </div>
        }
        <div class="flex items-center gap-2">
          <button type="button" class="sy-btn sy-btn-sm sy-btn-primary" data-testid="editor-save" [disabled]="saving() || !dirty()" (click)="save()">Save</button>
          <span class="fs-11.5 text-[var(--sy-text-muted)]" data-testid="editor-resolved">Opens in {{ st.resolved.name }}</span>
        </div>

        @if (remoteMachines().length) {
          <details class="rounded-[var(--sy-radius-md)] bg-[var(--sy-surface-card)]" data-testid="editor-machines">
            <summary class="cursor-pointer list-none px-3 py-2 fs-12 text-[var(--sy-text-secondary)] hover:text-[var(--sy-text)]">SSH hosts for remote opens</summary>
            <div class="px-3 pb-3 space-y-2">
              <p class="m-0 fs-11 text-[var(--sy-text-muted)]">
                The hub uses your own ssh setup (~/.ssh/config, keys, agent).
                @if (!st.local) {
                  Hosts can be changed only from a browser on the hub’s machine.
                }
              </p>
              @for (m of remoteMachines(); track m.worker_id) {
                <div class="grid grid-cols-[8rem_1fr_auto_auto] items-center gap-2" [attr.data-testid]="'editor-machine-' + m.worker_id">
                  <span class="truncate text-[var(--sy-text)]">{{ m.name }}</span>
                  <input
                    class="sy-field sy-field-sm font-mono-ide"
                    [attr.aria-label]="'SSH host for ' + m.name"
                    [placeholder]="m.default_ssh_host"
                    [value]="hostDraft()[m.worker_id] ?? (m.override ? m.ssh_host : '')"
                    [readOnly]="!st.local"
                    (input)="setHostDraft(m.worker_id, $any($event.target).value)"
                  />
                  <button type="button" class="sy-btn sy-btn-sm" [disabled]="!st.local || hostDraft()[m.worker_id] === undefined" (click)="saveHost(m)">Save</button>
                  <button type="button" class="sy-btn sy-btn-sm" [attr.data-testid]="'editor-test-' + m.worker_id" [disabled]="testing()[m.worker_id]" (click)="test(m)">Test</button>
                  @if (tests()[m.worker_id]; as r) {
                    <span class="col-span-4 fs-11" [class]="r.ok ? 'text-[var(--sy-green)]' : 'text-[var(--sy-amber)]'" role="status">{{ r.text }}</span>
                  }
                </div>
              }
            </div>
          </details>
        }

        @if (!st.local) {
          <div class="rounded-[var(--sy-radius-md)] bg-[var(--sy-surface-card)] p-3 space-y-2" data-testid="editor-device">
            <div class="fs-11 font-semibold uppercase tracking-wider text-[var(--sy-text-muted)]">This device</div>
            <p class="m-0 fs-11 text-[var(--sy-text-muted)]">This browser isn’t on the hub’s machine, so files open in this device’s own editor through its link. Saved in this browser only.</p>
            <div class="grid grid-cols-[1fr_auto] items-center gap-2">
              <label for="sy-editor-device-app" class="text-[var(--sy-text)]">Open files with</label>
              <select id="sy-editor-device-app" class="sy-field sy-field-sm w-56" data-testid="editor-device-app" (change)="setDevice({ app: $any($event.target).value })">
                <option value="" [selected]="!device().app">Not set</option>
                @for (e of linkEditors; track e.id) {
                  <option [value]="e.id" [selected]="device().app === e.id">{{ e.name }}</option>
                }
              </select>
              <label for="sy-editor-device-machine" class="text-[var(--sy-text)]">This device is</label>
              <select id="sy-editor-device-machine" class="sy-field sy-field-sm w-56" data-testid="editor-device-machine" (change)="setDevice({ machineId: $any($event.target).value })">
                <option value="" [selected]="!device().machineId">Not a fleet machine</option>
                @for (m of st.machines; track m.worker_id) {
                  <option [value]="m.worker_id" [selected]="device().machineId === m.worker_id">{{ m.name }}</option>
                }
              </select>
            </div>
            @if (device().app && device().app !== 'download') {
              <details class="rounded-[var(--sy-radius-md)] bg-[var(--sy-surface-card)]">
                <summary class="cursor-pointer list-none px-3 py-2 fs-12 text-[var(--sy-text-secondary)] hover:text-[var(--sy-text)]">SSH hosts as this device knows them</summary>
                <div class="px-3 pb-3 space-y-1.5">
                  @for (m of st.machines; track m.worker_id) {
                    @if (m.worker_id !== device().machineId) {
                      <label class="grid grid-cols-[8rem_1fr] items-center gap-2">
                        <span class="truncate text-[var(--sy-text)]">{{ m.name }}</span>
                        <input class="sy-field sy-field-sm font-mono-ide" [placeholder]="m.ssh_host" [value]="device().hosts[m.worker_id] || ''" (change)="setDeviceHost(m.worker_id, $any($event.target).value)" />
                      </label>
                    }
                  }
                  @if (deviceHostError()) {
                    <p class="m-0 fs-11 text-[var(--sy-amber)]" role="alert">{{ deviceHostError() }}</p>
                  }
                </div>
              </details>
            }
          </div>
        }
        @if (error()) {
          <p class="m-0 fs-11.5 text-[var(--sy-red)]" role="alert" data-testid="editor-error">{{ error() }}</p>
        }
      } @else if (error()) {
        <p class="m-0 fs-11.5 text-[var(--sy-red)]" role="alert">{{ error() }}</p>
      }
    </section>
  `,
})
export class EditorSettingsComponent implements OnInit {
  private readonly api = inject(ApiClientService);
  readonly linkEditors = LINK_EDITORS;

  readonly s = signal<EditorSettings | null>(null);
  readonly app = signal('auto');
  readonly command = signal('');
  readonly saving = signal(false);
  readonly error = signal('');
  readonly hostDraft = signal<Record<string, string>>({});
  readonly testing = signal<Record<string, boolean>>({});
  readonly tests = signal<Record<string, { ok: boolean; text: string }>>({});
  readonly device = signal<DeviceEditor>(loadDeviceEditor());
  readonly deviceHostError = signal('');

  readonly autoName = computed(() => this.s()?.detected[0]?.name ?? 'system default app');
  /** The saved editor when it is no longer installed. */
  readonly missingChoice = computed(() => {
    const st = this.s();
    const a = this.app();
    if (!st || ['auto', 'system', 'custom'].includes(a) || st.detected.some((e) => e.id === a)) return null;
    return st.editors.find((e) => e.id === a) ?? null;
  });
  readonly remoteMachines = computed(() => (this.s()?.machines ?? []).filter((m) => !m.local));
  readonly dirty = computed(() => {
    const st = this.s();
    if (!st) return false;
    return this.app() !== st.app || (this.app() === 'custom' && this.command().trim() !== st.command);
  });

  async ngOnInit(): Promise<void> {
    try {
      this.apply(await this.api.getEditorSettings());
    } catch (err) {
      this.error.set(message(err, 'The editor settings could not be loaded.'));
    }
  }

  private apply(st: EditorSettings): void {
    this.s.set(st);
    this.app.set(st.app);
    this.command.set(st.command);
  }

  pickApp(v: string): void {
    this.app.set(v);
    this.error.set('');
  }

  async save(): Promise<void> {
    const st = this.s();
    if (!st) return;
    this.saving.set(true);
    this.error.set('');
    const app = this.app();
    const command = this.command();
    try {
      const saved = await this.api.setEditorSettings(app, app === 'custom' && st.local ? command.trim() : undefined);
      this.s.set(saved);
      // Keep what the user changed while the save was in flight.
      if (this.app() === app) this.app.set(saved.app);
      if (this.command() === command) this.command.set(saved.command);
    } catch (err) {
      this.error.set(message(err, 'The editor could not be saved.'));
    } finally {
      this.saving.set(false);
    }
  }

  setHostDraft(id: string, v: string): void {
    this.hostDraft.update((d) => ({ ...d, [id]: v }));
  }

  async saveHost(m: EditorMachine): Promise<void> {
    const v = (this.hostDraft()[m.worker_id] ?? '').trim();
    this.error.set('');
    try {
      const st = await this.api.setMachineSSHHost(m.worker_id, v);
      this.s.set(st);
      this.hostDraft.update((d) => {
        const { [m.worker_id]: _, ...rest } = d;
        return rest;
      });
      this.tests.update((t) => {
        const { [m.worker_id]: _, ...rest } = t;
        return rest;
      });
    } catch (err) {
      this.error.set(message(err, 'The SSH host could not be saved.'));
    }
  }

  async test(m: EditorMachine): Promise<void> {
    this.testing.update((t) => ({ ...t, [m.worker_id]: true }));
    try {
      const r = await this.api.testMachineSSH(m.worker_id);
      this.tests.update((t) => ({
        ...t,
        [m.worker_id]: r.ok ? { ok: true, text: `Reached ${r.host} over SSH.` } : { ok: false, text: `${r.host}: ${r.error || 'unreachable'}` },
      }));
    } catch (err) {
      this.tests.update((t) => ({ ...t, [m.worker_id]: { ok: false, text: message(err, 'The test failed.') } }));
    } finally {
      this.testing.update((t) => ({ ...t, [m.worker_id]: false }));
    }
  }

  setDevice(patch: Partial<DeviceEditor>): void {
    const next = { ...this.device(), ...patch };
    this.device.set(next);
    saveDeviceEditor(next);
  }

  setDeviceHost(id: string, v: string): void {
    const h = v.trim();
    if (h && !validHost(h)) {
      this.deviceHostError.set(`“${h}” isn’t an SSH host name ([user@]host, no port: put ports in ~/.ssh/config).`);
      return;
    }
    this.deviceHostError.set('');
    const hosts = { ...this.device().hosts };
    if (h) hosts[id] = h;
    else delete hosts[id];
    this.setDevice({ hosts });
  }
}

function message(err: unknown, fallback: string): string {
  return err instanceof ApiError || err instanceof Error ? err.message || fallback : fallback;
}
