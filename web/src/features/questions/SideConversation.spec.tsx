import { fireEvent, render, screen } from '@solidjs/testing-library';
import { createSignal, flush } from 'solid-js';
import { describe, expect, it } from 'vitest';
import { AppContext, createAppContainer } from '../../core/app-context';
import type { QuestionView } from '../../core/models/question.models';
import { SideConversation } from './SideConversation';

function question(id: string): QuestionView {
  const now = new Date().toISOString();
  return {
    id,
    sid: `qn${id}`,
    chat_id: 'c1',
    kind: 'question',
    source: 'ask_user',
    prompt: `Question ${id}?`,
    allow_text: true,
    status: 'open',
    blocked_since: now,
    ask_count: 1,
    created_at: now,
    updated_at: now,
    messages: [],
  };
}

describe('SideConversation', () => {
  it('drops the follow-up being typed when the dialog moves to the next question', () => {
    const app = createAppContainer({ hostWindow: null });
    const [q, setQ] = createSignal(question('a'));
    const { unmount } = render(() => (
      <AppContext value={app}>
        <SideConversation question={q()} />
      </AppContext>
    ));
    const input = () => screen.getByTestId('thread-input') as HTMLTextAreaElement;
    fireEvent.input(input(), { target: { value: 'why this one?' } });
    flush();
    expect(input().value).toBe('why this one?');

    setQ(question('b'));
    flush();
    expect(input().value).toBe('');
    expect(screen.getByTestId('thread-send')).toBeDisabled();

    unmount();
    app.dispose();
  });
});
