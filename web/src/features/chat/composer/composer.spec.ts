import {  describe, expect, it } from 'vitest';
import {
  FIXTURE_WORKER_ID,
  claude2Account,
  claudeAccount,
  codexLoggedOut,
  grokAccount,
} from '../../../testing/agent-chat.fixtures';
import { AgentAccount } from '../../../core/models/agent-chat.models';
import {
  ComposerSelection,
  approvalTone,
  defaultApproval,
  effortsFor,
  emptySelection,
  filterModels,
  modelTriggerText,
  normalizeSelection,
  pickDefaultAccount,
  selectModel,
} from './composer-logic';

const SANDBOX_REASON = 'This machine runs syred with --sandbox, which refuses full-access modes.';
/** Claude on a --sandbox worker: full access is disabled with the reason. */
function sandboxedClaude(over: Partial<AgentAccount> = {}): AgentAccount {
  const base = claudeAccount();
  return {
    ...base,
    approval_modes: base.approval_modes!.map((m) => (m.risk >= 4 ? { ...m, disabled: SANDBOX_REASON } : m)),
    ...over,
  };
}

describe('composer logic', () => {
  const claude = claudeAccount();

  it('never auto-selects a disabled approval mode and always defaults to auto', () => {
    const sel = { ...emptySelection(), approvalMode: 'full-access' };
    // A carried-over full-access choice falls back to auto on a sandboxed worker.
    expect(normalizeSelection(sel, sandboxedClaude()).approvalMode).toBe('auto');
    // Even when the account's default (or the first mode) is disabled, Auto wins over Plan/Ask.
    const odd = sandboxedClaude({ default_approval_mode: 'full-access' });
    expect(defaultApproval(odd)).toBe('auto');
    const first = sandboxedClaude();
    first.approval_modes = [...first.approval_modes!].reverse();
    expect(defaultApproval({ ...first, default_approval_mode: '' })).toBe('auto');
  });

  it('supports all four canonical approval modes and defaults unknown values to auto', () => {
    const canonical = claudeAccount();
    expect(normalizeSelection({ ...emptySelection(), approvalMode: 'plan' }, canonical).approvalMode).toBe('plan');
    expect(normalizeSelection({ ...emptySelection(), approvalMode: 'ask' }, canonical).approvalMode).toBe('ask');
    expect(normalizeSelection({ ...emptySelection(), approvalMode: 'auto' }, canonical).approvalMode).toBe('auto');
    expect(normalizeSelection({ ...emptySelection(), approvalMode: 'full-access' }, canonical).approvalMode).toBe('full-access');
    expect(normalizeSelection({ ...emptySelection(), approvalMode: 'unknown-mode' }, canonical).approvalMode).toBe('auto');
    const sandboxed = sandboxedClaude();
    expect(normalizeSelection({ ...emptySelection(), approvalMode: 'full-access' }, sandboxed).approvalMode).toBe('auto');
    expect(normalizeSelection({ ...emptySelection(), approvalMode: 'plan' }, sandboxed).approvalMode).toBe('plan');
    expect(normalizeSelection({ ...emptySelection(), approvalMode: 'ask' }, sandboxed).approvalMode).toBe('ask');
  });

  it('filters models by name, id and description, all terms', () => {
    const models = claude.models!;
    expect(filterModels(models, '').map((m) => m.id)).toEqual(['opus', 'sonnet', 'haiku']);
    expect(filterModels(models, 'son').map((m) => m.id)).toEqual(['sonnet']);
    expect(filterModels(models, 'fastest').map((m) => m.id)).toEqual(['haiku']);
    expect(filterModels(models, 'most complex').map((m) => m.id)).toEqual(['opus']);
    expect(filterModels(models, 'gpt')).toEqual([]);
  });

  it('shows only the selected model efforts (none for haiku)', () => {
    expect(effortsFor(claude.models![0]).map((e) => e.short)).toEqual(['Low', 'Med', 'High', 'XHigh', 'Max']);
    expect(effortsFor(claude.models![1]).map((e) => e.short)).toEqual(['Low', 'Med', 'High', 'XHigh']);
    expect(effortsFor(claude.models![2])).toEqual([]);
  });

  it('switching accounts re-validates model, effort and approval against the new account', () => {
    let sel: ComposerSelection = normalizeSelection({ ...emptySelection(), workerId: FIXTURE_WORKER_ID }, claude);
    expect(sel).toMatchObject({ accountId: 'claude', model: 'sonnet', effort: 'medium', approvalMode: 'auto' });
    sel = selectModel(sel, claude, 'opus');
    sel = { ...sel, effort: 'max', approvalMode: 'full-access' };
    // Grok has neither opus nor efforts, and shares the 4 canonical approval modes.
    const cur = normalizeSelection(sel, grokAccount());
    expect(cur).toMatchObject({ accountId: 'grok', model: 'auto', effort: '', approvalMode: 'full-access' });
    // Claude 2 shares the model list: keep the choices.
    const c2 = normalizeSelection(sel, claude2Account());
    expect(c2).toMatchObject({ accountId: 'claude2', model: 'opus', effort: 'max', approvalMode: 'full-access' });
  });

  it('selecting a model keeps a supported effort and falls back otherwise', () => {
    const sel = { ...normalizeSelection(emptySelection(), claude), model: 'opus', effort: 'max' };
    expect(selectModel(sel, claude, 'sonnet').effort).toBe('medium'); // sonnet has no max
    expect(selectModel({ ...sel, effort: 'high' }, claude, 'sonnet').effort).toBe('high');
    expect(selectModel(sel, claude, 'haiku').effort).toBe('');
  });

  it('picks a healthy default account, honoring preferences', () => {
    const list = [claudeAccount(), claude2Account(), codexLoggedOut(), grokAccount()];
    expect(pickDefaultAccount(list)?.id).toBe('claude');
    expect(pickDefaultAccount(list, { agent: 'grok' })?.id).toBe('grok');
    expect(pickDefaultAccount(list, { accountId: 'claude2' })?.id).toBe('claude2');
    expect(pickDefaultAccount([claude2Account()])?.id).toBe('claude2');
  });

  it('prefers Claude over an alphabetically earlier agent when nothing was chosen', () => {
    // Seen live: a new chat defaulted to Antigravity ("agy" sorts first).
    const agy = { ...grokAccount(), id: 'agy', agent: 'agy', label: 'Antigravity' };
    expect(pickDefaultAccount([agy, grokAccount(), claudeAccount()])?.id).toBe('claude');
  });

  it('formats the trigger and tones full access amber', () => {
    expect(modelTriggerText(claude.models![1], 'medium')).toEqual({ label: 'Sonnet 5.5 Med', tooltip: 'Sonnet 5.5 · Medium' });
    expect(modelTriggerText(claude.models![2], '')).toEqual({ label: 'Haiku 5', tooltip: 'Haiku 5' });
    expect(approvalTone(claude.approval_modes![3])).toBe('amber');
    expect(approvalTone(claude.approval_modes![2])).toBe('default');
  });
});

