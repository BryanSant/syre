import { useInRouter, useLocation, useNavigate } from '@solidjs/router';
import { For, Show, createMemo, createSignal } from 'solid-js';
import { useApp } from '../core/app-context';
import {
  displayId,
  issueInternalNote,
  issueLabel,
  issueMatchesId,
} from '../core/models/issue-label';
import { Icon } from '../shared/Icon';
import { IssueId } from '../shared/IssueId';
import { ModalDialog } from '../shared/ModalDialog';
import { VIEWS } from './nav-views';
import { type EntryContext, viewContext } from './session-entry';

interface PaletteItem {
  id: string;
  group: string;
  issueRef?: string;
  issueNote?: string;
  label: string;
  sub?: string;
  icon: string;
  keys?: string;
  /** Whether the query names this item, beyond its text (an issue by any of its references). */
  names?: (q: string) => boolean;
  run: () => void;
}

export interface QuickPaletteProps {
  onClose: () => void;
}

/** ⌘K: jump to a view, a session, a machine, or run an action. */
export function QuickPalette(props: QuickPaletteProps) {
  const app = useApp();
  const inRouter = useInRouter();
  const routerNavigate = inRouter ? useNavigate() : null;
  const location = inRouter ? useLocation() : null;

  const [query, setQuery] = createSignal('');
  const [active, setActive] = createSignal(0);

  const navigateTo = (path: string) => {
    if (routerNavigate) {
      routerNavigate(path);
    } else if (typeof window !== 'undefined') {
      window.history.pushState({}, '', path);
      window.dispatchEvent(new PopStateEvent('popstate'));
    }
  };

  /** What the current view says about new work: its issue on Plan, its machine on Fleet. */
  const currentViewContext = (): EntryContext => {
    const url = location
      ? `${location.pathname}${location.search}`
      : typeof window !== 'undefined'
        ? `${window.location.pathname}${window.location.search}`
        : '/';
    return viewContext(url, {
      issueBySid: (sid) => app.issues.bySid(sid),
      workerBySid: (sid) => app.fleet.workers().find((w) => w.sid === sid || w.id === sid),
      inspectedWorkerId: app.ui.inspectedWorkerId(),
    });
  };

  const all = createMemo<PaletteItem[]>(() => {
    const go = (path: string) => () => navigateTo(path);
    const out: PaletteItem[] = VIEWS.map((v) => ({
      id: `view-${v.id}`,
      group: 'Views',
      label: `Go to ${v.label}`,
      icon: v.icon,
      keys: v.key,
      run: go(`/${v.id}`),
    }));

    for (const it of app.work.items().slice(0, 60)) {
      if (it.sessionKind === 'terminal') continue;
      out.push({
        id: `s-${it.id}`,
        group: 'Sessions',
        label: it.title,
        sub: [displayId(it.sid), it.agent, it.machine, it.status].filter(Boolean).join(' · '),
        icon: it.agent,
        run: go(`/work/${encodeURIComponent(it.sid)}`),
      });
    }

    const openIssues = app.issues
      .issues()
      .filter((t) => t.status !== 'done' && t.status !== 'canceled')
      .sort((a, b) => (b.updated_at || '').localeCompare(a.updated_at || ''))
      .slice(0, 60);

    for (const t of openIssues) {
      const label = issueLabel(t);
      const note = issueInternalNote(t);
      out.push({
        id: `t-${t.id}`,
        group: 'Issues',
        issueRef: label,
        issueNote: note,
        label: t.title,
        sub: [note, t.status, t.priority].filter(Boolean).join(' · '),
        icon: 'list-todo',
        names: (q) => issueMatchesId(t, q),
        run: go(`/plan/${encodeURIComponent(t.sid)}`),
      });
    }

    for (const w of app.fleet.workers()) {
      out.push({
        id: `m-${w.id}`,
        group: 'Machines',
        label: w.name,
        sub: `${displayId(w.sid)} · ${w.status}`,
        icon: 'server',
        run: go(`/fleet/${encodeURIComponent(w.sid)}`),
      });
    }

    for (const w of app.fleet.workers()) {
      if (w.status !== 'online') continue;
      out.push({
        id: `term-${w.id}`,
        group: 'Terminals',
        label: `Open terminal on ${w.name}`,
        sub: `${displayId(w.sid)} · shell in ~`,
        icon: 'shell',
        run: () => app.ui.openTerminal(w.id),
      });
    }

    const act = (id: string, label: string, icon: string, run: () => void): PaletteItem => ({
      id,
      group: 'Actions',
      label,
      icon,
      run,
    });

    out.push(
      act('new-chat', 'New agent chat…', 'plus', () =>
        app.ui.newSession('chat', null, currentViewContext()),
      ),
      act('questions', 'Open all decisions', 'question', () => app.decisions.open()),
      act('add-machine', 'Add a machine…', 'server', () => app.ui.openMachines('add')),
      act('machines', 'Machines…', 'server', () => app.ui.openMachines()),
      act('settings', 'Settings', 'settings', () => app.ui.openSettings()),
      act('updates', 'Check for Updates…', 'release', () => app.ui.updatesOpen.set(true)),
      {
        id: 'forges',
        group: 'Actions',
        label: 'Forges',
        sub: 'GitHub, GitLab and Forgejo credentials',
        icon: 'git-branch',
        run: () => app.ui.openSettings('forges'),
      },
      act('devices', 'Devices (signed-in browsers, phones, CLIs)…', 'monitor', () =>
        app.ui.devicesOpen.set('list'),
      ),
      act('add-device', 'Add a device (sign in a phone or browser)…', 'phone', () =>
        app.ui.devicesOpen.set('add'),
      ),
      act('connect-mcp', 'Connect an MCP client…', 'key', () => app.ui.devicesOpen.set('mcp')),
      act('inbox', 'Decisions inbox (phone view)', 'bell', go('/inbox')),
      act('projects', 'Projects and repos…', 'project', () => app.ui.projectsOpen.set(true)),
      act('audit', 'Audit log', 'shield', () => app.ui.auditOpen.set(true)),
      act('decisions', 'Decisions & Autopilot audit log', 'orchestrator', () =>
        app.ui.decisionsOpen.set(true),
      ),
    );

    return out;
  });

  const items = createMemo(() => {
    const q = query().trim().toLowerCase();
    if (!q) return all();
    return all().filter(
      (i) =>
        `${i.issueRef ?? ''} ${i.label} ${i.sub ?? ''} ${i.group}`.toLowerCase().includes(q) ||
        !!i.names?.(q),
    );
  });

  const run = (it: PaletteItem) => {
    props.onClose();
    it.run();
  };

  let listEl: HTMLDivElement | undefined;
  /** Moves the keyboard selection and keeps the option in view. */
  const moveTo = (i: number) => {
    setActive(i);
    listEl?.querySelector(`#sy-qp-${i}`)?.scrollIntoView({ block: 'nearest' });
  };

  const onKeyDown = (ev: KeyboardEvent) => {
    const list = items();
    const n = list.length;
    if (!n) return;
    switch (ev.key) {
      case 'ArrowDown':
        ev.preventDefault();
        moveTo((active() + 1) % n);
        break;
      case 'ArrowUp':
        ev.preventDefault();
        moveTo((active() - 1 + n) % n);
        break;
      case 'Home':
        ev.preventDefault();
        moveTo(0);
        break;
      case 'End':
        ev.preventDefault();
        moveTo(n - 1);
        break;
      case 'Enter': {
        ev.preventDefault();
        const it = list[active()];
        if (it) run(it);
        break;
      }
    }
  };

  return (
    <ModalDialog
      open={true}
      onOpenChange={(open) => {
        if (!open) props.onClose();
      }}
      label="Search and commands"
      align="top"
      panelClass="w-full max-w-xl rounded-[var(--sy-radius-xl)] bg-[var(--sy-surface-2)] overflow-hidden"
    >
      <div class="p-2.5 border-b border-[var(--sy-hairline)]">
        <div class="flex items-center gap-2.5 rounded-[var(--sy-radius-md)] bg-[var(--sy-surface-1)] px-3 h-10 has-[:focus-visible]:bg-[var(--sy-surface-2)]">
          <Icon name="search" size={15} />
          <input
            type="text"
            role="combobox"
            aria-label="Search work, machines, or run a command"
            aria-autocomplete="list"
            aria-expanded="true"
            aria-controls="sy-quick-palette-list"
            aria-activedescendant={items().length ? `sy-qp-${active()}` : undefined}
            placeholder="Search work, machines, or run a command"
            data-dialog-focus=""
            class="flex-1 bg-transparent fs-13 text-[var(--sy-text)] placeholder:text-[var(--sy-text-muted)] outline-none"
            value={query()}
            onInput={(ev) => {
              setQuery(ev.currentTarget.value);
              setActive(0);
            }}
            onKeyDown={onKeyDown}
          />
        </div>
      </div>

      <div
        ref={(el) => {
          listEl = el;
        }}
        id="sy-quick-palette-list"
        class="max-h-[380px] overflow-y-auto p-2 fs-12.5"
        role={items().length ? 'listbox' : undefined}
        aria-label="Results"
      >
        <Show when={items().length === 0}>
          <p class="py-8 text-center text-[var(--sy-text-muted)]" role="status">
            Nothing matches.
          </p>
        </Show>
        <For each={items()} keyed={(it) => it.id}>
          {(it, i) => (
            <>
              <Show when={i() === 0 || items()[i() - 1]?.group !== it().group}>
                <div
                  class="px-2.5 pt-2 pb-1 fs-10.5 font-semibold uppercase tracking-wider text-[var(--sy-text-muted)]"
                  aria-hidden="true"
                >
                  {it().group}
                </div>
              </Show>
              <button
                type="button"
                role="option"
                tabindex={-1}
                id={`sy-qp-${i()}`}
                aria-selected={active() === i() ? 'true' : 'false'}
                class={[
                  'sy-hit w-full flex items-center gap-2.5 rounded-[var(--sy-radius-md)] px-2.5 py-2 text-left',
                  { 'bg-[var(--sy-raised-strong)]': active() === i() },
                ]}
                onMouseEnter={() => setActive(i())}
                onClick={() => run(it())}
              >
                <Icon name={it().icon} size={14} />
                <Show when={it().issueRef}>
                  <IssueId
                    class="fs-11.5 text-[var(--sy-text-muted)]"
                    label={it().issueRef}
                    note={it().issueNote}
                  />
                </Show>
                <span class="truncate text-[var(--sy-text)]">{it().label}</span>
                <Show when={it().sub}>
                  <span class="truncate fs-11.5 text-[var(--sy-text-muted)]">{it().sub}</span>
                </Show>
                <span class="flex-1" />
                <Show when={it().keys}>
                  <span class="sy-kbd">{it().keys}</span>
                </Show>
              </button>
            </>
          )}
        </For>
      </div>
    </ModalDialog>
  );
}

export default QuickPalette;
