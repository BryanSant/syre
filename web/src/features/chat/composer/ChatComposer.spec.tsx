import { fireEvent, render, screen } from '@solidjs/testing-library';
import { afterEach, describe, expect, it, vi } from 'vitest';
import { AppContext, createAppContainer } from '../../../core/app-context';
import { ChatComposer } from './ChatComposer';
import { emptySelection } from './composer-logic';
import type { SpeechRecognitionLike, SpeechResultEventLike } from './speech-dictation';

describe('ChatComposer dictation', () => {
  afterEach(() => {
    vi.unstubAllGlobals();
    sessionStorage.clear();
  });

  it('saves dictated text as the draft, like typed text (F12)', () => {
    let rec: SpeechRecognitionLike | null = null;
    vi.stubGlobal(
      'SpeechRecognition',
      class implements SpeechRecognitionLike {
        continuous = false;
        interimResults = false;
        lang = '';
        onresult: ((ev: SpeechResultEventLike) => void) | null = null;
        onerror = null;
        onend = null;
        constructor() {
          // eslint-disable-next-line @typescript-eslint/no-this-alias -- the test drives the instance the composer made
          rec = this;
        }
        start() {}
        stop() {}
        abort() {}
      },
    );
    const app = createAppContainer({ hostWindow: null });
    const { unmount } = render(() => (
      <AppContext value={app}>
        <ChatComposer mode="api" sessionId="c-9" selection={emptySelection()} onSelectionChange={() => undefined} />
      </AppContext>
    ));
    fireEvent.click(screen.getByLabelText('Dictate'));
    expect(rec).not.toBeNull();
    const result = Object.assign([{ transcript: 'hello from the mic' }], { isFinal: true });
    rec!.onresult?.({ resultIndex: 0, results: [result] });
    expect(sessionStorage.getItem('syre.draft.c-9')).toBe('hello from the mic');
    unmount();
    app.dispose();
  });
});
