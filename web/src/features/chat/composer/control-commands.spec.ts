import { describe, expect, it, vi } from 'vitest';
import { claudeAccount } from '../../../testing/agent-chat.fixtures';
import { type ControlComposer, runControlCommand } from './control-commands';

function composer(): ControlComposer & { notices: string[] } {
  const notices: string[] = [];
  return {
    notices,
    showNotice: (t) => notices.push(t),
    selectedAccount: () => claudeAccount(),
    chooseModel: vi.fn(),
    chooseEffort: vi.fn(),
    chooseApproval: vi.fn(),
  };
}

describe('runControlCommand', () => {
  it('switches the model by query and lists the choices otherwise', () => {
    const c = composer();
    const model = claudeAccount().models![0];
    expect(runControlCommand({ name: 'model', args: model.id, raw: '' }, c, '', [])).toBe(true);
    expect(c.chooseModel).toHaveBeenCalledWith(model.id);
    expect(runControlCommand({ name: 'model', args: 'zzz-none', raw: '' }, c, '', [])).toBe(true);
    expect(c.notices.at(-1)).toMatch(/^No model matching "zzz-none"/);
  });

  it('leaves the view its own commands', () => {
    expect(runControlCommand({ name: 'clear', args: '', raw: '/clear' }, composer(), '', [])).toBe(false);
  });
});
