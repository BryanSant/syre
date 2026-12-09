import { type Accessor, createSignal, onSettled } from 'solid-js';

/** How long a "Copied" confirmation shows. */
export const COPIED_MS = 1600;

/**
 * Copy to the clipboard with a short "Copied" confirmation: copy(key, text) writes text
 * and marks key copied for ms (a newer copy takes over the mark); copied() is the key
 * marked, or null; write replaces the plain-text clipboard write (copyMarkdown for rich
 * text). Resolves false when the clipboard refused. The timer stops with the component.
 * Call during component setup.
 */
export function createCopied<K = true>(ms = COPIED_MS): {
  copied: Accessor<K | null>;
  copy: (key: K, text: string, write?: (text: string) => Promise<void>) => Promise<boolean>;
} {
  const [copied, setCopied] = createSignal<K | null>(null);
  let timer: ReturnType<typeof setTimeout> | undefined;
  onSettled(() => () => clearTimeout(timer));
  const copy = async (
    key: K,
    text: string,
    write: (text: string) => Promise<void> = (t) => navigator.clipboard.writeText(t),
  ): Promise<boolean> => {
    try {
      await write(text);
    } catch {
      // Clipboard unavailable (an insecure context): the text stays selectable.
      return false;
    }
    setCopied(() => key);
    clearTimeout(timer);
    timer = setTimeout(() => {
      timer = undefined;
      setCopied((cur) => (cur === key ? null : cur));
    }, ms);
    return true;
  };
  return { copied, copy };
}
