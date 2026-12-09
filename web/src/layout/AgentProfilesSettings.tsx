import { For, Show, createMemo, createSignal, onSettled } from 'solid-js';
import { useApp } from '../core/app-context';
import { shortSha } from '../shared/digest';
import type { AgentProfile, AgentSetupMode } from '../core/models/agent-profile.models';

function mcpCount(p: AgentProfile): number {
  return Object.keys(p.mcp_servers ?? {}).length;
}

/**
 * Settings → Isolated Agent Profiles: directives, tag-filtered skills, managed MCP servers,
 * and provider-keyed plugins, plus the global default setup mode & profile binding.
 */
export function AgentProfilesSettings() {
  const app = useApp();

  const [editing, setEditing] = createSignal(false);
  const [editingId, setEditingId] = createSignal<string | null>(null);
  const [busy, setBusy] = createSignal(false);
  const [errorMsg, setErrorMsg] = createSignal<string | null>(null);

  const [globalMode, setGlobalMode] = createSignal<AgentSetupMode>('managed');
  const [globalProfileId, setGlobalProfileId] = createSignal('');

  const [formName, setFormName] = createSignal('');
  const [formDirectives, setFormDirectives] = createSignal('');
  const [formSkillsJson, setFormSkillsJson] = createSignal('[]');
  const [formMcpJson, setFormMcpJson] = createSignal('{}');
  const [formPluginsJson, setFormPluginsJson] = createSignal('{}');

  const globalBinding = createMemo(() =>
    app.agentProfiles.bindings().find((b) => b.scope_type === 'global' && b.scope_id === 'default'),
  );

  onSettled(() => {
    let active = true;
    void app.agentProfiles.refresh().then(() => {
      if (!active) return;
      const gb = globalBinding();
      if (gb?.setup_mode) setGlobalMode(gb.setup_mode);
      if (gb?.profile_id) setGlobalProfileId(gb.profile_id);
    });
    return () => {
      active = false;
    };
  });

  function openNew(): void {
    setErrorMsg(null);
    if (editing()) {
      setEditing(false);
      return;
    }
    setEditingId(null);
    setFormName('');
    setFormDirectives('');
    setFormSkillsJson('[]');
    setFormMcpJson('{}');
    setFormPluginsJson('{}');
    setEditing(true);
  }

  function editProfile(p: AgentProfile): void {
    setErrorMsg(null);
    setEditingId(p.id);
    setFormName(p.name);
    setFormDirectives(p.directives_md ?? '');
    setFormSkillsJson(JSON.stringify(p.skills ?? [], null, 2));
    setFormMcpJson(JSON.stringify(p.mcp_servers ?? {}, null, 2));
    setFormPluginsJson(JSON.stringify(p.plugins ?? {}, null, 2));
    setEditing(true);
  }

  async function saveProfile(): Promise<void> {
    setErrorMsg(null);
    const name = formName().trim();
    if (!name) {
      setErrorMsg('Profile name is required.');
      return;
    }
    let skills: AgentProfile['skills'];
    let mcpServers: AgentProfile['mcp_servers'];
    let plugins: AgentProfile['plugins'];
    try {
      skills = JSON.parse(formSkillsJson() || '[]') as AgentProfile['skills'];
      mcpServers = JSON.parse(formMcpJson() || '{}') as AgentProfile['mcp_servers'];
      plugins = JSON.parse(formPluginsJson() || '{}') as AgentProfile['plugins'];
    } catch (err) {
      setErrorMsg(
        'Invalid JSON in skills, MCP servers, or plugins: ' +
          (err instanceof Error ? err.message : String(err)),
      );
      return;
    }

    setBusy(true);
    try {
      const payload = {
        name,
        directives_md: formDirectives(),
        skills,
        mcp_servers: mcpServers,
        plugins,
      };
      const id = editingId();
      if (id) {
        await app.agentProfiles.update(id, payload);
      } else {
        await app.agentProfiles.create(payload);
      }
      setEditing(false);
    } catch (err) {
      setErrorMsg(err instanceof Error ? err.message : String(err));
    } finally {
      setBusy(false);
    }
  }

  async function saveGlobalDefault(): Promise<void> {
    setErrorMsg(null);
    setBusy(true);
    try {
      await app.agentProfiles.upsertBinding({
        scope_type: 'global',
        scope_id: 'default',
        setup_mode: globalMode(),
        profile_id: globalProfileId() || undefined,
      });
    } catch (err) {
      setErrorMsg(err instanceof Error ? err.message : String(err));
    } finally {
      setBusy(false);
    }
  }

  async function deleteProfile(p: AgentProfile): Promise<void> {
    await app.agentProfiles.remove(p.id);
  }

  return (
    <div
      id="settings-agent-profiles"
      class="rounded-[var(--sy-radius-lg)] bg-[var(--sy-surface-card)] p-4 space-y-4"
      data-testid="settings-agent-profiles"
    >
      <div class="flex flex-wrap items-center justify-between gap-2">
        <div>
          <div class="fs-11 font-semibold uppercase tracking-wider text-[var(--sy-text-muted)]">
            Isolated Agent Profiles
          </div>
          <p class="m-0 mt-1 fs-12 text-[var(--sy-text-secondary)]">
            Write directives, tag-filtered skills, managed MCP servers, and provider plugins once.
            Syre compiles them into each CLI&apos;s native layout in <code>managed</code>,{' '}
            <code>layered</code>, or <code>host_specific</code> mode.
          </p>
        </div>
        <button type="button" class="sy-btn sy-btn-soft fs-11.5" onClick={openNew}>
          {editing() ? 'Close Editor' : '+ New Profile'}
        </button>
      </div>

      <Show when={errorMsg()}>
        {(err) => (
          <div
            role="alert"
            class="rounded-[var(--sy-radius-md)] bg-[var(--sy-red-soft)] text-[var(--sy-red)] px-3 py-2 fs-12"
          >
            {err()}
          </div>
        )}
      </Show>

      {/* Global Default Setup Mode & Profile */}
      <div class="rounded-[var(--sy-radius-md)] bg-[var(--sy-surface-well)] p-3 flex flex-wrap items-end gap-3">
        <label class="space-y-1 flex-1 min-w-[160px]">
          <span class="fs-11 text-[var(--sy-text-muted)]">Global Default Mode</span>
          <select
            class="sy-field w-full"
            name="ap_global_mode"
            value={globalMode()}
            onChange={(e) => setGlobalMode(e.currentTarget.value as AgentSetupMode)}
          >
            <option value="managed">managed (hermetic fleet default)</option>
            <option value="layered">layered (host config allowlist + Syre overlay)</option>
            <option value="host_specific">host_specific (native host dotfiles)</option>
          </select>
        </label>
        <label class="space-y-1 flex-1 min-w-[180px]">
          <span class="fs-11 text-[var(--sy-text-muted)]">Global Default Profile</span>
          <select
            class="sy-field w-full"
            name="ap_global_profile"
            value={globalProfileId()}
            onChange={(e) => setGlobalProfileId(e.currentTarget.value)}
          >
            <option value="">None</option>
            <For each={app.agentProfiles.profiles()} keyed={(p) => p.id}>
              {(p) => (
                <option value={p().id} selected={globalProfileId() === p().id}>
                  {p().name}
                </option>
              )}
            </For>
          </select>
        </label>
        <button
          type="button"
          class="sy-btn sy-btn-primary fs-11.5"
          disabled={busy()}
          onClick={() => void saveGlobalDefault()}
        >
          Save Default
        </button>
      </div>

      <Show when={editing()}>
        <div class="rounded-[var(--sy-radius-md)] bg-[var(--sy-surface-well)] p-3 space-y-2.5">
          <div class="fs-12 font-medium text-[var(--sy-text)]">
            {editingId() ? 'Edit Agent Profile' : 'Create Agent Profile'}
          </div>
          <label class="block space-y-1">
            <span class="fs-11 text-[var(--sy-text-muted)]">Profile Name</span>
            <input
              class="sy-field w-full"
              type="text"
              placeholder="e.g. Default Fleet Setup"
              name="ap_name"
              value={formName()}
              onInput={(e) => setFormName(e.currentTarget.value)}
            />
          </label>
          <label class="block space-y-1">
            <span class="fs-11 text-[var(--sy-text-muted)]">
              Global Directives (compiled to CLAUDE.md / AGENTS.md / CLI flags)
            </span>
            <textarea
              class="sy-field w-full font-mono-ide fs-11.5"
              rows={4}
              placeholder="# Fleet coding guidelines..."
              name="ap_directives"
              value={formDirectives()}
              onInput={(e) => setFormDirectives(e.currentTarget.value)}
            />
          </label>
          <div class="grid grid-cols-1 md:grid-cols-2 gap-2">
            <label class="block space-y-1">
              <span class="fs-11 text-[var(--sy-text-muted)]">
                Skills JSON (array of name, tags, skill_md)
              </span>
              <textarea
                class="sy-field w-full font-mono-ide fs-11"
                rows={4}
                name="ap_skills"
                value={formSkillsJson()}
                onInput={(e) => setFormSkillsJson(e.currentTarget.value)}
              />
            </label>
            <label class="block space-y-1">
              <span class="fs-11 text-[var(--sy-text-muted)]">
                MCP Servers JSON (map of server name to command/args/url)
              </span>
              <textarea
                class="sy-field w-full font-mono-ide fs-11"
                rows={4}
                name="ap_mcp"
                value={formMcpJson()}
                onInput={(e) => setFormMcpJson(e.currentTarget.value)}
              />
            </label>
          </div>
          <label class="block space-y-1">
            <span class="fs-11 text-[var(--sy-text-muted)]">
              Provider-Keyed Plugins JSON (map of provider id to plugin list)
            </span>
            <textarea
              class="sy-field w-full font-mono-ide fs-11"
              rows={2}
              name="ap_plugins"
              value={formPluginsJson()}
              onInput={(e) => setFormPluginsJson(e.currentTarget.value)}
            />
          </label>
          <div class="flex justify-end gap-2">
            <button
              type="button"
              class="sy-btn sy-btn-soft fs-12"
              onClick={() => setEditing(false)}
            >
              Cancel
            </button>
            <button
              type="button"
              class="sy-btn sy-btn-primary fs-12"
              disabled={busy()}
              onClick={() => void saveProfile()}
            >
              {busy() ? 'Saving…' : 'Save Profile'}
            </button>
          </div>
        </div>
      </Show>

      <Show
        when={app.agentProfiles.profiles().length > 0}
        fallback={
          <p class="m-0 fs-12 text-[var(--sy-text-muted)]">
            No canonical Agent Profiles defined yet.
          </p>
        }
      >
        <div class="divide-y divide-[var(--sy-hairline)] rounded-[var(--sy-radius-md)] border border-[var(--sy-hairline)]">
          <For each={app.agentProfiles.profiles()} keyed={(p) => p.id}>
            {(p) => (
              <div class="flex flex-wrap items-center justify-between gap-2 px-3 py-2.5">
                <div class="min-w-0">
                  <div class="flex items-center gap-2">
                    <span class="fs-12.5 font-medium text-[var(--sy-text)]">{p().name}</span>
                    <span class="px-1.5 py-0.5 rounded bg-[var(--sy-surface-well)] font-mono-ide fs-10 text-[var(--sy-text-muted)]">
                      {shortSha(p().content_hash)}
                    </span>
                  </div>
                  <div class="fs-11 text-[var(--sy-text-muted)] mt-0.5">
                    {p().skills.length} skills · {mcpCount(p())} MCP servers
                  </div>
                </div>
                <div class="flex items-center gap-1.5">
                  <button
                    type="button"
                    class="sy-btn sy-btn-sm sy-btn-soft fs-11"
                    onClick={() => editProfile(p())}
                  >
                    Edit
                  </button>
                  <button
                    type="button"
                    class="sy-btn sy-btn-sm sy-btn-danger fs-11"
                    onClick={() => void deleteProfile(p())}
                  >
                    Delete
                  </button>
                </div>
              </div>
            )}
          </For>
        </div>
      </Show>
    </div>
  );
}

export default AgentProfilesSettings;
