import { ChangeDetectionStrategy, Component, computed, inject, output, signal } from '@angular/core';
import { Router } from '@angular/router';
import { FleetStore } from '../core/state/fleet.store';
import { DecisionsStore } from '../core/state/decisions.store';
import { WorkStore } from '../core/state/work.store';
import { IconComponent } from '../shared/icon.component';
import { IssueIdComponent } from '../shared/issue-id.component';
import { ModalDialogComponent } from '../shared/modal-dialog.component';
import { VIEWS } from '../app.routes';
import { IssueStore } from '../core/state/issue.store';
import { displayId, issueInternalNote, issueLabel, issueMatchesId } from '../core/models/issue-label';
import { ViewUiStore } from './view-ui.store';
import { EntryContext, viewContext } from './session-entry';

interface Item {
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

/** ⌘K: jump to a view, a session, a machine, or run an action. */
@Component({
  selector: 'sy-quick-palette',
  standalone: true,
  changeDetection: ChangeDetectionStrategy.OnPush,
  imports: [IconComponent, IssueIdComponent, ModalDialogComponent],
  template: `
    <app-modal-dialog label="Search and commands" align="top" panelClass="w-full max-w-xl rounded-[var(--sy-radius-xl)] bg-[var(--sy-surface-2)] overflow-hidden" (close)="close.emit()">
      <div class="p-2.5 border-b border-[var(--sy-hairline)]">
        <div class="flex items-center gap-2.5 rounded-[var(--sy-radius-md)] bg-[var(--sy-surface-1)] px-3 h-10 has-[:focus-visible]:bg-[var(--sy-surface-2)]">
          <app-icon name="search" [size]="15" />
          <input
            type="text"
            role="combobox"
            aria-label="Search work, machines, or run a command"
            aria-autocomplete="list"
            aria-expanded="true"
            aria-controls="sy-quick-palette-list"
            [attr.aria-activedescendant]="items().length ? 'sy-qp-' + active() : null"
            placeholder="Search work, machines, or run a command"
            autofocus
            class="flex-1 bg-transparent fs-13 text-[var(--sy-text)] placeholder:text-[var(--sy-text-muted)] outline-none"
            [value]="query()"
            (input)="query.set($any($event.target).value); active.set(0)"
            (keydown)="onKey($event)"
          />
        </div>
      </div>
      <div id="sy-quick-palette-list" class="max-h-[380px] overflow-y-auto p-2 fs-12.5" [attr.role]="items().length ? 'listbox' : null" aria-label="Results">
        @if (items().length === 0) {
          <p class="py-8 text-center text-[var(--sy-text-muted)]" role="status">Nothing matches.</p>
        }
        @for (it of items(); track it.id; let i = $index) {
          @if (i === 0 || items()[i - 1].group !== it.group) {
            <div class="px-2.5 pt-2 pb-1 fs-10.5 font-semibold uppercase tracking-wider text-[var(--sy-text-muted)]" aria-hidden="true">{{ it.group }}</div>
          }
          <button
            type="button"
            role="option"
            tabindex="-1"
            [id]="'sy-qp-' + i"
            [attr.aria-selected]="active() === i"
            class="sy-hit w-full flex items-center gap-2.5 rounded-[var(--sy-radius-md)] px-2.5 py-2 text-left"
            [class.bg-[var(--sy-raised-strong)]]="active() === i"
            (mouseenter)="active.set(i)"
            (click)="run(it)"
          >
            <app-icon [name]="it.icon" [size]="14" />
            @if (it.issueRef) {
              <sy-issue-id class="fs-11.5 text-[var(--sy-text-muted)]" [label]="it.issueRef" [note]="it.issueNote" />
            }
            <span class="truncate text-[var(--sy-text)]">{{ it.label }}</span>
            @if (it.sub) {
              <span class="truncate fs-11.5 text-[var(--sy-text-muted)]">{{ it.sub }}</span>
            }
            <span class="flex-1"></span>
            @if (it.keys) {
              <span class="sy-kbd">{{ it.keys }}</span>
            }
          </button>
        }
      </div>
    </app-modal-dialog>
  `,
})
export class QuickPaletteComponent {
  readonly close = output<void>();
  private readonly router = inject(Router);
  private readonly ui = inject(ViewUiStore);
  private readonly work = inject(WorkStore);
  private readonly fleet = inject(FleetStore);
  private readonly decisions = inject(DecisionsStore);
  private readonly issues = inject(IssueStore);

  readonly query = signal('');
  readonly active = signal(0);

