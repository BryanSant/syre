import { Dialog } from '@kobalte/core/dialog';
import { For, Loading, createMemo } from 'solid-js';
import { highlightCodeLines, type SupportedLang } from './shiki-highlight';

export interface CodeSheetProps {
  open: boolean;
  onOpenChange: (open: boolean) => void;
  title: string;
  code: string;
  lang: SupportedLang;
}

/**
 * Idiomatic Solid 2.0 + Kobalte 2.1 mobile bottom sheet / desktop dialog displaying
 * read-only syntax-highlighted code powered by lazy Shiki (JS engine, zero Monaco).
 */
export default function CodeSheet(props: CodeSheetProps) {
  const tokenLines = createMemo(() => highlightCodeLines(props.code, props.lang, 'dark'));

  return (
    <Dialog open={props.open} onOpenChange={(next) => props.onOpenChange(next)}>
      <Dialog.Portal>
        <Dialog.Overlay class="fixed inset-0 z-40 bg-black/60 backdrop-blur-[2px]" />
        <Dialog.Content
          class="fixed inset-x-0 bottom-0 z-50 flex max-h-[82dvh] flex-col rounded-t-[22px] border-t border-[var(--sy-border)] bg-[var(--sy-surface-1)] shadow-2xl outline-none sm:inset-auto sm:top-1/2 sm:left-1/2 sm:w-[min(720px,92vw)] sm:-translate-x-1/2 sm:-translate-y-1/2 sm:rounded-[var(--sy-radius-lg)] sm:border"
          data-testid="code-sheet"
        >
          <div class="mx-auto mt-2.5 h-1 w-10 rounded-full bg-[var(--sy-raised-strong)] sm:hidden" aria-hidden="true" />
          <header class="flex items-center justify-between gap-3 border-b border-[var(--sy-hairline)] px-4 py-3">
            <Dialog.Title class="m-0 truncate font-mono-ide text-[13px] font-medium text-[var(--sy-text)]">
              {props.title}
            </Dialog.Title>
            <Dialog.CloseButton class="sy-btn sy-btn-sm sy-btn-soft">Close</Dialog.CloseButton>
          </header>
          <div class="min-h-0 flex-1 overflow-auto bg-[var(--sy-surface-well)] p-4 font-mono-ide text-[12px] leading-relaxed">
            <Loading fallback={<div class="text-[var(--sy-text-muted)]">Loading syntax grammar…</div>}>
              <pre class="m-0">
                <code>
                  <For each={tokenLines()}>
                    {(line, lineIdx) => (
                      <div class="flex gap-4">
                        <span class="w-7 shrink-0 select-none text-right text-[var(--sy-text-muted)]">
                          {lineIdx() + 1}
                        </span>
                        <span class="min-w-0 whitespace-pre">
                          <For each={line}>
                            {(tok) => <span style={{ color: tok.color }}>{tok.content}</span>}
                          </For>
                        </span>
                      </div>
                    )}
                  </For>
                </code>
              </pre>
            </Loading>
          </div>
        </Dialog.Content>
      </Dialog.Portal>
    </Dialog>
  );
}
