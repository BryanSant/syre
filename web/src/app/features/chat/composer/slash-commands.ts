export interface SlashCommandDef {
  /** Primary command name without leading slash, e.g. 'clear'. */
  name: string;
  /** Alternative names without leading slash, e.g. ['new', 'reset']. */
  aliases?: readonly string[];
  /** Short description shown in the command menu and /help output. */
  description: string;
  /** Optional argument hint shown next to the command name, e.g. '[focus]'. */
  argHint?: string;
  /** Whether the command can execute while a turn is running (e.g. /stop, /help). */
  allowWhileBusy?: boolean;
}

export interface SlashCommandInvocation {
  /** Canonical command name (resolved from any alias). */
  name: string;
  /** Trimmed argument text after the command name, or ''. */
  args: string;
  /** Original trimmed text typed by the user. */
  raw: string;
}

export interface ChatSlashCommandOptions {
  hasActiveChat: boolean;
  canNewChat: boolean;
  canRename: boolean;
  canSwitchControls: boolean;
}

/** Builds the slash commands available in a chat composer for the current context. */
export function buildChatSlashCommands(opts: ChatSlashCommandOptions): SlashCommandDef[] {
  const cmds: SlashCommandDef[] = [];
  if (opts.canNewChat) {
    cmds.push({
      name: 'clear',
      aliases: ['new', 'reset'],
      description: 'Start a fresh chat and clear context',
      allowWhileBusy: true,
    });
  }
  if (opts.hasActiveChat) {
    cmds.push({
      name: 'compact',
      description: 'Compact conversation context to save tokens',
      argHint: '[focus]',
    });
    cmds.push({
      name: 'stop',
      aliases: ['cancel'],
      description: 'Stop the current turn',
      allowWhileBusy: true,
    });
  }
  if (opts.hasActiveChat && opts.canRename) {
    cmds.push({
      name: 'rename',
      description: 'Rename this chat',
      argHint: '[title]',
      allowWhileBusy: true,
    });
  }
  if (opts.canSwitchControls) {
    cmds.push({
      name: 'model',
      description: 'Switch model or list available models',
      argHint: '[name]',
    });
    cmds.push({
      name: 'effort',
      description: 'Set reasoning effort level',
      argHint: '[level]',
    });
    cmds.push({
      name: 'approval',
      aliases: ['mode'],
      description: 'Change approval mode',
      argHint: '[mode]',
    });
  }
  cmds.push({
    name: 'help',
    description: 'Show available slash commands',
    allowWhileBusy: true,
  });
  return cmds;
}

/**
 * Returns the slash-command filter query when the menu should be open, or null otherwise.
 * Opens only when the draft begins with '/' and contains no spaces or newlines yet.
 */
export function slashQueryFromDraft(draft: string): string | null {
  if (!draft.startsWith('/')) return null;
  if (/[\s]/.test(draft)) return null;
  return draft.slice(1);
}

/** Filters commands for the autocomplete popup, ranking exact then prefix name/alias matches first. */
export function filterSlashCommands(commands: readonly SlashCommandDef[], query: string): SlashCommandDef[] {
  const q = query.trim().toLowerCase();
  if (!q) return [...commands];
  const exact: SlashCommandDef[] = [];
  const prefix: SlashCommandDef[] = [];
  const other: SlashCommandDef[] = [];
  for (const c of commands) {
    const names = [c.name, ...(c.aliases ?? [])].map((n) => n.toLowerCase());
    if (names.some((n) => n === q)) {
      exact.push(c);
    } else if (names.some((n) => n.startsWith(q))) {
      prefix.push(c);
    } else if (names.some((n) => n.includes(q)) || c.description.toLowerCase().includes(q)) {
      other.push(c);
    }
  }
  return [...exact, ...prefix, ...other];
}

/**
 * Parses a submitted message against the known slash commands.
 * Unrecognized /commands return null so agent-native commands (e.g. /plan, /goal, skills)
 * pass straight through to the agent.
 */
export function parseSlashCommand(text: string, commands: readonly SlashCommandDef[]): SlashCommandInvocation | null {
  const trimmed = text.trim();
  if (!trimmed.startsWith('/')) return null;
  const match = /^\/([^\s]+)(?:\s+([\s\S]*))?$/.exec(trimmed);
  if (!match) return null;
  const token = match[1].toLowerCase();
  const cmd = commands.find((c) => c.name === token || c.aliases?.includes(token));
  if (!cmd) return null;
  return {
    name: cmd.name,
    args: (match[2] ?? '').trim(),
    raw: trimmed,
  };
}

/** Case-insensitive lookup by id, label, or display_name: exact match first, then prefix, then substring. */
export function matchOptionByQuery<T extends { id: string; label?: string; display_name?: string }>(
  items: readonly T[],
  query: string,
): T | null {
  const q = query.trim().toLowerCase();
  if (!q) return null;
  const textOf = (it: T) => (it.label ?? it.display_name ?? '').toLowerCase();
  const exact = items.find((it) => it.id.toLowerCase() === q || textOf(it) === q);
  if (exact) return exact;
  const prefix = items.find((it) => it.id.toLowerCase().startsWith(q) || textOf(it).startsWith(q));
  if (prefix) return prefix;
  return items.find((it) => it.id.toLowerCase().includes(q) || textOf(it).includes(q)) ?? null;
}

/** Formats a concise one-line summary of commands for /help. */
export function formatSlashHelp(commands: readonly SlashCommandDef[]): string {
  return commands
    .map((c) => `/${c.name}${c.argHint ? ' ' + c.argHint : ''} — ${c.description}`)
    .join(' · ');
}
