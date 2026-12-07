import { For, Show, createEffect, createMemo, createSignal, onSettled } from 'solid-js';
import { useApp } from '../core/app-context';
import {
  DELIVERY_MODE_OPTIONS,
  type DeliveryMode,
  MERGE_STYLE_OPTIONS,
  type MergeStyle,
} from '../core/models/review.models';
import type { AppSettings, PermissionMode } from '../core/models/syre.models';
import type { ActivityDisplayMode } from '../core/services/chat-activity-preference.service';
import type { CodeAccent, ThemePreference } from '../core/services/theme.service';
import { DEFAULT_CHAT_FONT_SIZE, clampChatFontSize } from '../core/state/fleet.store';
import type { DevicesView } from '../features/auth/DevicesDialog';
import { AutopilotPolicySettings } from '../features/autopilot/AutopilotPolicySettings';
import { defaultModel, effortsFor, findModel } from '../features/chat/composer/composer-logic';
import { EnvironmentsSettings } from '../features/deploy/EnvironmentsSettings';
import { QuestionInsights } from '../features/questions/QuestionInsights';
import { Icon } from '../shared/Icon';
import '../shared/MarkdownView.css';
import { MachineTargetPicker } from '../shared/machines/MachineTargetPicker';
import { WorkspaceFolderInput } from '../shared/machines/WorkspaceFolderInput';
import { ModalDialog } from '../shared/ModalDialog';
import { BranchTemplateInput } from '../shared/work-context/BranchTemplateInput';
import { AgentProfilesSettings } from './AgentProfilesSettings';
import { CredentialVaultSettings } from './CredentialVaultSettings';
import { EditorSettings } from './EditorSettings';
import { ForgeSettings } from './ForgeSettings';
import { Contained } from '../shared/Contained';
import { RegistriesSettings } from '../features/registry/RegistriesSettings';
import { MaintenanceSettings } from '../features/maintenance/MaintenanceSettings';
import { MachineCredentialsSecurity } from './MachineCredentialsSecurity';
import { PolicyReport } from './PolicyReport';
import { ShellPolicySettings } from './ShellPolicySettings';
import { StallSettings } from './StallSettings';
import { StorageSettings } from './StorageSettings';

const THEME_OPTIONS: ReadonlyArray<{ value: ThemePreference; label: string; icon: string }> = [
  { value: 'system', label: 'System', icon: 'monitor' },
  { value: 'light', label: 'Light', icon: 'sun' },
  { value: 'dark', label: 'Dark', icon: 'moon' },
];

const CODE_ACCENT_OPTIONS: ReadonlyArray<{
  value: CodeAccent;
  label: string;
  swatchDark: string;
  swatchLight: string;
}> = [
  { value: 'periwinkle', label: 'Periwinkle', swatchDark: '#b8c0ff', swatchLight: '#4c3ab0' },
  { value: 'cyan', label: 'Terminal', swatchDark: '#7dd3fc', swatchLight: '#0369a1' },
  { value: 'amber', label: 'Warm', swatchDark: '#f0b878', swatchLight: '#9a4a12' },
];

const ACTIVITY_DISPLAY_OPTIONS: ReadonlyArray<{
  value: ActivityDisplayMode;
  label: string;
  icon: string;
}> = [
  { value: 'preview', label: 'Live preview', icon: 'list-todo' },
  { value: 'compact', label: 'Compact', icon: 'activity' },
];

export type SettingsFocusSection =
  | 'forges'
  | 'registries'
  | 'orchestrator'
  | 'autopilot'
  | 'environments'
  | 'maintenance'
  | null;

export interface SettingsModalProps {
  /** Controlled open state; defaults to `true` when conditionally rendered. */
  open?: boolean;
  focusSection?: SettingsFocusSection;
  onClose: () => void;
  /** Opens Settings → Devices on a view. */
  onOpenDevices?: (view: DevicesView) => void;
  /** Check for Updates… (SYR-AXR9K). */
  onOpenUpdates?: () => void;
}

/**
 * Hub Settings modal: Appearance, Session defaults, Delivery, Forges, Credential Vault,
 * Agent Profiles, Devices, Orchestrator, Your name, Fleet, Autopilot, Stalls, Policy,
 * Environments, Shells, Editor, Storage, API-key LLM, Questions, Security, and Updates.
 */
