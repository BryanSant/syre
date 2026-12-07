import { useInRouter, useNavigate, useParams, useSearchParams } from '@solidjs/router';
import {
  For,
  Loading,
  Match,
  Show,
  Switch,
  createEffect,
  createMemo,
  createSignal,
  lazy,
  onSettled,
  untrack,
} from 'solid-js';
import { useApp } from '../../core/app-context';
import { routeSid } from '../../core/routing/sid-links';
import type { WorkItem } from '../../core/state/work-logic';
import { ChatView, type ChatViewHandle } from '../../features/chat/ChatView';
import { LoadAvatar } from '../../shared/ActivitySpinner';
import { CapacityBar, formatGB } from '../../shared/CapacityBar';
import { loadTextColor, spinnerMachine } from '../../shared/spinner-logic';
import type { ContextMenuEntry } from '../../shared/context-menu/context-menu.models';
import { displayId } from '../../shared/DisplayId';
import { pathParts } from '../../shared/file-path/path-display';
import type { FileViewRequest } from '../../shared/file-viewer/file-view-model';
import { Icon } from '../../shared/Icon';
import { ENTER_POP, createFlip } from '../../shared/motion/motion';
import { ModalDialog } from '../../shared/ModalDialog';
import { Tooltip } from '../../shared/Tooltip';
import { PaneSash } from '../PaneSash';
import { MIN_MAIN_WIDTH, VIEW_PANELS, fitSidePanels } from '../view-ui.store';
import { DecisionsRail } from './DecisionsRail';
import { FirstRun } from './FirstRun';
import { QueueRail } from './QueueRail';
import { SessionTab, type SessionTabHandle } from './SessionTab';
import { TerminalTab } from './TerminalTab';
import {
  disambiguateTabLabels,
  sessionFullTitle,
  sessionTabLabel,
  sessionTabTooltip,
} from './work-tab-labels';
import './WorkView.css';

const FileViewer = lazy(() => import('../../shared/file-viewer/FileViewer'));
const XtermPane = lazy(() => import('../../features/terminal/XtermPane'));

export const ORCHESTRATOR = 'orchestrator';
const LOGIN_TAB_PREFIX = 'login:';

export function loginTabId(ptyId: string): string {
  return `${LOGIN_TAB_PREFIX}${ptyId}`;
}

function isLoginTabId(id: string): boolean {
  return id.startsWith(LOGIN_TAB_PREFIX);
}

function loginPtyIdFromTab(id: string): string {
  return id.slice(LOGIN_TAB_PREFIX.length);
}

interface TabItem {
  id: string;
  sid: string;
  label: string;
  /** The session has no real title yet: its label is an italic "New session". */
  untitled?: boolean;
  fullTitle?: string;
  tooltip?: string;
  icon: string;
  attention: boolean;
  canRename?: boolean;
  file?: FileViewRequest;
  loginPtyId?: string;
}

/**
 * 1 Work, the desktop default: chatting with the orchestrator is the main job. Queue
 * on the left, the conversation tabs in the centre (the orchestrator pinned, any
 * agent session as another tab), the unified Decisions rail on the right, the fleet/quota
 * strip at the bottom. The header's layout buttons hide either side panel. On a fresh hub
 * the orchestrator tab is the welcome.
 */
