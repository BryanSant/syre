import type { AgentAccount, AgentApprovalMode } from '../../../core/models/agent-chat.models';
import { findModel } from './composer-logic';
import {
  type SlashCommandDef,
  type SlashCommandInvocation,
  formatSlashHelp,
  matchOptionByQuery,
} from './slash-commands';

/** What the control commands need of a composer (ChatComposerHandle has it). */
export interface ControlComposer {
  showNotice: (text: string) => void;
  selectedAccount: () => AgentAccount | null;
  chooseModel: (id: string) => void;
  chooseEffort: (id: string) => void;
  chooseApproval: (mode: AgentApprovalMode) => void;
  /** What to say when the chat has no approval mode to choose (the Orchestrator); else ''. */
  approvalFixed?: () => string;
}

/**
 * Runs /model, /effort, /approval and /help, which every chat composer handles the same
 * way; false for any other command (the view runs those).
 */
export function runControlCommand(
  inv: SlashCommandInvocation,
  comp: ControlComposer | null | undefined,
  currentModel: string,
  commands: readonly SlashCommandDef[],
): boolean {
  switch (inv.name) {
    case 'model': {
      const models = comp?.selectedAccount()?.models ?? [];
      if (!models.length) {
        comp?.showNotice('No models available for the selected account.');
        return true;
      }
      const match = matchOptionByQuery(models, inv.args);
      if (match) {
        comp?.chooseModel(match.id);
        comp?.showNotice(`Model switched to ${match.display_name || match.id}.`);
      } else {
        const list = models.map((m) => m.display_name || m.id).join(', ');
        comp?.showNotice(inv.args ? `No model matching "${inv.args}". Available: ${list}` : `Available models: ${list}`);
      }
      return true;
    }
    case 'effort': {
      const efforts = findModel(comp?.selectedAccount() ?? null, currentModel)?.efforts ?? [];
      if (!efforts.length) {
        comp?.showNotice('This model does not have selectable effort levels.');
        return true;
      }
      const match = matchOptionByQuery(efforts, inv.args);
      if (match) {
        comp?.chooseEffort(match.id);
        comp?.showNotice(`Effort set to ${match.label || match.id}.`);
      } else {
        const list = efforts.map((e) => e.label || e.id).join(', ');
        comp?.showNotice(
          inv.args ? `No effort matching "${inv.args}". Available: ${list}` : `Available effort levels: ${list}`,
        );
      }
      return true;
    }
    case 'approval': {
      const fixed = comp?.approvalFixed?.();
      if (fixed) {
        comp?.showNotice(fixed);
        return true;
      }
      const modes = comp?.selectedAccount()?.approval_modes ?? [];
      if (!modes.length) {
        comp?.showNotice('No approval modes available for the selected account.');
        return true;
      }
      const match = matchOptionByQuery(modes, inv.args);
      if (match) {
        comp?.chooseApproval(match);
        comp?.showNotice(`Approval mode set to ${match.label || match.id}.`);
      } else {
        const list = modes.map((m) => m.label || m.id).join(', ');
        comp?.showNotice(
          inv.args
            ? `No approval mode matching "${inv.args}". Available: ${list}`
            : `Available approval modes: ${list}`,
        );
      }
      return true;
    }
    case 'help':
      comp?.showNotice(formatSlashHelp(commands));
      return true;
    default:
      return false;
  }
}
