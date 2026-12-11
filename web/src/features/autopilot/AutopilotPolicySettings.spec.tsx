import { fireEvent, render, screen, waitFor } from '@solidjs/testing-library';
import { flush } from 'solid-js';
import { afterEach, describe, expect, it, vi } from 'vitest';
import { AppContext, createAppContainer } from '../../core/app-context';
import type { AutopilotPolicyBundle } from '../../core/models/autopilot-policy.models';
import type { QuestionSettings } from '../../core/models/question.models';
import { ApiError } from '../../core/services/api-client.service';
import { claudeAccount, codexLoggedOut, fleetAccount } from '../../testing/agent-chat.fixtures';
import { AutopilotPolicySettings } from './AutopilotPolicySettings';

function bundle(over: Partial<QuestionSettings> = {}): AutopilotPolicyBundle {
  return {
    scope: 'fleet',
    dispatch_unit: 'epic',
    epic_affinity: true,
    recovery_policy: { ladders: {} },
    question_settings: {
      autonomy_level: 'manual',
      answer_source: 'recommendation',
      safety_valve_categories: ['risk', 'policy'],
      category_routes: {},
      auto_answer_hard_to_reverse: false,
      auto_delegate: [],
      delegation_grace_seconds: 600,
      auto_permission_timeout_seconds: 90,
      prose_classifier: 'asking_agent',
      prose_classifier_agent: '',
      ...over,
    },
  };
}

async function mount(initial: AutopilotPolicyBundle) {
  const app = createAppContainer({ hostWindow: null });
  app.agentAccounts.apply([
    fleetAccount(claudeAccount()),
    fleetAccount(claudeAccount({ id: 'claude-2' })),
    fleetAccount(codexLoggedOut()),
    fleetAccount(claudeAccount({ id: 'old-1', agent: 'oldcli', chat_supported: false })),
  ]);
  vi.spyOn(app.api, 'getAutopilotPolicy').mockResolvedValue(initial);
  const put = vi.spyOn(app.api, 'putAutopilotPolicy').mockImplementation((update) =>
    Promise.resolve({ ...initial, question_settings: update.question_settings ?? initial.question_settings }),
  );
  const view = render(() => (
    <AppContext value={app}>
      <AutopilotPolicySettings />
    </AppContext>
  ));
  await waitFor(() => expect(screen.getByTestId('tab-track2')).toBeInTheDocument());
  await fireEvent.click(screen.getByTestId('tab-track2'));
  await waitFor(() => expect(screen.getByTestId('ap-prose-classifier')).toBeInTheDocument());
  return {
    put,
    done: () => {
      view.unmount();
      app.dispose();
    },
  };
}

const agentSelect = () => screen.getByTestId<HTMLSelectElement>('ap-prose-classifier-agent');
const agentChoices = () => [...agentSelect().options].map((o) => o.value);

describe('AutopilotPolicySettings (question reading)', () => {
  afterEach(() => vi.restoreAllMocks());

  it('shows the saved mode and agent, and lists the agents that have a chat account', async () => {
    const t = await mount(bundle({ prose_classifier: 'named_agent', prose_classifier_agent: 'codex' }));

    expect(screen.getByTestId('ap-prose-classifier')).toHaveTextContent('cheapest model at its lowest effort');
    expect(screen.getByTestId('ap-prose-classifier-named_agent')).toBeChecked();
    expect(screen.getByTestId('ap-prose-classifier-asking_agent')).not.toBeChecked();
    expect(agentSelect()).toBeEnabled();
    expect(agentSelect()).toHaveValue('codex');
    // One entry per agent, sorted; an agent whose accounts take no chats is not offered.
    expect(agentChoices()).toEqual(['', 'claude', 'codex']);

    t.done();
  });

  it('the default is the asking agent, with the agent select off', async () => {
    const t = await mount(bundle());

    expect(screen.getByTestId('ap-prose-classifier-asking_agent')).toBeChecked();
    expect(agentSelect()).toBeDisabled();
    expect(agentSelect()).toHaveValue('');

    t.done();
  });

  it('one agent for all is not saved without an agent, then saves the mode with its agent', async () => {
    const t = await mount(bundle());

    await fireEvent.click(screen.getByTestId('ap-prose-classifier-named_agent'));
    flush();
    expect(agentSelect()).toBeEnabled();
    expect(agentSelect()).toHaveAttribute('aria-invalid', 'true');
    await fireEvent.click(screen.getByTestId('policy-save-btn'));
    flush();
    expect(t.put).not.toHaveBeenCalled();
    expect(screen.getByTestId('policy-error')).toHaveTextContent('pick the agent that reads for all');

    await fireEvent.change(agentSelect(), { target: { value: 'codex' } });
    flush();
    expect(agentSelect()).not.toHaveAttribute('aria-invalid');
    await fireEvent.click(screen.getByTestId('policy-save-btn'));
    await waitFor(() => expect(t.put).toHaveBeenCalledTimes(1));
    expect(t.put.mock.calls[0][0].question_settings).toMatchObject({
      prose_classifier: 'named_agent',
      prose_classifier_agent: 'codex',
    });
    expect(screen.queryByTestId('policy-error')).not.toBeInTheDocument();

    t.done();
  });

  it('choosing Off clears the agent, and the hub’s refusal is shown as it says it', async () => {
    const t = await mount(bundle({ prose_classifier: 'named_agent', prose_classifier_agent: 'codex' }));

    await fireEvent.click(screen.getByTestId('ap-prose-classifier-off'));
    await fireEvent.click(screen.getByTestId('policy-save-btn'));
    await waitFor(() => expect(t.put).toHaveBeenCalledTimes(1));
    expect(t.put.mock.calls[0][0].question_settings).toMatchObject({
      prose_classifier: 'off',
      prose_classifier_agent: '',
    });

    const refusal = 'prose_classifier_agent "codex" is not an agent the fleet has a chat account for (have: claude)';
    t.put.mockRejectedValueOnce(new ApiError(refusal, 400));
    await fireEvent.click(screen.getByTestId('ap-prose-classifier-named_agent'));
    await fireEvent.change(agentSelect(), { target: { value: 'codex' } });
    await fireEvent.click(screen.getByTestId('policy-save-btn'));
    await waitFor(() => expect(screen.getByTestId('policy-error')).toHaveTextContent(refusal));

    t.done();
  });
});