export function WorkView() {
  const app = useApp();
  const inRouter = useInRouter();
  const params = inRouter ? useParams<{ sid?: string }>() : ({} as { sid?: string });
  const [searchParams] = inRouter
    ? useSearchParams()
    : [{} as Record<string, string | string[] | undefined>];
  const routerNavigate = inRouter ? useNavigate() : null;

  const navigateTo = (path: string) => {
    if (routerNavigate) {
      routerNavigate(path);
    } else if (typeof window !== 'undefined') {
      window.history.pushState({}, '', path);
      window.dispatchEvent(new PopStateEvent('popstate'));
    }
  };

  let splitRowEl: HTMLDivElement | undefined;
  let tabStripEl: HTMLDivElement | undefined;
  let pinnedOrchestratorEl: HTMLDivElement | undefined;
  let tabViewportEl: HTMLDivElement | undefined;
  let tabTrackEl: HTMLDivElement | undefined;
  let chatViewHandle: ChatViewHandle | null = null;
  let sessionTabHandle: SessionTabHandle | null = null;
  let pendingInitialDraft = '';
  let keepTabFocus = false;
  let renameHandled = false;

  const [renamingTabId, setRenamingTabId] = createSignal<string | null>(null);
  const [renameDraft, setRenameDraft] = createSignal('');
  const [welcomeDismissed, setWelcomeDismissed] = createSignal(false);
  const [sawFirstRun, setSawFirstRun] = createSignal(false);
  const [confirmClose, setConfirmClose] = createSignal<{ id: string; command: string } | null>(
    null,
  );
  const [containerWidth, setContainerWidth] = createSignal(0);
  const [leftAtBreakpoint, setLeftAtBreakpoint] = createSignal(true);
  const [rightAtBreakpoint, setRightAtBreakpoint] = createSignal(true);
  const [tabsOverflow, setTabsOverflow] = createSignal(false);
  const [canScrollTabsLeft, setCanScrollTabsLeft] = createSignal(false);
  const [canScrollTabsRight, setCanScrollTabsRight] = createSignal(false);

  const fleetCap = createMemo(() => app.fleet.fleetCapacity());
  const fleetMachine = createMemo(() => spinnerMachine('Fleet', fleetCap().load));
  const fleetLoadPct = createMemo(() => {
    const fl = fleetCap().load;
    return fl ? Math.round(fl.score * 100) : null;
  });
  const fleetLoadColor = createMemo(() => loadTextColor(fleetCap().load?.score ?? null));
  const renameInputWidthCh = createMemo(() =>
    Math.min(34, Math.max(12, renameDraft().length + 2)),
  );

  const sid = createMemo(() => routeSid(params.sid ?? ''));
  const fileParam = createMemo(() => {
    const v = searchParams.file;
    return Array.isArray(v) ? (v[0] ?? '') : (v ?? '');
  });
  const activeFile = createMemo(() => {
    const key = fileParam();
    const req = key ? app.workTabs.file(key) : null;
    return req ? { key, req } : null;
  });
  const loginParam = createMemo(() => {
    const v = searchParams.login;
    return Array.isArray(v) ? (v[0] ?? '') : (v ?? '');
  });
  const activeHandover = createMemo(() => {
    const id = loginParam();
    return id ? (app.relogin.handover(id) ?? null) : null;
  });

  const showWelcome = createMemo(
    () => app.ui.firstRun() || (sawFirstRun() && !welcomeDismissed()),
  );

  const activeItem = createMemo<WorkItem | null>(() => {
    const s = sid();
    const it = s ? (app.work.bySid(s) ?? null) : null;
    return it?.chat?.fleet_tools ? null : it;
  });

  const orchestratorChat = createMemo(() => {
    const s = sid();
    if (!s || activeItem()) return null;
    return app.orchestrator.sessions().find((c) => c.sid === s || c.id === s) ?? null;
  });

  const activeId = createMemo(() => {
    if (activeHandover()) return loginTabId(activeHandover()!.ptyId);
    if (loginParam()) return '';
    if (activeFile()) return activeFile()!.key;
    if (fileParam()) return '';
    if (activeItem()) return activeItem()!.id;
    if (orchestratorChat()) return ORCHESTRATOR;
    return sid() ? '' : ORCHESTRATOR;
  });

  const loadingSid = createMemo(() =>
    sid() && !activeItem() && !orchestratorChat() && !app.ui.workLoaded() ? sid() : '',
  );
  const missingSid = createMemo(() =>
    sid() && !activeItem() && !orchestratorChat() && app.ui.workLoaded() ? sid() : '',
  );

  const tabs = createMemo<TabItem[]>(() => {
    const byId = app.work.byId();
    const out: TabItem[] = [
      {
        id: ORCHESTRATOR,
        sid: '',
        label: 'Orchestrator',
        icon: 'orchestrator',
        attention: false,
        canRename: false,
      },
    ];
    for (const t of app.workTabs.tabs()) {
      if (t.kind === 'file') {
        const parts = pathParts(t.req.path, app.pathRoots.peek(t.req.source));
        out.push({
          id: t.key,
          sid: '',
          label: parts.name,
          tooltip: parts.absolute,
          icon: t.req.mode === 'diff' ? 'file-edit' : 'file',
          attention: false,
          canRename: false,
          file: t.req,
        });
        continue;
      }
      const id = t.id;
      const it = byId[id];
      if (!it || (it.sessionKind === 'terminal' && !it.live)) continue;
      out.push({
        id,
        sid: it.sid,
        label: sessionTabLabel(it),
        untitled: it.untitled,
        fullTitle: it.chat?.title || sessionFullTitle(it),
        tooltip: sessionTabTooltip(it),
        icon: it.sessionKind === 'terminal' ? 'shell' : it.agent,
        attention: it.control === 'ASKING',
        canRename: it.kind === 'chat' && !it.observed && !it.chat?.fleet_tools,
      });
    }
    for (const h of app.relogin.handovers()) {
      out.push({
        id: loginTabId(h.ptyId),
        sid: '',
        label: `Sign in · ${h.label}`,
        icon: 'shell',
        attention: false,
        loginPtyId: h.ptyId,
      });
    }
    return disambiguateTabLabels(out);
  });

  const orchestratorTab = createMemo(() => tabs()[0]);
  const scrollableTabs = createMemo(() => tabs().slice(1));

  // Tabs slide over when one opens, closes or moves, and fade in and out.
  createFlip({
    host: () => tabTrackEl,
    keys: () => scrollableTabs().map((t) => t.id),
    enter: ENTER_POP,
  });
  const scrollableTabIds = createMemo(() => {
    const renaming = renamingTabId();
    const ids = scrollableTabs()
      .filter((t) => t.id !== renaming)
      .map((t) => `sy-ctab-${t.id}`);
    return ids.length ? ids.join(' ') : undefined;
  });

  const leftSpec = VIEW_PANELS['work'].left!;
  const rightSpec = VIEW_PANELS['work'].right!;
  const leftBounds = createMemo(() => app.ui.panelBounds('work', 'left') ?? leftSpec);
  const rightBounds = createMemo(() => app.ui.panelBounds('work', 'right') ?? rightSpec);

  const fittedPanels = createMemo(() => {
    const leftOn = app.ui.panelOpen('work', 'left') && leftAtBreakpoint();
    const rightOn = app.ui.panelOpen('work', 'right') && rightAtBreakpoint();
    const lb = leftBounds();
    const rb = rightBounds();
    return fitSidePanels(
      containerWidth(),
      leftOn ? { preferred: app.ui.panelWidth('work', 'left'), min: lb.minWidth, max: lb.maxWidth } : null,
      rightOn
        ? { preferred: app.ui.panelWidth('work', 'right'), min: rb.minWidth, max: rb.maxWidth }
        : null,
    );
  });
  const leftWidth = createMemo(() => fittedPanels().left || app.ui.panelWidth('work', 'left'));
  const rightWidth = createMemo(() => fittedPanels().right || app.ui.panelWidth('work', 'right'));
  const rightMaxWidth = createMemo(() => {
    const cw = containerWidth();
    const rb = rightBounds();
    if (cw <= 0) return rb.maxWidth;
    const other = app.ui.panelOpen('work', 'left') && leftAtBreakpoint() ? leftWidth() : 0;
    return Math.max(rb.minWidth, Math.min(rb.maxWidth, Math.floor(cw - other - MIN_MAIN_WIDTH)));
  });

  const updateTabOverflow = () => {
    const viewport = tabViewportEl;
    const track = tabTrackEl;
    const strip = tabStripEl;
    if (!viewport || !track || !strip) return;
    let arrows = 0;
    for (const b of Array.from(strip.querySelectorAll<HTMLElement>(':scope > .sy-tab-scroll'))) {
      arrows += b.offsetWidth;
    }
    const available = viewport.clientWidth + arrows;
    setTabsOverflow(track.offsetWidth > available);
    setCanScrollTabsLeft(viewport.scrollLeft > 0.5);
    setCanScrollTabsRight(viewport.scrollWidth - viewport.clientWidth - viewport.scrollLeft > 0.5);
  };

  const scrollTabs = (direction: -1 | 1) => {
    if (!tabViewportEl) return;
    tabViewportEl.scrollLeft += direction * Math.max(1, tabViewportEl.clientWidth * 0.8);
    updateTabOverflow();
  };

  const select = (id: string) => {
    if (id === ORCHESTRATOR) {
      navigateTo('/work');
      return;
    }
    if (isLoginTabId(id)) {
      navigateTo(`/work?login=${encodeURIComponent(loginPtyIdFromTab(id))}`);
      return;
    }
    if (app.workTabs.file(id)) {
      navigateTo(`/work?file=${encodeURIComponent(id)}`);
      return;
    }
    const it = app.work.byId()[id];
    if (it) {
      if (it.chat?.fleet_tools) {
        void app.orchestrator.selectSession(it.id);
        navigateTo('/work');
        return;
      }
      navigateTo(`/work/${encodeURIComponent(it.sid)}`);
    }
  };

  const endTerminal = async (id: string) => {
    try {
      await app.api.closeTerminal(id);
    } catch {
      // The tab closes either way; the session list still shows a terminal that didn't end.
    }
  };

  const closeTab = (id: string) => {
    const wasActive = activeId() === id;
    const next = app.workTabs.closeTab(id);
    if (wasActive) {
      select(next ? (next.kind === 'file' ? next.key : next.id) : ORCHESTRATOR);
    }
  };

  const cancelTabRename = (restoreFocus = false) => {
    const id = renamingTabId();
    renameHandled = true;
    setRenamingTabId(null);
    if (restoreFocus && id) {
      queueMicrotask(() => document.getElementById(`sy-ctab-${id}`)?.focus());
    }
  };

  const close = (id: string) => {
    if (renamingTabId() === id) {
      cancelTabRename(false);
    }
    if (isLoginTabId(id)) {
      const ptyId = loginPtyIdFromTab(id);
      const wasActive = activeId() === id;
      app.relogin.cancelHandover(ptyId);
      if (wasActive) select(ORCHESTRATOR);
      return;
    }
    if (app.workTabs.file(id)) {
      closeTab(id);
      return;
    }
    const it = app.work.byId()[id];
    if (it?.sessionKind === 'terminal' && it.live) {
      const a = app.work.taskActivity(id);
      if (a?.state === 'working') {
        setConfirmClose({ id, command: a.label || 'A command' });
        return;
      }
      void endTerminal(id);
    }
    closeTab(id);
  };

  const terminate = (id: string) => {
    setConfirmClose(null);
    void endTerminal(id);
    closeTab(id);
  };

  const startTabRename = (id: string) => {
    const tab = tabs().find((t) => t.id === id);
    if (!tab?.canRename) return;
    const current = app.work.byId()[id]?.chat?.title || tab.fullTitle || tab.label;
    renameHandled = false;
    setRenameDraft(current);
    setRenamingTabId(id);
    queueMicrotask(() => {
      const el = document.getElementById(`sy-ctab-rename-${id}`) as HTMLInputElement | null;
      if (!el) return;
      el.focus();
      el.select();
    });
  };

  const commitTabRename = async () => {
    if (renameHandled) return;
    const id = renamingTabId();
    if (!id) return;
    const next = renameDraft().trim();
    const current = (app.work.byId()[id]?.chat?.title ?? '').trim();
    renameHandled = true;
    setRenamingTabId(null);
    if (!next || next === current) return;
    try {
      await app.orchestrator.renameSession(id, next);
    } catch {
      // Leave the existing title in place on failure.
    }
  };

  const onTabRenameKey = (ev: KeyboardEvent) => {
    ev.stopPropagation();
    if (ev.key === 'Enter' && !ev.isComposing) {
      ev.preventDefault();
      void commitTabRename();
    } else if (ev.key === 'Escape') {
      ev.preventDefault();
      cancelTabRename(true);
    }
  };

  const onTabKey = (ev: KeyboardEvent) => {
    if ((ev.target as HTMLElement | null)?.getAttribute('role') !== 'tab') return;
    const list = tabs();
    const i = list.findIndex((t) => t.id === activeId());
    let next = -1;
    if (ev.key === 'ArrowRight') next = (i + 1) % list.length;
    else if (ev.key === 'ArrowLeft') next = (i - 1 + list.length) % list.length;
    else if (ev.key === 'Home') next = 0;
    else if (ev.key === 'End') next = list.length - 1;
    else if (
      (ev.key === 'Delete' || ev.key === 'Backspace') &&
      list[i] &&
      list[i].id !== ORCHESTRATOR
    ) {
      ev.preventDefault();
      close(list[i].id);
      return;
    }
    if (next < 0) return;
    ev.preventDefault();
    keepTabFocus = true;
    select(list[next].id);
    const targetId = list[next].id;
    queueMicrotask(() => document.getElementById(`sy-ctab-${targetId}`)?.focus());
  };

  const openTabMenu = (t: TabItem, ev: MouseEvent) => {
    if (ev.defaultPrevented) return;
    if (app.host.isDesktopApp && app.host.info?.platform === 'macos' && ev.altKey) {
      app.contextMenu.close();
      return;
    }
    const items: ContextMenuEntry[] = [];
    if (t.canRename) {
      items.push({
        id: 'tab-rename',
        label: 'Rename',
        icon: 'edit',
        action: () => startTabRename(t.id),
      });
    }
    if (t.id !== ORCHESTRATOR) {
      items.push({
        id: 'tab-close',
        label: 'Close Tab',
        icon: 'close',
        action: () => close(t.id),
      });
    }
    const otherClosable = tabs().filter((other) => other.id !== ORCHESTRATOR && other.id !== t.id);
    if (otherClosable.length > 0) {
      items.push({
        id: 'tab-close-others',
        label: 'Close Other Tabs',
        action: () => {
          for (const other of otherClosable) close(other.id);
        },
      });
    }
    items.push(
      { type: 'separator' },
      {
        id: 'tab-copy-title',
        label: 'Copy Title',
        icon: 'copy',
        action: () => app.contextMenu.copyText(t.label),
      },
    );
    if (t.sid) {
      const tabSid = t.sid;
      items.push({
        id: 'tab-copy-sid',
        label: 'Copy Session ID',
        icon: 'link',
        action: () => app.contextMenu.copyText(tabSid),
      });
    }
    ev.preventDefault();
    app.contextMenu.open(ev.clientX, ev.clientY, items, 'Tab');
  };

  const startChatting = (text: string) => {
    pendingInitialDraft = text;
    setWelcomeDismissed(true);
    queueMicrotask(() => {
      if (chatViewHandle && pendingInitialDraft) {
        const draft = pendingInitialDraft;
        pendingInitialDraft = '';
        chatViewHandle.setDraft(draft);
        chatViewHandle.focus();
      }
    });
  };

  // Measure layout & tab overflow on mount and resize.
  onSettled(() => {
    const row = splitRowEl;
    if (!row) return;
    const win = row.ownerDocument.defaultView;
    const measure = () => {
      setContainerWidth(row.clientWidth);
      if (win?.matchMedia) {
        setLeftAtBreakpoint(win.matchMedia('(min-width: 1024px)').matches);
        setRightAtBreakpoint(win.matchMedia('(min-width: 768px)').matches);
      }
    };
    measure();
    updateTabOverflow();
    if (typeof ResizeObserver === 'undefined') return;
    const observer = new ResizeObserver(() => {
      measure();
      updateTabOverflow();
    });
    observer.observe(row);
    if (tabStripEl) observer.observe(tabStripEl);
    if (pinnedOrchestratorEl) observer.observe(pinnedOrchestratorEl);
    if (tabViewportEl) observer.observe(tabViewportEl);
    if (tabTrackEl) observer.observe(tabTrackEl);
    return () => observer.disconnect();
  });

  // Register tab selection and close-tab hotkeys.
  onSettled(() =>
    app.hotkeys.register((action) =>
      untrack(() => {
        if (action.kind === 'select-tab') {
          const t = tabs()[action.index];
          if (!t) return false;
          select(t.id);
          return true;
        }
        if (action.kind === 'close-tab') {
          const id = activeId();
          if (!id || id === ORCHESTRATOR) return false;
          close(id);
          return true;
        }
        return false;
      }),
    ),
  );

  // Scroll the active tab into view when tabs or overflow change.
  let revealedTab: HTMLElement | null = null;
  let hadOverflow = false;
  createEffect(
    () => ({ active: activeId(), overflow: tabsOverflow(), count: tabs().length }),
    ({ active, overflow }) => {
      queueMicrotask(() => {
        const viewport = tabViewportEl;
        if (!viewport) return;
        updateTabOverflow();
        const tab = viewport.ownerDocument.getElementById(`sy-ctab-${active}`);
        if (tab && viewport.contains(tab) && (tab !== revealedTab || overflow !== hadOverflow)) {
          const viewportBounds = viewport.getBoundingClientRect();
          const tabBounds = tab.getBoundingClientRect();
          if (tabBounds.left < viewportBounds.left || tabBounds.width > viewportBounds.width) {
            viewport.scrollLeft += tabBounds.left - viewportBounds.left;
          } else if (tabBounds.right > viewportBounds.right) {
            viewport.scrollLeft += tabBounds.right - viewportBounds.right;
          }
          updateTabOverflow();
        }
        revealedTab = tab;
        hadOverflow = overflow;
      });
    },
  );

  // Opening /work/<sid> opens that session or live terminal as a tab.
  createEffect(
    () => activeItem(),
    (it) => {
      if (!it) return;
      if (it.sessionKind === 'terminal') {
        if (it.live) {
          app.workTabs.addTerminal(it.id);
        } else {
          if (confirmClose()?.id === it.id) setConfirmClose(null);
          if (app.workTabs.ids().includes(it.id)) {
            closeTab(it.id);
          } else {
            select(ORCHESTRATOR);
          }
        }
      } else {
        app.workTabs.add(it.id);
      }
    },
  );

  // Automatically remove any terminal tab whose shell has exited.
  createEffect(
    () => app.work.byId(),
    (byId) => {
      const exited = app.workTabs.tabs().filter((t) => {
        if (t.kind === 'file') return false;
        const it = byId[t.id];
        return !!it && it.sessionKind === 'terminal' && !it.live;
      });
      if (exited.length === 0) return;
      const active = activeId();
      let activeExited = false;
      for (const t of exited) {
        if (t.kind === 'file') continue;
        if (confirmClose()?.id === t.id) setConfirmClose(null);
        if (t.id === active) {
          activeExited = true;
          continue;
        }
        app.workTabs.closeTab(t.id);
      }
      if (activeExited) closeTab(active);
    },
  );

  // Select orchestrator chat when navigated to /work/<orchestrator-chat-sid>.
  createEffect(
    () => orchestratorChat(),
    (c) => {
      if (c && app.orchestrator.activeSessionId() !== c.id) {
        void app.orchestrator.selectSession(c.id);
      }
    },
  );

  // Remember that first run was shown so the welcome persists until the user starts chatting.
  createEffect(
    () => app.ui.firstRun(),
    (first) => {
      if (first) setSawFirstRun(true);
    },
  );

  // Focus the prompt textarea when switching tabs, provided the transcript is pinned to bottom.
  let prevActiveTabId: string | null = null;
  createEffect(
    () => activeId(),
    (id) => {
      const switched = prevActiveTabId !== null && prevActiveTabId !== id;
      prevActiveTabId = id;
      if (!switched || !id) return;
      if (keepTabFocus) {
        keepTabFocus = false;
        return;
      }
      if (renamingTabId() || confirmClose()) return;
      queueMicrotask(() => {
        if (activeId() !== id || renamingTabId() || confirmClose()) return;
        if (document.querySelector('dialog[open], [role="dialog"]')) return;
        if (id === ORCHESTRATOR) {
          chatViewHandle?.focusPromptIfPinned();
        } else {
          sessionTabHandle?.focusPromptIfPinned();
        }
      });
    },
  );

  // Prune tabs whose session is gone or whose terminal has exited once everything has loaded.
  createEffect(
    () => ({
      loaded: app.ui.workLoaded(),
      byId: app.work.byId(),
      chats: app.orchestrator.sessions(),
    }),
    ({ loaded, byId, chats }) => {
      if (!loaded) return;
      if (Object.keys(byId).length === 0) return;
      app.workTabs.prune((id) => {
        const it = byId[id];
        if (it) return !(it.sessionKind === 'terminal' && !it.live);
        return chats.some((c) => c.id === id);
      });
    },
  );

  const capTone = createMemo<'normal' | 'warn' | 'danger'>(() => {
    const b = fleetCap().bottleneck;
    if (b === 'ram' || b === 'cooldown') return 'danger';
    return b !== 'none' ? 'warn' : 'normal';
  });

  const capTooltip = createMemo(() => {
    const cap = fleetCap();
    if (cap.bottleneck !== 'none' && cap.bottleneck_summary) {
      return `Fleet constrained: ${cap.bottleneck_summary}`;
    }
    return `Fleet capacity: ${formatGB(cap.ram_allocatable_free_mb)} / ${formatGB(cap.ram_total_mb)} free`;
  });

  return (
    <div class="flex flex-col h-full min-h-0">
      <div ref={splitRowEl} class="flex flex-1 min-h-0">
        <Show when={app.ui.panelOpen('work', 'left')}>
          <aside
            class="relative hidden lg:flex flex-col shrink-0 bg-[var(--sy-bg-chrome)] border-r border-[var(--sy-hairline)]"
            style={{ width: `${leftWidth()}px` }}
            aria-label="Work Queue"
          >
            <QueueRail
              class="flex-1"
              activeId={activeId() === ORCHESTRATOR ? app.orchestrator.activeSessionId() : activeId()}
              onOpen={(it) => select(it.id)}
            />
          </aside>
        </Show>

        <main class="flex-1 min-w-0 flex flex-col overflow-hidden" aria-label="Conversations">
          <div
            ref={tabStripEl}
            class="flex items-end shrink-0 border-b border-[var(--sy-hairline)]"
            data-testid="work-tabs"
            onKeyDown={onTabKey}
          >
            <div
              ref={pinnedOrchestratorEl}
              class="flex items-end shrink-0 pl-3 pt-2 pr-0.5"
              role="tablist"
              aria-label="Conversations"
              aria-owns={scrollableTabIds()}
            >
              <div
                class="flex items-center"
                data-tab="orchestrator"
                onContextMenu={(ev) => openTabMenu(orchestratorTab(), ev)}
              >
                <Tooltip text={orchestratorTab().tooltip} placement="bottom">
                  <button
                    type="button"
                    role="tab"
                    class="sy-work-tab sy-work-tab-orchestrator"
                    id={`sy-ctab-${orchestratorTab().id}`}
                    aria-selected={activeId() === orchestratorTab().id ? 'true' : 'false'}
                    aria-controls={`sy-cpanel-${orchestratorTab().id}`}
                    tabindex={activeId() === orchestratorTab().id ? 0 : -1}
                    onClick={() => select(orchestratorTab().id)}
                  >
                    <img
                      src="crown.svg"
                      alt=""
                      draggable="false"
                      aria-hidden="true"
                      class="sy-work-tab-crown shrink-0"
                    />
                    <span class="max-w-[320px] truncate">{orchestratorTab().label}</span>
                  </button>
                </Tooltip>
              </div>
            </div>

            <Show when={tabsOverflow()}>
              <button
                type="button"
                class={['sy-icon-btn sy-tab-scroll', { invisible: !canScrollTabsLeft() }]}
                aria-label="Scroll tabs left"
                onClick={() => scrollTabs(-1)}
              >
                <Icon name="chevron-right" size={14} class="rotate-180" />
              </button>
            </Show>

            <div
              ref={tabViewportEl}
              class="sy-tab-viewport flex-1 min-w-0"
              onScroll={updateTabOverflow}
            >
              <div ref={tabTrackEl} class="relative flex items-end w-max gap-0.5 pr-3 pt-2">
                <For each={scrollableTabs()} keyed={(t) => t.id}>
                  {(t) => {
                    const dataTab = () => {
                      const item = t();
                      return item.loginPtyId
                        ? `login-${item.loginPtyId}`
                        : item.file
                          ? `file-${item.id}`
                          : item.sid;
                    };
                    return (
                      <div class="shrink-0" data-flip-id={t().id}>
                        <div
                          class="relative flex items-center"
                          data-tab={dataTab()}
                          onContextMenu={(ev) => openTabMenu(t(), ev)}
                        >
                          <Show
                            when={renamingTabId() === t().id}
                            fallback={
                              <>
                                <Tooltip text={t().tooltip} placement="bottom">
                                  <button
                                    type="button"
                                    role="tab"
                                    class="sy-work-tab sy-work-tab-closable"
                                    id={`sy-ctab-${t().id}`}
                                    aria-selected={activeId() === t().id ? 'true' : 'false'}
                                    aria-controls={`sy-cpanel-${t().id}`}
                                    tabindex={activeId() === t().id ? 0 : -1}
                                    onClick={() => select(t().id)}
                                    onDblClick={() => {
                                      if (t().canRename) startTabRename(t().id);
                                    }}
                                  >
                                    <Icon name={t().icon} size={13} />
                                    <Show
                                      when={t().file}
                                      fallback={
                                        <span class={['max-w-[320px] truncate', { italic: t().untitled }]}>
                                          {t().label}
                                        </span>
                                      }
                                    >
                                      <span class="max-w-[220px] truncate font-mono-ide">
                                        {t().label}
                                      </span>
                                    </Show>
                                    <Show when={t().attention}>
                                      <span
                                        class="h-1.5 w-1.5 rounded-full bg-[var(--sy-amber)]"
                                        aria-hidden="true"
                                      />
                                      <span class="sy-sr-only">(waiting for you)</span>
                                    </Show>
                                  </button>
                                </Tooltip>
                                <button
                                  type="button"
                                  class="sy-icon-btn sy-tab-close absolute right-1 top-1/2 -translate-y-1/2"
                                  tabindex={-1}
                                  aria-label={`Close ${t().label}`}
                                  data-testid={`close-tab-${dataTab()}`}
                                  onClick={() => close(t().id)}
                                >
                                  <Icon name="close" size={11} />
                                </button>
                              </>
                            }
                          >
                            <div
                              class="sy-work-tab sy-work-tab-renaming"
                              data-selected={activeId() === t().id ? 'true' : 'false'}
                            >
                              <Icon name={t().icon} size={13} />
                              <input
                                type="text"
                                class="sy-tab-rename-input"
                                id={`sy-ctab-rename-${t().id}`}
                                data-testid="tab-rename-input"
                                aria-label="Rename tab"
                                style={{ width: `${renameInputWidthCh()}ch` }}
                                value={renameDraft()}
                                onInput={(ev) => setRenameDraft(ev.currentTarget.value)}
                                onKeyDown={onTabRenameKey}
                                onBlur={() => void commitTabRename()}
                                onClick={(ev) => ev.stopPropagation()}
                              />
                            </div>
                          </Show>
                        </div>
                      </div>
                    );
                  }}
                </For>
                <div class="shrink-0">
                  <Tooltip text="New agent chat">
                    <button
                      type="button"
                      class="sy-icon-btn mb-1 ml-1"
                      aria-label="New agent chat"
                      data-testid="work-new"
                      onClick={() => app.ui.newSession('chat')}
                    >
                      <Icon name="plus" size={14} />
                    </button>
                  </Tooltip>
                </div>
              </div>
            </div>

            <Show when={tabsOverflow()}>
              <button
                type="button"
                class={['sy-icon-btn sy-tab-scroll', { invisible: !canScrollTabsRight() }]}
                aria-label="Scroll tabs right"
                onClick={() => scrollTabs(1)}
              >
                <Icon name="chevron-right" size={14} />
              </button>
            </Show>

            <Show when={fleetCap().ram_total_mb > 0 || fleetCap().active_sessions > 0}>
              <Tooltip text={capTooltip()}>
                <a
                  href="/fleet"
                  class="hidden sm:inline-flex items-center gap-1.5 shrink-0 px-2.5 py-1 mr-2 mb-1 rounded-full bg-[var(--sy-surface-2)] border border-[var(--sy-hairline)] fs-11 text-[var(--sy-text-secondary)] no-underline hover:text-[var(--sy-text)]"
                  data-testid="work-fleet-capacity"
                >
                  <span aria-hidden="true" class="inline-flex">
                    <LoadAvatar machine={fleetMachine()} size={14} />
                  </span>
                  <span class="font-mono-ide">
                    {fleetCap().active_sessions} active
                  </span>
                  <Show when={fleetLoadPct() !== null}>
                    <span class="font-mono-ide" style={{ color: fleetLoadColor() }}>
                      {fleetLoadPct()}%<span class="sy-sr-only"> load</span>
                    </span>
                  </Show>
                  <Show when={fleetCap().ram_total_mb > 0}>
                    <CapacityBar
                      class="w-[48px]"
                      compact={true}
                      totalMB={fleetCap().ram_total_mb}
                      usedMB={fleetCap().ram_used_mb}
                      syreMB={fleetCap().ram_syre_mb}
                      reservedMB={fleetCap().ram_reserved_mb}
                      freeMB={fleetCap().ram_allocatable_free_mb}
                      tone={capTone()}
                    />
                  </Show>
                </a>
              </Tooltip>
            </Show>
          </div>

          <div class="flex-1 min-h-0 relative">
            {/* The orchestrator stays mounted (its draft, scroll and stream survive tab switches). */}
            <div
              role="tabpanel"
              id={`sy-cpanel-${ORCHESTRATOR}`}
              aria-labelledby={`sy-ctab-${ORCHESTRATOR}`}
              class={['absolute inset-0', { hidden: activeId() !== ORCHESTRATOR }]}
            >
              <Show
                when={showWelcome()}
                fallback={
                  <ChatView
                    allowRename={false}
                    handleRef={(h) => {
                      chatViewHandle = h;
                      if (pendingInitialDraft) {
                        const draft = pendingInitialDraft;
                        pendingInitialDraft = '';
                        queueMicrotask(() => {
                          h.setDraft(draft);
                          h.focus();
                        });
                      }
                    }}
                  />
                }
              >
                <FirstRun onStart={startChatting} />
              </Show>
            </div>

            <Switch>
              <Match when={activeHandover()}>
                {(h) => (
                  <div
                    role="tabpanel"
                    id={`sy-cpanel-${loginTabId(h().ptyId)}`}
                    aria-labelledby={`sy-ctab-${loginTabId(h().ptyId)}`}
                    class="absolute inset-0 flex flex-col"
                    data-testid="login-handover-tab"
                  >
                    <div class="flex flex-wrap items-center gap-x-3 gap-y-1.5 px-4 py-2 shrink-0 bg-[var(--sy-bg-chrome)] border-b border-[var(--sy-hairline)] fs-12.5">
                      <Icon name="key" size={14} class="text-[var(--sy-amber)] shrink-0" />
                      <span class="font-medium text-[var(--sy-text)]">Sign in · {h().label}</span>
                      <span class="fs-12 text-[var(--sy-text-secondary)] flex-1 min-w-0 truncate">
                        Finish signing in below; this terminal closes once the account is signed
                        in.
                      </span>
                      <button
                        type="button"
                        class="sy-btn sy-btn-sm"
                        data-testid="login-handover-cancel"
                        onClick={() => close(loginTabId(h().ptyId))}
                      >
                        Cancel
                      </button>
                    </div>
                    <div class="flex-1 min-h-0">
                      <Loading
                        fallback={
                          <div
                            class="h-full flex items-center justify-center fs-12 text-[var(--sy-text-muted)]"
                            role="status"
                          >
                            Loading terminal…
                          </div>
                        }
                      >
                        <XtermPane
                          class="block h-full"
                          taskId={h().ptyId}
                          workerId={h().workerId}
                          visible={true}
                          embedded={true}
                        />
                      </Loading>
                    </div>
                  </div>
                )}
              </Match>

              <Match when={loginParam()}>
                <div
                  class="absolute inset-0 flex flex-col items-center justify-center gap-3 fs-13 text-[var(--sy-text-secondary)]"
                  role="status"
                  data-testid="work-login-closed"
                >
                  <span>That sign-in terminal has closed.</span>
                  <button
                    type="button"
                    class="sy-btn sy-btn-soft"
                    onClick={() => select(ORCHESTRATOR)}
                  >
                    Back to the orchestrator
                  </button>
                </div>
              </Match>

              <Match when={activeFile()}>
                {(f) => (
                  <div
                    role="tabpanel"
                    id={`sy-cpanel-${f().key}`}
                    aria-labelledby={`sy-ctab-${f().key}`}
                    class="absolute inset-0 flex"
                  >
                    <Loading
                      fallback={
                        <div class="flex-1 flex items-center justify-center fs-12 text-[var(--sy-text-muted)]">
                          Loading file…
                        </div>
                      }
                    >
                      <FileViewer
                        class="flex-1"
                        req={f().req}
                        docked={true}
                        testId="file-viewer-tab"
                      />
                    </Loading>
                  </div>
                )}
              </Match>

              <Match when={fileParam()}>
                <div
                  class="absolute inset-0 flex flex-col items-center justify-center gap-3 fs-13 text-[var(--sy-text-secondary)]"
                  role="status"
                  data-testid="work-file-closed"
                >
                  <span>That file tab has been closed.</span>
                  <button
                    type="button"
                    class="sy-btn sy-btn-soft"
                    onClick={() => select(ORCHESTRATOR)}
                  >
                    Back to the orchestrator
                  </button>
                </div>
              </Match>

              <Match when={activeItem()?.id} keyed>
                {(tabId) => {
                  const tab = createMemo(() => app.work.byId()[tabId]);
                  return (
                    <Show when={tab()}>
                      {(t) => (
                        <div
                          role="tabpanel"
                          id={`sy-cpanel-${tabId}`}
                          aria-labelledby={`sy-ctab-${tabId}`}
                          class="absolute inset-0"
                        >
                          <Show
                            when={t().sessionKind === 'terminal'}
                            fallback={
                              <SessionTab
                                item={t()}
                                onRequestRename={() => startTabRename(tabId)}
                                handleRef={(h) => {
                                  sessionTabHandle = h;
                                }}
                              />
                            }
                          >
                            <Show when={t().live}>
                              <TerminalTab item={t()} onCloseTab={() => close(tabId)} />
                            </Show>
                          </Show>
                        </div>
                      )}
                    </Show>
                  );
                }}
              </Match>

              <Match when={loadingSid()}>
                {(s) => (
                  <div
                    class="absolute inset-0 flex flex-col items-center justify-center gap-2 fs-13 text-[var(--sy-text-secondary)]"
                    role="status"
                    data-testid="work-loading-sid"
                  >
                    <span>Loading session {displayId(s())}…</span>
                  </div>
                )}
              </Match>

              <Match when={missingSid()}>
                {(s) => (
                  <div
                    class="absolute inset-0 flex flex-col items-center justify-center gap-3 fs-13 text-[var(--sy-text-secondary)]"
                    role="status"
                    data-testid="work-not-found"
                  >
                    <span>No session {displayId(s())} here (it may have been removed).</span>
                    <button
                      type="button"
                      class="sy-btn sy-btn-soft"
                      onClick={() => select(ORCHESTRATOR)}
                    >
                      Back to the orchestrator
                    </button>
                  </div>
                )}
              </Match>
            </Switch>
          </div>
        </main>

        <Show when={app.ui.panelOpen('work', 'right')}>
          <aside
            class="relative hidden md:flex flex-col shrink-0 bg-[var(--sy-bg-chrome)] border-l border-[var(--sy-hairline)]"
            style={{ width: `${rightWidth()}px` }}
            aria-label="Decisions"
          >
            <PaneSash
              side="right"
              label="Decisions"
              width={rightWidth()}
              minWidth={rightBounds().minWidth}
              maxWidth={rightMaxWidth()}
              onResize={(w) => app.ui.setPanelWidth('work', 'right', w, false)}
              onResizeEnd={() => app.ui.persistPanelWidths()}
              onReset={() => app.ui.resetPanelWidth('work', 'right')}
            />
            <DecisionsRail class="flex-1" />
          </aside>
        </Show>
      </div>

      <Show when={confirmClose()}>
        {(c) => (
          <ModalDialog
            open={true}
            onOpenChange={(open) => {
              if (!open) setConfirmClose(null);
            }}
            labelledBy="close-terminal-title"
            describedBy="close-terminal-text"
            panelClass="w-full max-w-sm rounded-[var(--sy-radius-xl)] bg-[var(--sy-surface-2)] p-5 space-y-3"
          >
            <h3 id="close-terminal-title" class="m-0 fs-14 font-semibold text-[var(--sy-text)]">
              Terminate this shell?
            </h3>
            <p
              id="close-terminal-text"
              class="m-0 fs-12.5 text-[var(--sy-text-secondary)]"
              data-testid="close-terminal-command"
            >
              <code class="font-mono-ide text-[var(--sy-text)]">{c().command}</code> is still
              running. Closing the terminal stops it and its shell.
            </p>
            <div class="flex justify-end gap-2">
              <button
                type="button"
                class="sy-btn sy-btn-sm"
                data-testid="close-terminal-cancel"
                onClick={() => setConfirmClose(null)}
              >
                Cancel
              </button>
              <button
                type="button"
                class="sy-btn sy-btn-sm sy-btn-danger"
                data-testid="close-terminal-confirm"
                onClick={() => terminate(c().id)}
              >
                Terminate
              </button>
            </div>
          </ModalDialog>
        )}
      </Show>
    </div>
  );
}

export default WorkView;
