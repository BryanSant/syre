import { For, Match, Show, Switch, createMemo } from 'solid-js';
import { useApp } from '../../../core/app-context';
import type { AgentLink, AgentLinkKind } from '../../../core/models/agent-chat.models';
import { collectSessionLinks, type TranscriptItem } from '../../../core/state/chat-transcript';
import type { TranscriptSource } from '../../../core/models/file-view.models';
import { Icon } from '../../../shared/Icon';
import { safeHttpUrl } from '../../../shared/safe-url';
import { Tooltip } from '../../../shared/Tooltip';

export interface SessionLinksProps {
  /** Transcript items to extract deduplicated remote and local artifact links from. */
  items: readonly TranscriptItem[];
  /** Session source for opening local artifact files in Syre's built-in FileViewer. */
  source?: TranscriptSource | null;
  class?: string;
}

export type ResolvedLink =
  | { key: string; target: 'url'; url: string; title: string; host: string; kind: AgentLinkKind }
  | { key: string; target: 'file'; path: string; title: string; kind: 'file' };

export function linkHost(rawUrl: string): string {
  try {
    return new URL(rawUrl).hostname.replace(/^www\./, '');
  } catch {
    return '';
  }
}

export function pathBasename(path: string): string {
  const normalized = path.replace(/\\/g, '/').replace(/\/+$/, '');
  const idx = normalized.lastIndexOf('/');
  return idx >= 0 ? normalized.slice(idx + 1) : normalized;
}

export function linkLabel(link: AgentLink): string {
  if (link.title?.trim()) return link.title.trim();
  if (link.path) return pathBasename(link.path);
  if (link.url) {
    const host = linkHost(link.url);
    if (link.kind === 'artifact') return host ? `Artifact (${host})` : 'Artifact';
    return host || link.url;
  }
  return 'Artifact';
}

export function resolveAgentLinks(links: readonly AgentLink[]): ResolvedLink[] {
  const out: ResolvedLink[] = [];
  for (const link of links) {
    if (link.url) {
      const href = safeHttpUrl(link.url);
      if (!href) continue;
      out.push({
        key: link.id || href,
        target: 'url',
        url: href,
        title: linkLabel(link),
        host: linkHost(href),
        kind: link.kind === 'artifact' ? 'artifact' : 'external',
      });
    } else if (link.path?.trim()) {
      const path = link.path.trim();
      out.push({
        key: link.id || path,
        target: 'file',
        path,
        title: linkLabel(link),
        kind: 'file',
      });
    }
  }
  return out;
}

const CHIP_CLASS =
  'inline-flex max-w-[260px] items-center gap-1.5 rounded-[var(--sy-radius-md)] border border-[var(--sy-hairline)] bg-[var(--sy-surface-2)] px-2 py-1 fs-11.5 text-[var(--sy-text)] hover:border-[var(--sy-border-strong)] hover:bg-[var(--sy-raised)] transition-colors sy-focusable no-underline cursor-pointer';

export function AgentLinkChip(props: {
  link: ResolvedLink;
  source?: TranscriptSource | null;
  testId: string;
  class?: string;
}) {
  const app = useApp();
  const isArtifact = () => props.link.kind === 'artifact';
  const iconName = () => {
    switch (props.link.kind) {
      case 'artifact':
        return 'sparkle';
      case 'file':
        return 'file';
      case 'external':
        return 'link';
    }
  };

  return (
    <Switch>
      <Match when={props.link.target === 'url' ? props.link : undefined}>
        {(l) => (
          <Tooltip text={`${l().title} — ${l().url}`}>
            <a
              href={l().url}
              target="_blank"
              rel="noopener noreferrer"
              data-testid={props.testId}
              data-link-kind={l().kind}
              class={[CHIP_CLASS, props.class]}
            >
              <span
                class={[
                  'shrink-0',
                  isArtifact() ? 'text-[var(--sy-violet)]' : 'text-[var(--sy-text-secondary)]',
                ]}
              >
                <Icon name={iconName()} size={13} />
              </span>
              <span class="min-w-0 truncate font-medium">{l().title}</span>
              <Show when={l().host}>
                {(h) => (
                  <span class="shrink-0 font-mono-ide fs-10 text-[var(--sy-text-muted)]">
                    {h()}
                  </span>
                )}
              </Show>
            </a>
          </Tooltip>
        )}
      </Match>
      <Match when={props.link.target === 'file' ? props.link : undefined}>
        {(l) => (
          <Tooltip text={l().path}>
            <button
              type="button"
              data-testid={props.testId}
              data-link-kind="file"
              disabled={!props.source}
              class={[CHIP_CLASS, 'text-left disabled:opacity-60 disabled:cursor-default', props.class]}
              onClick={() => {
                const src = props.source;
                if (!src) return;
                app.fileViewer.open({ source: src, path: l().path, mode: 'file' });
              }}
            >
              <span class="shrink-0 text-[var(--sy-violet)]">
                <Icon name="file" size={13} />
              </span>
              <span class="min-w-0 truncate font-medium">{l().title}</span>
            </button>
          </Tooltip>
        )}
      </Match>
    </Switch>
  );
}

/**
 * Compact strip of remote links and local artifact files (claude.ai artifacts, agy
 * brain artifacts, Claude plans, ACP resource_links) created or updated during the
 * session, shown above the composer alongside BackgroundJobs.
 */
export function SessionLinks(props: SessionLinksProps) {
  const links = createMemo(() => resolveAgentLinks(collectSessionLinks(props.items)));

  return (
    <Show when={links().length > 0}>
      <div
        class={['mb-1.5 flex flex-wrap items-center gap-1.5', props.class]}
        data-testid="session-links"
        aria-label="Session artifacts and links"
      >
        <For each={links()} keyed={(l) => l.key}>
          {(link) => (
            <AgentLinkChip
              link={link()}
              source={props.source}
              testId="session-link-chip"
            />
          )}
        </For>
      </div>
    </Show>
  );
}

export default SessionLinks;
