import { describe, expect, it } from 'vitest';
import {
  buildChatSlashCommands,
  filterSlashCommands,
  formatSlashHelp,
  matchOptionByQuery,
  parseSlashCommand,
  slashQueryFromDraft,
} from './slash-commands';

describe('slash-commands', () => {
  const all = buildChatSlashCommands({
    hasActiveChat: true,
    canNewChat: true,
    canRename: true,
    canSwitchControls: true,
  });

  it('opens menu query only when draft starts with / and has no whitespace', () => {
    expect(slashQueryFromDraft('/')).toBe('');
    expect(slashQueryFromDraft('/cl')).toBe('cl');
    expect(slashQueryFromDraft('/compact ')).toBeNull();
    expect(slashQueryFromDraft('/compact focus')).toBeNull();
    expect(slashQueryFromDraft('hello /clear')).toBeNull();
    expect(slashQueryFromDraft('/clear\nmore')).toBeNull();
    expect(slashQueryFromDraft('')).toBeNull();
  });

  it('filters commands ranking prefix matches on name or alias first', () => {
    expect(filterSlashCommands(all, '').map((c) => c.name)).toContain('clear');
    expect(filterSlashCommands(all, 'cl').map((c) => c.name)).toEqual(['clear']);
    expect(filterSlashCommands(all, 'new').map((c) => c.name)).toEqual(['clear']);
    expect(filterSlashCommands(all, 'com')[0].name).toBe('compact');
    expect(filterSlashCommands(all, 'comp').map((c) => c.name)).toEqual(['compact']);
    expect(filterSlashCommands(all, 'mode').map((c) => c.name)).toEqual(['approval', 'model']);
  });

  it('parses known commands and aliases, and passes unknown commands through', () => {
    expect(parseSlashCommand('/clear', all)).toEqual({ name: 'clear', args: '', raw: '/clear' });
    expect(parseSlashCommand('/new', all)).toEqual({ name: 'clear', args: '', raw: '/new' });
    expect(parseSlashCommand('/reset', all)).toEqual({ name: 'clear', args: '', raw: '/reset' });
    expect(parseSlashCommand('/compact keep API schema', all)).toEqual({
      name: 'compact',
      args: 'keep API schema',
      raw: '/compact keep API schema',
    });
    expect(parseSlashCommand('/RENAME  My cool chat ', all)).toEqual({
      name: 'rename',
      args: 'My cool chat',
      raw: '/RENAME  My cool chat',
    });
    // Unknown commands (e.g. agent-native /plan, /goal, skills) pass through as normal prompts.
    expect(parseSlashCommand('/plan fix the bug', all)).toBeNull();
    expect(parseSlashCommand('/goal ship v2', all)).toBeNull();
    expect(parseSlashCommand('not a command', all)).toBeNull();
  });

  it('omits active-chat-only commands on a blank draft', () => {
    const draftCmds = buildChatSlashCommands({
      hasActiveChat: false,
      canNewChat: true,
      canRename: false,
      canSwitchControls: true,
    });
    const names = draftCmds.map((c) => c.name);
    expect(names).toContain('clear');
    expect(names).toContain('model');
    expect(names).toContain('help');
    expect(names).not.toContain('compact');
    expect(names).not.toContain('stop');
    expect(names).not.toContain('rename');
  });

  it('matches options by id or label (exact > prefix > substring)', () => {
    const items = [
      { id: 'gemini-4-neon', label: 'Gemini 4 Neon' },
      { id: 'claude-opus-4', label: 'Opus 4' },
    ];
    expect(matchOptionByQuery(items, 'opus 4')?.id).toBe('claude-opus-4');
    expect(matchOptionByQuery(items, 'gem')?.id).toBe('gemini-4-neon');
    expect(matchOptionByQuery(items, 'neon')?.id).toBe('gemini-4-neon');
    expect(matchOptionByQuery(items, 'missing')).toBeNull();
    expect(matchOptionByQuery(items, '')).toBeNull();
  });

  it('formats a readable help string', () => {
    const help = formatSlashHelp(all);
    expect(help).toContain('/clear');
    expect(help).toContain('/compact [focus]');
    expect(help).toContain('/help');
  });

  it('allows /rename while a turn is busy', () => {
    const rename = all.find((c) => c.name === 'rename');
    expect(rename?.allowWhileBusy).toBe(true);
  });
});