  private readonly all = computed<Item[]>(() => {
    const go = (path: unknown[]) => () => void this.router.navigate(path);
    const out: Item[] = VIEWS.map((v) => ({
      id: `view-${v.id}`,
      group: 'Views',
      label: `Go to ${v.label}`,
      icon: v.icon,
      keys: v.key,
      run: go(['/', v.id]),
    }));
    for (const it of this.work.items().slice(0, 60)) {
      if (it.sessionKind === 'terminal') continue;
      out.push({
        id: `s-${it.id}`,
        group: 'Sessions',
        label: it.title,
        sub: [displayId(it.sid), it.agent, it.machine, it.status].filter(Boolean).join(' · '),
        icon: it.agent,
        run: go(['/work', it.sid]),
      });
    }
    // Issues by the ID people know, with Syre's own after it, so either finds one (SYR-0Q9FS).
    const open = this.issues
      .issues()
      .filter((t) => t.status !== 'done' && t.status !== 'canceled')
      .sort((a, b) => (b.updated_at || '').localeCompare(a.updated_at || ''))
      .slice(0, 60);
    for (const t of open) {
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
        // Any reference the hub resolves finds it, an outdated slug included (I7QK3M-old-slug).
        names: (q) => issueMatchesId(t, q),
        run: go(['/plan', t.sid]),
      });
    }
    for (const w of this.fleet.workers()) {
      out.push({ id: `m-${w.id}`, group: 'Machines', label: w.name, sub: `${displayId(w.sid)} · ${w.status}`, icon: 'server', run: go(['/fleet', w.sid]) });
    }
    for (const w of this.fleet.workers()) {
      if (w.status !== 'online') continue;
      out.push({
        id: `term-${w.id}`,
        group: 'Terminals',
        label: `Open terminal on ${w.name}`,
        sub: `${displayId(w.sid)} · shell in ~`,
        icon: 'shell',
        run: () => this.ui.openTerminal(w.id),
      });
    }
    const act = (id: string, label: string, icon: string, run: () => void): Item => ({ id, group: 'Actions', label, icon, run });
    out.push(
      act('new-chat', 'New agent chat…', 'plus', () => this.ui.newSession('chat', null, this.viewContext())),
      act('questions', 'Open all decisions', 'question', () => this.decisions.open()),
      act('add-machine', 'Add a machine…', 'server', () => this.ui.openMachines('add')),
      act('machines', 'Machines…', 'server', () => this.ui.openMachines()),
      act('settings', 'Settings', 'settings', () => this.ui.openSettings()),
      act('updates', 'Check for Updates…', 'release', () => this.ui.updatesOpen.set(true)),
      {
        id: 'forges',
        group: 'Actions',
        label: 'Forges',
        sub: 'GitHub, GitLab and Forgejo credentials',
        icon: 'git-branch',
        run: () => this.ui.openSettings('forges'),
      },
      act('devices', 'Devices (signed-in browsers, phones, CLIs)…', 'monitor', () => this.ui.devicesOpen.set('list')),
      act('add-device', 'Add a device (sign in a phone or browser)…', 'phone', () => this.ui.devicesOpen.set('add')),
      act('connect-mcp', 'Connect an MCP client…', 'key', () => this.ui.devicesOpen.set('mcp')),
      act('inbox', 'Decisions inbox (phone view)', 'bell', go(['/inbox'])),
      act('projects', 'Projects and repos…', 'project', () => this.ui.projectsOpen.set(true)),
      act('audit', 'Audit log', 'shield', () => this.ui.auditOpen.set(true)),
      act('decisions', 'Decisions & Autopilot audit log', 'orchestrator', () => this.ui.decisionsOpen.set(true)),
    );
    return out;
  });

  readonly items = computed(() => {
    const q = this.query().trim().toLowerCase();
    if (!q) return this.all();
    return this.all().filter((i) => `${i.issueRef ?? ''} ${i.label} ${i.sub ?? ''} ${i.group}`.toLowerCase().includes(q) || !!i.names?.(q));
  });

  onKey(ev: KeyboardEvent): void {
    const n = this.items().length;
    if (!n) return;
    switch (ev.key) {
      case 'ArrowDown':
        ev.preventDefault();
        this.active.set((this.active() + 1) % n);
        break;
      case 'ArrowUp':
        ev.preventDefault();
        this.active.set((this.active() - 1 + n) % n);
        break;
      case 'Home':
        ev.preventDefault();
        this.active.set(0);
        break;
      case 'End':
        ev.preventDefault();
        this.active.set(n - 1);
        break;
      case 'Enter': {
        ev.preventDefault();
        const it = this.items()[this.active()];
        if (it) this.run(it);
        break;
      }
    }
  }

  run(it: Item): void {
    this.close.emit();
    it.run();
  }

  /** What the current view says about new work: its issue on Plan, its machine on Fleet. */
  viewContext(): EntryContext {
    return viewContext(this.router.url, {
      issueBySid: (sid) => this.issues.bySid(sid),
      workerBySid: (sid) => this.fleet.workers().find((w) => w.sid === sid || w.id === sid),
      inspectedWorkerId: this.ui.inspectedWorkerId(),
    });
  }
}