export function SettingsModal(props: SettingsModalProps) {
  const app = useApp();

  let scrollerEl: HTMLDivElement | undefined;
  let spyPausedUntil = 0;

  const [myName, setMyName] = createSignal('');
  const [detectedName, setDetectedName] = createSignal('');
  const [ownerLogin, setOwnerLogin] = createSignal('');
  const [savedMyName, setSavedMyName] = createSignal('');

  const [activeSection, setActiveSection] = createSignal('appearance');

  const [provider, setProvider] = createSignal('openai');
  const [model, setModel] = createSignal('');
  const [baseUrl, setBaseUrl] = createSignal('');
  const [apiKey, setApiKey] = createSignal('');
  const [apiKeySet, setApiKeySet] = createSignal(false);
  const [clearApiKey, setClearApiKey] = createSignal(false);
  const [defaultAgent, setDefaultAgent] = createSignal('');
  const [defaultAccountId, setDefaultAccountId] = createSignal('');
  const [defaultModelId, setDefaultModelId] = createSignal('');
  const [defaultEffort, setDefaultEffort] = createSignal('');
  const [defaultPerm, setDefaultPerm] = createSignal<PermissionMode>('full_access');
  const [fontSize, setFontSize] = createSignal(13);
  const [chatFontSize, setChatFontSize] = createSignal(DEFAULT_CHAT_FONT_SIZE);
  const [notifySound, setNotifySound] = createSignal(true);
  const [notifyDesktop, setNotifyDesktop] = createSignal(false);
  const [deviceIdleDays, setDeviceIdleDays] = createSignal(90);
  const [defaultDeliveryMode, setDefaultDeliveryMode] = createSignal<DeliveryMode>('');
  const [defaultMergeStyle, setDefaultMergeStyle] = createSignal<MergeStyle>('squash');
  const [orchestratorPolicyWrites, setOrchestratorPolicyWrites] = createSignal('tighten');
  const [workspaceFolder, setWorkspaceFolder] = createSignal('');
  const [branchTemplate, setBranchTemplate] = createSignal('');
  const [branchUser, setBranchUser] = createSignal('');
  const [orchestratorHost, setOrchestratorHost] = createSignal('');
  const [overrideSelfApprove, setOverrideSelfApprove] = createSignal(false);

  const [saving, setSaving] = createSignal(false);
  const [error, setError] = createSignal('');
  const [savedNotice, setSavedNotice] = createSignal(false);
  const [baseline, setBaseline] = createSignal<string | null>(null);

  const navSections = createMemo(() => [
    { id: 'appearance', label: 'Appearance' },
    { id: 'session', label: 'Session' },
    { id: 'delivery', label: 'Delivery' },
    { id: 'forges', label: 'Forges' },
    { id: 'registries', label: 'Registries' },
    { id: 'credentials', label: 'Credentials' },
    { id: 'agent-profiles', label: 'Agent Profiles' },
    { id: 'devices', label: 'Devices' },
    { id: 'orchestrator', label: 'Orchestrator' },
    ...(ownerLogin() ? [{ id: 'name', label: 'Your name' }] : []),
    { id: 'workspace', label: 'Fleet' },
    { id: 'autopilot', label: 'Autopilot' },
    { id: 'policy', label: 'Policy' },
    { id: 'environments', label: 'Environments' },
    { id: 'maintenance', label: 'Maintenance' },
    { id: 'shells', label: 'Shells' },
    { id: 'editor', label: 'Editor' },
    { id: 'storage', label: 'Storage' },
    { id: 'llm', label: 'API key' },
    { id: 'questions', label: 'Questions' },
    { id: 'security', label: 'Security' },
    { id: 'updates', label: 'Updates' },
  ]);

  const accountOptions = createMemo(() =>
    app.agentAccounts
      .accounts()
      .filter((a) => a.chat_supported !== false)
      .map((a) => ({ key: `${a.agent}:${a.id}`, label: a.label, agent: a.agent, id: a.id })),
  );

  const defaultAccountKey = createMemo(() =>
    defaultAccountId() ? `${defaultAgent()}:${defaultAccountId()}` : '',
  );

  const selectedAccount = createMemo(() => {
    const id = defaultAccountId();
    if (!id) return null;
    const a = app.agentAccounts.find(id);
    return a && a.agent === defaultAgent() ? a : null;
  });

  const modelOptions = createMemo(() => selectedAccount()?.models ?? []);
  const effortOptions = createMemo(() =>
    effortsFor(
      findModel(selectedAccount(), defaultModelId()) ?? defaultModel(selectedAccount()),
    ),
  );

  const payload = createMemo(() => ({
    llm_provider: provider(),
    llm_model: model().trim(),
    llm_base_url: baseUrl().trim(),
    llm_api_key: apiKey().trim() || undefined,
    clear_api_key: clearApiKey(),
    default_agent: defaultAgent().trim(),
    default_account_id: defaultAccountId(),
    default_model: defaultModelId().trim(),
    default_effort: defaultEffort(),
    default_permission_mode: defaultPerm(),
    terminal_font_size: fontSize(),
    chat_font_size: chatFontSize(),
    notify_sound: notifySound(),
    notify_desktop: notifyDesktop(),
    device_idle_days: Math.min(3650, Math.max(1, Math.round(deviceIdleDays() || 90))),
    default_delivery_mode: defaultDeliveryMode(),
    default_merge_style: defaultMergeStyle(),
    orchestrator_policy_writes: orchestratorPolicyWrites(),
    orchestrator_worker_id: orchestratorHost(),
    workspace_folder: workspaceFolder(),
    branch_template: branchTemplate(),
    override_self_approve: overrideSelfApprove(),
  }));

  const dirty = createMemo(
    () =>
      baseline() !== null &&
      (JSON.stringify(payload()) !== baseline() || myName().trim() !== savedMyName()),
  );

  function apply(s: AppSettings): void {
    setProvider(s.llm_provider || 'openai');
    setModel(s.llm_model || '');
    setBaseUrl(s.llm_base_url || '');
    setApiKeySet(!!s.llm_api_key_set);
    setDefaultAgent(s.default_agent || '');
    setDefaultAccountId(s.default_account_id || '');
    setDefaultModelId(s.default_model || '');
    setDefaultEffort(s.default_effort || '');
    setDefaultPerm(s.default_permission_mode || 'full_access');
    setFontSize(s.terminal_font_size || 13);
    setChatFontSize(clampChatFontSize(s.chat_font_size));
    setNotifySound(!!s.notify_sound);
    setNotifyDesktop(!!s.notify_desktop);
    setDeviceIdleDays(s.device_idle_days || 90);
    setDefaultDeliveryMode(s.default_delivery_mode || '');
    setDefaultMergeStyle(s.default_merge_style || 'squash');
    setOrchestratorPolicyWrites(s.orchestrator_policy_writes || 'tighten');
    setOrchestratorHost(s.orchestrator_worker_id || '');
    setWorkspaceFolder(s.workspace_folder || '');
    setBranchTemplate(s.branch_template || '');
    setBranchUser(s.branch_user || '');
    setOverrideSelfApprove(!!s.override_self_approve);
  }

  async function loadMyName(): Promise<void> {
    try {
      const { people, owner } = await app.api.getPeople();
      setOwnerLogin(owner ?? '');
      const me = people.find((p) => p.login === owner);
      const saved = me?.override ?? '';
      setSavedMyName(saved);
      setMyName(saved);
      setDetectedName(me && !me.override ? (me.display_name ?? '') : '');
    } catch {
      // Leave the field empty.
    }
  }

  onSettled(() => {
    let active = true;
    void loadMyName();
    void app.api
      .getSettings()
      .then((s) => {
        if (!active) return;
        app.fleet.setSettings(s);
        apply(s);
        setBaseline(JSON.stringify(payload()));
      })
      .catch((err) => {
        if (active) setError(err instanceof Error ? err.message : 'Failed to load settings');
      });
    return () => {
      active = false;
    };
  });

  createEffect(
    () => props.focusSection ?? null,
    (section) => {
      if (!section) return;
      setActiveSection(section);
      spyPausedUntil = Date.now() + 600;
      queueMicrotask(() => {
        scrollerEl?.querySelector<HTMLElement>(`#settings-${section}`)?.scrollIntoView({
          block: 'start',
        });
      });
    },
  );

  createEffect(
    () => dirty(),
    (isDirty) => {
      if (isDirty) setSavedNotice(false);
    },
  );

  function goToSection(id: string): void {
    const el = scrollerEl?.querySelector<HTMLElement>(`#settings-${id}`);
    if (!el) return;
    setActiveSection(id);
    spyPausedUntil = Date.now() + 1000;
    const reduce =
      typeof matchMedia === 'function' && matchMedia('(prefers-reduced-motion: reduce)').matches;
    el.scrollIntoView({ block: 'start', behavior: reduce ? 'auto' : 'smooth' });
    // Move keyboard focus to the section, so Tab continues inside it.
    if (!el.hasAttribute('tabindex')) el.setAttribute('tabindex', '-1');
    el.classList.add('outline-none');
    el.focus({ preventScroll: true });
  }

  function onScroll(): void {
    if (Date.now() < spyPausedUntil) return;
    const box = scrollerEl;
    if (!box) return;
    const ids = navSections().map((s) => s.id);
    if (box.scrollTop + box.clientHeight >= box.scrollHeight - 2) {
      setActiveSection(ids[ids.length - 1]);
      return;
    }
    const top = box.getBoundingClientRect().top + 80;
    let active = ids[0];
    for (const id of ids) {
      const el = box.querySelector<HTMLElement>(`#settings-${id}`);
      if (el && el.getBoundingClientRect().top <= top) active = id;
    }
    setActiveSection(active);
  }

  function onAccountChange(key: string): void {
    const opt = accountOptions().find((o) => o.key === key);
    setDefaultAgent(opt?.agent ?? '');
    setDefaultAccountId(opt?.id ?? '');
    if (!modelOptions().some((m) => m.id === defaultModelId())) setDefaultModelId('');
    setDefaultEffort('');
  }

  function onModelChange(id: string): void {
    setDefaultModelId(id);
    if (!effortOptions().some((e) => e.id === defaultEffort())) setDefaultEffort('');
  }

  function onToggleDesktop(enabled: boolean): void {
    setNotifyDesktop(enabled);
    if (enabled) {
      void app.notifications.requestDesktopPermission();
    }
  }

  function clearKey(): void {
    setClearApiKey(true);
    setApiKeySet(false);
    setApiKey('');
  }

  async function save(ev: SubmitEvent): Promise<void> {
    ev.preventDefault();
    if (saving() || !dirty()) return;
    setSaving(true);
    setError('');
    setSavedNotice(false);
    try {
      const updated = await app.api.updateSettings(payload());
      app.fleet.setSettings(updated);
      apply(updated);
      void app.auth.refreshSignedIn();
      setApiKey('');
      setClearApiKey(false);
      setBaseline(JSON.stringify(payload()));
      if (myName().trim() !== savedMyName()) {
        const me = await app.api.setMyName(myName().trim());
        app.people.apply(me);
        const saved = me.override ?? '';
        setSavedMyName(saved);
        setMyName(saved);
      }
      setSavedNotice(true);
    } catch (err) {
      setError(err instanceof Error ? err.message : 'Failed to save settings');
    } finally {
      setSaving(false);
    }
  }

  return (
    <ModalDialog
      open={props.open ?? true}
      onOpenChange={(next) => {
        if (!next) props.onClose();
      }}
      labelledBy="settings-title"
      testId="settings-modal"
      panelClass="w-full max-w-lg md:max-w-3xl lg:max-w-5xl xl:max-w-6xl rounded-[var(--sy-radius-xl)] bg-[var(--sy-surface-2)] backdrop-blur-xl max-h-[88vh] flex flex-col overflow-hidden"
    >
      <div data-dialog-header="" class="shrink-0 flex items-center justify-between px-6 pt-6 pb-4">
        <div>
          <h3 class="m-0 fs-15 font-semibold text-[var(--sy-text)]" id="settings-title">
            Settings
          </h3>
          <p class="m-0 fs-12 text-[var(--sy-text-muted)]">
            Saved on the hub and applied right away.
          </p>
        </div>
        <button
          type="button"
          class="sy-icon-btn shrink-0"
          aria-label="Close dialog"
          onClick={() => props.onClose()}
        >
          <Icon name="close" size={13} />
        </button>
      </div>

      <form onSubmit={(e) => void save(e)} class="flex-1 min-h-0 flex flex-col fs-12">
        <div class="flex-1 min-h-0 flex">
          {/* Section nav: md and up; phones keep the single scrolling column (SYR-KD02Y) */}
          <nav
            aria-label="Settings sections"
            class="hidden md:block w-44 shrink-0 overflow-y-auto pl-4 pr-2 pb-4"
            data-testid="settings-nav"
          >
            <ul class="m-0 p-0 list-none space-y-0.5">
              <For each={navSections()}>
                {(s) => (
                  <li>
                    <button
                      type="button"
                      class={[
                        'sy-hit w-full text-left rounded-[var(--sy-radius-md)] px-2.5 py-1.5 fs-12.5 cursor-pointer transition-colors',
                        {
                          'bg-[var(--sy-raised)] text-[var(--sy-text)]': activeSection() === s.id,
                          'text-[var(--sy-text-secondary)] hover:text-[var(--sy-text)] hover:bg-[var(--sy-raised)]':
                            activeSection() !== s.id,
                        },
                      ]}
                      aria-current={activeSection() === s.id ? 'true' : undefined}
                      data-section={s.id}
                      onClick={() => goToSection(s.id)}
                    >
                      {s.label}
                    </button>
                  </li>
                )}
              </For>
            </ul>
          </nav>

          <div
            ref={(el) => {
              scrollerEl = el;
            }}
            data-dialog-focus=""
            tabindex={-1}
            role="region"
            aria-label="Settings content"
            class="flex-1 min-w-0 overflow-y-auto px-6 md:pl-2 pb-4 space-y-4 focus-visible:outline-none"
            data-testid="settings-sections"
            onScroll={onScroll}
          >
            {/* Appearance */}
            <div
              id="settings-appearance"
              class="rounded-[var(--sy-radius-lg)] bg-[var(--sy-surface-card)] p-4 space-y-3"
              data-testid="settings-appearance"
            >
              <div class="flex flex-wrap items-center justify-between gap-3">
                <div>
                  <div
                    class="fs-11 font-semibold uppercase tracking-wider text-[var(--sy-text-muted)]"
                    id="settings-theme-label"
                  >
                    Appearance
                  </div>
                  <p class="m-0 mt-1 fs-12 text-[var(--sy-text-secondary)]">
                    <Show
                      when={app.theme.preference() === 'system'}
                      fallback={
                        <>
                          Always uses {app.theme.preference() === 'dark' ? 'Dark' : 'Light'} mode on
                          this device.
                        </>
                      }
                    >
                      Matches your OS ({app.theme.isDark() ? 'Dark' : 'Light'}). Saved on this
                      device.
                    </Show>
                  </p>
                </div>
                <div
                  role="radiogroup"
                  aria-labelledby="settings-theme-label"
                  class="inline-flex items-center gap-0.5 rounded-[var(--sy-radius-md)] bg-[var(--sy-surface-well)] p-1"
                  data-testid="theme-toggle"
                >
                  <For each={THEME_OPTIONS}>
                    {(opt) => (
                      <button
                        type="button"
                        role="radio"
                        class={[
                          'sy-hit inline-flex items-center gap-1.5 rounded-[var(--sy-radius-sm)] px-3 py-1.5 fs-12 font-medium cursor-pointer transition-colors',
                          {
                            'bg-[var(--sy-surface-2)] text-[var(--sy-text)] shadow-[var(--sy-shadow-raised)]':
                              app.theme.preference() === opt.value,
                            'text-[var(--sy-text-secondary)] hover:text-[var(--sy-text)] hover:bg-[var(--sy-raised)]':
                              app.theme.preference() !== opt.value,
                          },
                        ]}
                        aria-checked={app.theme.preference() === opt.value ? 'true' : 'false'}
                        data-theme-option={opt.value}
                        onClick={() => app.theme.setPreference(opt.value)}
                      >
                        <Icon name={opt.icon} size={13} />
                        <span>{opt.label}</span>
                      </button>
                    )}
                  </For>
                </div>
              </div>

              <div
                class="border-t border-[var(--sy-hairline)] pt-3 flex flex-wrap items-center justify-between gap-3"
                data-testid="settings-code-accent"
              >
                <div class="min-w-0 flex-1">
                  <div class="fs-12 font-medium text-[var(--sy-text)]" id="settings-code-accent-label">
                    Chat code accent
                  </div>
                  <p class="m-0 mt-1 fs-11.5 text-[var(--sy-text-secondary)] leading-relaxed">
                    Tints inline <code class="md-inline-code font-mono-ide">symbols</code>, list
                    markers, blockquotes, and line refs on{' '}
                    <span class="md-file font-mono-ide">
                      <span class="md-file-icon">
                        <Icon name="file" size={12} />
                      </span>
                      <span class="sy-path-dir">src/</span>
                      <span class="sy-path-name">app.ts</span>
                      <span class="md-file-line">:42</span>
                    </span>
                    . Saved on this device.
                  </p>
                </div>
                <div
                  role="radiogroup"
                  aria-labelledby="settings-code-accent-label"
                  class="inline-flex items-center gap-0.5 rounded-[var(--sy-radius-md)] bg-[var(--sy-surface-well)] p-1 shrink-0"
                  data-testid="code-accent-toggle"
                >
                  <For each={CODE_ACCENT_OPTIONS}>
                    {(opt) => (
                      <button
                        type="button"
                        role="radio"
                        class={[
                          'sy-hit inline-flex items-center gap-1.5 rounded-[var(--sy-radius-sm)] px-3 py-1.5 fs-12 font-medium cursor-pointer transition-colors',
                          {
                            'bg-[var(--sy-surface-2)] text-[var(--sy-text)] shadow-[var(--sy-shadow-raised)]':
                              app.theme.codeAccent() === opt.value,
                            'text-[var(--sy-text-secondary)] hover:text-[var(--sy-text)] hover:bg-[var(--sy-raised)]':
                              app.theme.codeAccent() !== opt.value,
                          },
                        ]}
                        aria-checked={app.theme.codeAccent() === opt.value ? 'true' : 'false'}
                        data-code-accent-option={opt.value}
                        onClick={() => app.theme.setCodeAccent(opt.value)}
                      >
                        <span
                          class="h-2.5 w-2.5 rounded-full shrink-0"
                          style={{
                            background: app.theme.isDark() ? opt.swatchDark : opt.swatchLight,
                          }}
                          aria-hidden="true"
                        />
                        <span>{opt.label}</span>
                      </button>
                    )}
                  </For>
                </div>
              </div>

              <div
                class="border-t border-[var(--sy-hairline)] pt-3 flex flex-wrap items-center justify-between gap-3"
                data-testid="settings-activity-display"
              >
                <div class="min-w-0 flex-1">
                  <div class="fs-12 font-medium text-[var(--sy-text)]" id="settings-activity-label">
                    Chat activity display
                  </div>
                  <p class="m-0 mt-0.5 fs-11.5 text-[var(--sy-text-secondary)]">
                    <Show
                      when={app.chatActivityPref.isPreview()}
                      fallback={
                        <>
                          Single-line live status ticker with zero vertical layout shift; click any
                          turn to inspect the full trace. Saved on this device.
                        </>
                      }
                    >
                      Shows a compact 3-line faded preview of recent steps &amp; thinking while
                      working, collapsing smoothly when the reply starts. Saved on this device.
                    </Show>
                  </p>
                </div>
                <div
                  role="radiogroup"
                  aria-labelledby="settings-activity-label"
                  class="inline-flex items-center gap-0.5 rounded-[var(--sy-radius-md)] bg-[var(--sy-surface-well)] p-1 shrink-0"
                  data-testid="activity-display-toggle"
                >
                  <For each={ACTIVITY_DISPLAY_OPTIONS}>
                    {(opt) => (
                      <button
                        type="button"
                        role="radio"
                        class={[
                          'sy-hit inline-flex items-center gap-1.5 rounded-[var(--sy-radius-sm)] px-3 py-1.5 fs-12 font-medium cursor-pointer transition-colors',
                          {
                            'bg-[var(--sy-surface-2)] text-[var(--sy-text)] shadow-[var(--sy-shadow-raised)]':
                              app.chatActivityPref.mode() === opt.value,
                            'text-[var(--sy-text-secondary)] hover:text-[var(--sy-text)] hover:bg-[var(--sy-raised)]':
                              app.chatActivityPref.mode() !== opt.value,
                          },
                        ]}
                        aria-checked={app.chatActivityPref.mode() === opt.value ? 'true' : 'false'}
                        data-activity-option={opt.value}
                        onClick={() => app.chatActivityPref.setMode(opt.value)}
                      >
                        <Icon name={opt.icon} size={13} />
                        <span>{opt.label}</span>
                      </button>
                    )}
                  </For>
                </div>
              </div>
            </div>

            {/* Session Defaults & Notifications */}
            <div
              id="settings-session"
              class="rounded-[var(--sy-radius-lg)] bg-[var(--sy-surface-card)] p-4 space-y-3.5"
            >
              <div class="fs-11 font-semibold uppercase tracking-wider text-[var(--sy-text-muted)]">
                Session Defaults &amp; Notifications
              </div>

              <div class="grid grid-cols-1 sm:grid-cols-2 gap-3">
                <div>
                  <label
                    for="settings-modal-default-account"
                    class="block fs-11 text-[var(--sy-text-muted)] mb-1"
                  >
                    Default agent account
                  </label>
                  <select
                    id="settings-modal-default-account"
                    name="defaultAccount"
                    value={defaultAccountKey()}
                    onChange={(e) => onAccountChange(e.currentTarget.value)}
                    class="sy-field w-full"
                  >
                    <option value="">Auto (last used)</option>
                    <For each={accountOptions()}>
                      {(o) => (
                        <option value={o.key} selected={defaultAccountKey() === o.key}>
                          {o.label}
                        </option>
                      )}
                    </For>
                  </select>
                </div>

                <div>
                  <label
                    for="settings-modal-default-model"
                    class="block fs-11 text-[var(--sy-text-muted)] mb-1"
                  >
                    Default model
                  </label>
                  <select
                    id="settings-modal-default-model"
                    name="defaultModel"
                    value={defaultModelId()}
                    onChange={(e) => onModelChange(e.currentTarget.value)}
                    disabled={modelOptions().length === 0}
                    class="sy-field w-full disabled:opacity-50"
                  >
                    <option value="">Account default</option>
                    <For each={modelOptions()}>
                      {(m) => (
                        <option value={m.id} selected={defaultModelId() === m.id}>
                          {m.display_name}
                        </option>
                      )}
                    </For>
                  </select>
                </div>
              </div>

              <Show when={effortOptions().length > 0}>
                <div class="grid grid-cols-1 sm:grid-cols-2 gap-3">
                  <div>
                    <label
                      for="settings-modal-default-effort"
                      class="block fs-11 text-[var(--sy-text-muted)] mb-1"
                    >
                      Default effort
                    </label>
                    <select
                      id="settings-modal-default-effort"
                      name="defaultEffort"
                      value={defaultEffort()}
                      onChange={(e) => setDefaultEffort(e.currentTarget.value)}
                      class="sy-field w-full"
                    >
                      <option value="">Model default</option>
                      <For each={effortOptions()}>
                        {(e) => (
                          <option value={e.id} selected={defaultEffort() === e.id}>
                            {e.label}
                          </option>
                        )}
                      </For>
                    </select>
                  </div>
                </div>
              </Show>

              <div class="grid grid-cols-1 sm:grid-cols-2 gap-3">
                <div>
                  <label
                    for="settings-modal-default-permission-mode"
                    class="block fs-11 text-[var(--sy-text-muted)] mb-1"
                  >
                    Default Permission Mode
                  </label>
                  <select
                    id="settings-modal-default-permission-mode"
                    name="perm"
                    value={defaultPerm()}
                    onChange={(e) => setDefaultPerm(e.currentTarget.value as PermissionMode)}
                    class="sy-field w-full"
                  >
                    <option value="full_access">Full Access (Default)</option>
                    <option value="sandboxed">Sandboxed (Opt-In)</option>
                  </select>
                </div>
              </div>

              <div class="grid grid-cols-1 sm:grid-cols-2 gap-3">
                <div>
                  <label
                    for="settings-modal-chat-font-size"
                    class="block fs-11 text-[var(--sy-text-muted)] mb-1"
                  >
                    Chat Font Size ({chatFontSize()}px)
                  </label>
                  <input
                    id="settings-modal-chat-font-size"
                    type="range"
                    name="chatFontSize"
                    data-testid="settings-chat-font-size"
                    min="12"
                    max="20"
                    value={chatFontSize()}
                    onInput={(e) => setChatFontSize(Number(e.currentTarget.value))}
                    class="w-full accent-[#4a668a] mt-2"
                  />
                </div>

                <div>
                  <label
                    for="settings-modal-terminal-font-size-fonts"
                    class="block fs-11 text-[var(--sy-text-muted)] mb-1"
                  >
                    Terminal Font Size ({fontSize()}px)
                  </label>
                  <input
                    id="settings-modal-terminal-font-size-fonts"
                    type="range"
                    name="fontSize"
                    min="11"
                    max="18"
                    value={fontSize()}
                    onInput={(e) => setFontSize(Number(e.currentTarget.value))}
                    class="w-full accent-[#4a668a] mt-2"
                  />
                </div>
              </div>

              <div class="flex items-center gap-5 pt-1">
                <label class="inline-flex items-center gap-2 text-[var(--sy-text)] cursor-pointer">
                  <input
                    type="checkbox"
                    name="notifySound"
                    checked={notifySound()}
                    onChange={(e) => setNotifySound(e.currentTarget.checked)}
                    class="accent-[#4a668a]"
                  />
                  <span>Subtle sound alerts</span>
                </label>
                <label class="inline-flex items-center gap-2 text-[var(--sy-text)] cursor-pointer">
                  <input
                    type="checkbox"
                    name="notifyDesktop"
                    checked={notifyDesktop()}
                    onChange={(e) => onToggleDesktop(e.currentTarget.checked)}
                    class="accent-[#4a668a]"
                  />
                  <span>Desktop notifications</span>
                </label>
              </div>
            </div>

            {/* Delivery Defaults (SYR-H50YW) */}
            <div
              id="settings-delivery"
              class="rounded-[var(--sy-radius-lg)] bg-[var(--sy-surface-card)] p-4 space-y-3"
            >
              <div class="fs-11 font-semibold uppercase tracking-wider text-[var(--sy-text-muted)]">
                Delivery Defaults
              </div>
              <p class="m-0 fs-11.5 text-[var(--sy-text-muted)]">
                What Approve does with finished work. Projects and repos can override these in
                Projects &amp; repos.
              </p>
              <div class="grid grid-cols-1 sm:grid-cols-[1.7fr_1fr] gap-3">
                <div>
                  <label
                    for="settings-modal-delivery-mode"
                    class="block fs-11 text-[var(--sy-text-muted)] mb-1"
                  >
                    Default delivery mode
                  </label>
                  <select
                    id="settings-modal-delivery-mode"
                    name="defaultDeliveryMode"
                    data-testid="settings-delivery-mode"
                    value={defaultDeliveryMode()}
                    onChange={(e) => setDefaultDeliveryMode(e.currentTarget.value as DeliveryMode)}
                    class="sy-field w-full"
                  >
                    <For each={DELIVERY_MODE_OPTIONS}>
                      {(opt) => (
                        <option value={opt.value} selected={defaultDeliveryMode() === opt.value}>
                          {opt.label}
                        </option>
                      )}
                    </For>
                  </select>
                </div>
                <div>
                  <label
                    for="settings-modal-merge-style"
                    class="block fs-11 text-[var(--sy-text-muted)] mb-1"
                  >
                    Default merge style
                  </label>
                  <select
                    id="settings-modal-merge-style"
                    name="defaultMergeStyle"
                    data-testid="settings-merge-style"
                    value={defaultMergeStyle()}
                    onChange={(e) => setDefaultMergeStyle(e.currentTarget.value as MergeStyle)}
                    class="sy-field w-full"
                  >
                    <For each={MERGE_STYLE_OPTIONS}>
                      {(opt) => (
                        <option value={opt.value} selected={defaultMergeStyle() === opt.value}>
                          {opt.label}
                        </option>
                      )}
                    </For>
                  </select>
                </div>
              </div>
            </div>

            {/* Forges, Credential Vault, Agent Profiles */}
            <ForgeSettings />

            {/* Outside registries */}
            <Contained name="Registries">
              <RegistriesSettings />
            </Contained>
            <CredentialVaultSettings />
            <AgentProfilesSettings />

            {/* Sign-in & devices */}
            <div
              id="settings-devices"
              class="rounded-[var(--sy-radius-lg)] bg-[var(--sy-surface-card)] p-4 space-y-3"
            >
              <div class="fs-11 font-semibold uppercase tracking-wider text-[var(--sy-text-muted)]">
                Sign-in &amp; devices
              </div>
              <div class="flex flex-wrap gap-2">
                <button
                  type="button"
                  class="sy-btn sy-btn-sm"
                  data-testid="settings-devices"
                  onClick={() => props.onOpenDevices?.('list')}
                >
                  Devices…
                </button>
                <button
                  type="button"
                  class="sy-btn sy-btn-sm"
                  onClick={() => props.onOpenDevices?.('add')}
                >
                  Add a device…
                </button>
                <button
                  type="button"
                  class="sy-btn sy-btn-sm"
                  onClick={() => props.onOpenDevices?.('mcp')}
                >
                  Connect an MCP client…
                </button>
              </div>
              <div class="flex items-center gap-2">
                <label for="settings-modal-device-idle-days" class="text-[var(--sy-text)]">
                  Keep devices signed in while used every
                </label>
                <input
                  id="settings-modal-device-idle-days"
                  type="number"
                  name="deviceIdleDays"
                  min="1"
                  max="3650"
                  value={deviceIdleDays()}
                  onInput={(e) => setDeviceIdleDays(Number(e.currentTarget.value))}
                  class="sy-field w-20 font-mono-ide"
                />
                <span class="text-[var(--sy-text)]">days</span>
              </div>
            </div>

            {/* Where the Orchestrator runs (SYR-CNMDK) */}
            <div
              id="settings-orchestrator"
              class="rounded-[var(--sy-radius-lg)] bg-[var(--sy-surface-card)] p-4 space-y-2"
              data-testid="settings-orchestrator-host"
            >
              <div class="fs-11 font-semibold uppercase tracking-wider text-[var(--sy-text-muted)]">
                Orchestrator
              </div>
              <div class="flex flex-wrap items-center gap-2 fs-12 text-[var(--sy-text)]">
                <span>Runs on</span>
                <MachineTargetPicker
                  mode="host"
                  emptyLabel="The hub's machine"
                  workerId={orchestratorHost()}
                  onWorkerChange={setOrchestratorHost}
                />
                <Show when={orchestratorHost()}>
                  <button
                    type="button"
                    class="fs-11.5 text-[var(--sy-blue)] hover:underline cursor-pointer"
                    data-testid="orchestrator-host-default"
                    onClick={() => setOrchestratorHost('')}
                  >
                    Use the hub&apos;s machine
                  </button>
                </Show>
              </div>
              <p class="m-0 fs-11.5 text-[var(--sy-text-muted)] leading-relaxed">
                The machine the Orchestrator&apos;s own agent runs on, not where it sends work (each
                chat picks that under its composer). Applies to new Orchestrator chats; open ones
                keep their machine. If it is offline, new chats start on the hub&apos;s machine.
              </p>
            </div>

            {/* Your name (SYR-98VFV) */}
            <Show when={ownerLogin()}>
              <div
                id="settings-name"
                class="rounded-[var(--sy-radius-lg)] bg-[var(--sy-surface-card)] p-4 space-y-2"
                data-testid="settings-your-name"
              >
                <label
                  for="settings-display-name"
                  class="block fs-11 font-semibold uppercase tracking-wider text-[var(--sy-text-muted)]"
                >
                  Your name
                </label>
                <input
                  id="settings-display-name"
                  type="text"
                  maxlength={80}
                  class="sy-field w-full max-w-sm"
                  data-testid="settings-display-name"
                  placeholder={detectedName() || ownerLogin()}
                  value={myName()}
                  onInput={(e) => setMyName(e.currentTarget.value)}
                />
                <p class="m-0 fs-11.5 text-[var(--sy-text-muted)] leading-relaxed">
                  Shown instead of your login ({ownerLogin()}), which appears on hover. Empty uses{' '}
                  {detectedName()
                    ? `"${detectedName()}", found in your git config or account`
                    : 'your login'}
                  .
                </p>
              </div>
            </Show>

            {/* Fleet workspace folder & branch template */}
            <div
              id="settings-workspace"
              class="rounded-[var(--sy-radius-lg)] bg-[var(--sy-surface-card)] p-4 space-y-2"
              data-testid="settings-workspace-folder"
            >
              <div class="fs-11 font-semibold uppercase tracking-wider text-[var(--sy-text-muted)]">
                Fleet
              </div>
              <label class="block fs-12 text-[var(--sy-text)]">Workspace folder</label>
              <WorkspaceFolderInput value={workspaceFolder()} onValueChange={setWorkspaceFolder} />
              <p class="m-0 fs-11.5 text-[var(--sy-text-muted)] leading-relaxed">
                One folder in each machine&apos;s home. An Orchestrator chat that may use several
                machines starts its work there; it is created on a machine the first time work lands
                on it. Each chat can pick another under its composer.
              </p>
              <label class="block fs-12 text-[var(--sy-text)] pt-2">Branch names</label>
              <BranchTemplateInput
                testId="settings-branch-template"
                placeholder="{type}/{ref}-{slug}"
                value={branchTemplate()}
                user={branchUser()}
                onValueChange={setBranchTemplate}
              />
              <p class="m-0 fs-11.5 text-[var(--sy-text-muted)] leading-relaxed">
                The branch Syre suggests for new work, and the one Autopilot works on. A project can
                set its own in Projects. Empty: Syre&apos;s default.
              </p>
            </div>

            {/* Two-Track Autopilot Policy */}
            <div id="settings-autopilot">
              <AutopilotPolicySettings />
            </div>

            {/* Stalled sessions */}
            <div id="settings-stall">
              <StallSettings />
            </div>

            {/* Orchestrator policy writes (SYR-P3H92) */}
            <div
              id="settings-policy"
              class="rounded-[var(--sy-radius-lg)] bg-[var(--sy-surface-card)] p-4 space-y-2"
            >
              <div class="fs-11 font-semibold uppercase tracking-wider text-[var(--sy-text-muted)]">
                Orchestrator policy
              </div>
              <label
                for="settings-orchestrator-policy-writes"
                class="block fs-12 text-[var(--sy-text)]"
              >
                When the Orchestrator sets policy
              </label>
              <select
                id="settings-orchestrator-policy-writes"
                name="orchestratorPolicyWrites"
                data-testid="settings-orchestrator-policy-writes"
                value={orchestratorPolicyWrites()}
                onChange={(e) => setOrchestratorPolicyWrites(e.currentTarget.value)}
                class="sy-field w-full"
              >
                <option value="tighten">Tighten immediately (default)</option>
                <option value="confirm">Ask me to approve every change</option>
                <option value="none">Read-only</option>
              </select>
              <p class="m-0 fs-11.5 text-[var(--sy-text-muted)]">
                Tightening (pause, throttle, drain, disable a provider) applies at once, attributed
                to you via Orchestrator, with Undo on the receipt. Ending a directive or raising a
                cap still needs your approval. Confirm turns every tightening change into a
                Decisions card.
              </p>
              <label class="flex items-start gap-2 pt-1 fs-12 text-[var(--sy-text)]">
                <input
                  type="checkbox"
                  class="mt-0.5"
                  data-testid="settings-override-self-approve"
                  checked={overrideSelfApprove()}
                  onChange={(e) => setOverrideSelfApprove(e.currentTarget.checked)}
                  name="overrideSelfApprove"
                />
                <span>
                  Let the Orchestrator approve its own overrides
                  <span class="block fs-11.5 text-[var(--sy-text-muted)]">
                    Off by default: every break-glass request (a lifted hold, a suspended machine
                    rule) waits for you. On, the Orchestrator&apos;s requests take effect at once
                    and are reported as its own decision.
                  </span>
                </span>
              </label>
            </div>

            {/* Weekly policy report */}
            <PolicyReport />

            {/* Environments */}
            <EnvironmentsSettings />

            {/* Scheduled maintenance */}
            <Contained name="Maintenance">
              <MaintenanceSettings />
            </Contained>

            {/* Shells left running */}
            <div id="settings-shells">
              <ShellPolicySettings />
            </div>

            {/* Editor */}
            <div id="settings-editor">
              <EditorSettings />
            </div>

            {/* Storage */}
            <div id="settings-storage">
              <StorageSettings />
            </div>

            {/* Orchestrator LLM Section */}
            <details
              id="settings-llm"
              class="rounded-[var(--sy-radius-lg)] bg-[var(--sy-surface-card)] group"
              open={apiKeySet()}
            >
              <summary class="cursor-pointer list-none px-3.5 py-3 fs-12 text-[var(--sy-text-secondary)] hover:text-[var(--sy-text)] flex items-center justify-between">
                <span>
                  <span class="font-semibold">Advanced:</span> API-key orchestrator (optional)
                </span>
                <span class="fs-10.5 text-[var(--sy-text-muted)]">
                  {apiKeySet() ? 'Configured' : 'Not needed for subscription agents'}
                </span>
              </summary>
              <div class="px-3.5 pb-3.5 space-y-3">
                <p class="m-0 fs-11.5 text-[var(--sy-text-muted)]">
                  Chats run on your signed-in agent CLIs by default. Configure a provider API key
                  only if you want the API-key orchestrator as an extra backend.
                </p>

                <div class="grid grid-cols-1 sm:grid-cols-2 gap-3">
                  <div>
                    <label
                      for="settings-modal-provider"
                      class="block fs-11 text-[var(--sy-text-muted)] mb-1"
                    >
                      Provider
                    </label>
                    <select
                      id="settings-modal-provider"
                      name="provider"
                      value={provider()}
                      onChange={(e) => setProvider(e.currentTarget.value)}
                      class="sy-field w-full"
                    >
                      <option value="openai">OpenAI / Compatible</option>
                      <option value="anthropic">Anthropic</option>
                      <option value="gemini">Google Gemini</option>
                    </select>
                  </div>

                  <div>
                    <label
                      for="settings-modal-model"
                      class="block fs-11 text-[var(--sy-text-muted)] mb-1"
                    >
                      Model
                    </label>
                    <input
                      id="settings-modal-model"
                      type="text"
                      name="model"
                      value={model()}
                      onInput={(e) => setModel(e.currentTarget.value)}
                      placeholder="model id (required)"
                      class="sy-field w-full font-mono-ide"
                    />
                  </div>
                </div>

                <div>
                  <label
                    for="settings-modal-custom-base-url-optional"
                    class="block fs-11 text-[var(--sy-text-muted)] mb-1"
                  >
                    Custom Base URL (optional — OpenRouter, Ollama, vLLM)
                  </label>
                  <input
                    id="settings-modal-custom-base-url-optional"
                    type="text"
                    name="baseUrl"
                    value={baseUrl()}
                    onInput={(e) => setBaseUrl(e.currentTarget.value)}
                    placeholder="https://api.openai.com/v1 or http://127.0.0.1:11434/v1"
                    class="sy-field w-full font-mono-ide"
                  />
                </div>

                <div>
                  <div class="flex items-center justify-between mb-1">
                    <label
                      for="settings-modal-api-key"
                      class="fs-11 text-[var(--sy-text-muted)]"
                    >
                      API Key
                    </label>
                    <Show when={apiKeySet()}>
                      <span class="inline-flex items-center gap-2 fs-10">
                        <span class="text-[#69b879]">● Configured</span>
                        <button
                          type="button"
                          onClick={clearKey}
                          class="text-[var(--sy-text-muted)] hover:text-[#f09595] underline cursor-pointer"
                        >
                          Clear
                        </button>
                      </span>
                    </Show>
                  </div>
                  <input
                    id="settings-modal-api-key"
                    type="password"
                    name="apiKey"
                    value={apiKey()}
                    onInput={(e) => setApiKey(e.currentTarget.value)}
                    placeholder={
                      apiKeySet() ? '•••••••••••••••• (enter new key to replace)' : 'sk-...'
                    }
                    class="sy-field w-full font-mono-ide"
                  />
                </div>
              </div>
            </details>

            <div id="settings-questions">
              <QuestionInsights />
            </div>

            <div id="settings-security">
              <MachineCredentialsSecurity />
            </div>

            {/* Software update (SYR-AXR9K) */}
            <div
              id="settings-updates"
              class="rounded-[var(--sy-radius-lg)] bg-[var(--sy-surface-card)] p-4 flex items-center gap-3"
              data-testid="settings-updates"
            >
              <div class="flex-1 min-w-0">
                <div class="fs-11 font-semibold uppercase tracking-wider text-[var(--sy-text-muted)]">
                  Software update
                </div>
                <p class="m-0 mt-1 fs-12 text-[var(--sy-text-secondary)]">
                  Syre {app.updates.status()?.current || ''}. Syre updates itself and every machine
                  when a new version is published.
                </p>
              </div>
              <button
                type="button"
                class="sy-btn sy-btn-sm"
                data-testid="settings-check-updates"
                onClick={() => props.onOpenUpdates?.()}
              >
                Check for Updates…
              </button>
            </div>
          </div>
        </div>

        <div class="shrink-0 space-y-2 border-t border-[var(--sy-hairline)] px-6 py-3">
          <Show when={error()}>
            {(err) => (
              <div class="rounded-md bg-[#e05d5d]/10 px-3 py-2.5 text-[var(--sy-red)]">{err()}</div>
            )}
          </Show>
          <Show when={savedNotice()}>
            <div class="rounded-md bg-[#69b879]/10 px-3 py-2.5 text-[var(--sy-green)]">
              Settings saved and applied.
            </div>
          </Show>

          <div class="flex justify-end gap-2">
            <button type="button" onClick={() => props.onClose()} class="sy-btn sy-btn-sm">
              Close
            </button>
            <button
              type="submit"
              data-testid="settings-save"
              disabled={saving() || !dirty()}
              class="sy-btn sy-btn-primary"
            >
              {saving() ? 'Saving...' : 'Save Settings'}
            </button>
          </div>
        </div>
      </form>
    </ModalDialog>
  );
}

export default SettingsModal;
