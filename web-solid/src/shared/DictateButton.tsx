import { Show, createSignal, onSettled } from 'solid-js';
import {
  type SpeechRecognitionLike,
  joinDictation,
  speechErrorMessage,
  speechRecognitionCtor,
  transcriptOf,
} from '../features/chat/composer/speech-dictation';
import { Icon } from './Icon';
import { Tooltip } from './Tooltip';

export interface DictateButtonProps {
  /** Existing text in the target field when dictation starts. */
  base?: string;
  /** Emits the updated field text (base + spoken transcript) as speech arrives. */
  onText: (text: string) => void;
  class?: string;
}

/**
 * Mic button that dictates into a text field using the browser's Web Speech API.
 * Hidden where the browser does not expose `SpeechRecognition` / `webkitSpeechRecognition`.
 */
export function DictateButton(props: DictateButtonProps) {
  const supported = !!speechRecognitionCtor();
  const [dictating, setDictating] = createSignal(false);
  const [error, setError] = createSignal('');
  let rec: SpeechRecognitionLike | null = null;
  let startText = '';

  onSettled(() => () => {
    rec?.abort();
    rec = null;
  });

  const toggle = () => {
    if (rec) {
      rec.stop();
      setDictating(false);
      return;
    }
    const Ctor = speechRecognitionCtor();
    if (!Ctor) return;
    setError('');
    startText = props.base ?? '';
    const nextRec = new Ctor();
    nextRec.continuous = true;
    nextRec.interimResults = true;
    nextRec.lang = typeof navigator !== 'undefined' ? navigator.language || 'en-US' : 'en-US';
    nextRec.onresult = (ev) => {
      if (rec !== nextRec) return;
      const { final, interim } = transcriptOf(ev);
      props.onText(joinDictation(startText, final + interim));
    };
    nextRec.onerror = (ev) => setError(speechErrorMessage(ev.error));
    nextRec.onend = () => {
      if (rec === nextRec) {
        rec = null;
        setDictating(false);
      }
    };
    rec = nextRec;
    setDictating(true);
    try {
      nextRec.start();
    } catch {
      rec = null;
      setDictating(false);
      setError('Dictation could not start.');
    }
  };

  return (
    <Show when={supported}>
      <Tooltip text={dictating() ? 'Stop dictation' : 'Dictate'}>
        <button
          type="button"
          class={['sy-icon-btn', { 'sy-mic-recording': dictating() }, props.class]}
          data-testid="dictate-button"
          aria-pressed={dictating() ? 'true' : 'false'}
          aria-label={dictating() ? 'Stop dictation' : 'Dictate'}
          onClick={toggle}
        >
          <Icon name="mic" size={15} />
        </button>
      </Tooltip>
      <span class="sy-sr-only" role="status" aria-live="polite">
        {dictating() ? 'Listening.' : error()}
      </span>
    </Show>
  );
}

export default DictateButton;
