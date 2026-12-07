export interface ContextMenuAction {
  type?: 'item';
  id: string;
  label: string;
  icon?: string;
  shortcut?: string;
  danger?: boolean;
  disabled?: boolean;
  action: () => void | Promise<void>;
}

export interface ContextMenuSeparator {
  type: 'separator';
}

export interface ContextMenuHeading {
  type: 'heading';
  label: string;
}

export type ContextMenuEntry = ContextMenuAction | ContextMenuSeparator | ContextMenuHeading;

export type ContextMenuProvider = (event: MouseEvent) => ContextMenuEntry[] | null | undefined;

export interface ContextMenuState {
  x: number;
  y: number;
  label: string;
  items: ContextMenuEntry[];
}

/** Removes leading, trailing, and consecutive separators from a menu item list. */
export function normalizeMenuEntries(entries: readonly ContextMenuEntry[]): ContextMenuEntry[] {
  const out: ContextMenuEntry[] = [];
  for (const entry of entries) {
    if (entry.type === 'separator') {
      if (out.length === 0 || out[out.length - 1].type === 'separator') continue;
    }
    out.push(entry);
  }
  while (out.length > 0 && out[out.length - 1].type === 'separator') {
    out.pop();
  }
  return out;
}
