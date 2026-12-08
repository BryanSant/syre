import { createMemo, createSignal, type Accessor, type Setter } from 'solid-js';

/**
 * How in-progress agent work (tool calls, thinking chatter, waiting) renders in the chat stream:
 * - 'preview': 1-line status header + fixed-height (~3-line) top-faded rolling preview that collapses
 *   smoothly the moment answer tokens begin streaming.
 * - 'compact': Single-line live status ticker with zero vertical layout shift.
 */
export type ActivityDisplayMode = 'preview' | 'compact';

export const ACTIVITY_DISPLAY_STORAGE_KEY = 'syre.chat.activityDisplay';
export const TRACE_PINNED_STORAGE_KEY = 'syre.chat.tracePinned';
export const SHOW_TIMESTAMPS_STORAGE_KEY = 'syre.chat.showTimestamps';

function readStoredMode(): ActivityDisplayMode {
  try {
    const v = localStorage.getItem(ACTIVITY_DISPLAY_STORAGE_KEY);
    if (v === 'compact' || v === 'preview') return v;
  } catch {
    // Ignore storage errors (private mode, disabled storage).
  }
  return 'preview';
}

function readStoredPinned(): boolean {
  try {
    return localStorage.getItem(TRACE_PINNED_STORAGE_KEY) === 'true';
  } catch {
    return false;
  }
}

function readStoredShowTimestamps(): boolean {
  try {
    return localStorage.getItem(SHOW_TIMESTAMPS_STORAGE_KEY) === 'true';
  } catch {
    return false;
  }
}

export class ChatActivityPreferenceService {
  /** User's chosen activity display density; defaults to 'preview' and persists on this device. */
  readonly mode: Accessor<ActivityDisplayMode>;
  private readonly setModeSignal: Setter<ActivityDisplayMode>;
  private currentMode: ActivityDisplayMode;

  /** Whether the desktop Trace Inspector Drawer stays pinned open across turns. */
  readonly tracePinned: Accessor<boolean>;
  private readonly setTracePinnedSignal: Setter<boolean>;
  private currentTracePinned: boolean;

  /** Whether local wall-clock timestamps are shown on transcript entries. */
  readonly showTimestamps: Accessor<boolean>;
  private readonly setShowTimestampsSignal: Setter<boolean>;
  private currentShowTimestamps: boolean;

  readonly isCompact: Accessor<boolean>;
  readonly isPreview: Accessor<boolean>;

  constructor() {
    const initialMode = readStoredMode();
    const initialPinned = readStoredPinned();
    const initialTimestamps = readStoredShowTimestamps();
    this.currentMode = initialMode;
    this.currentTracePinned = initialPinned;
    this.currentShowTimestamps = initialTimestamps;

    const [mode, setModeSignal] = createSignal<ActivityDisplayMode>(initialMode);
    const [tracePinned, setTracePinnedSignal] = createSignal<boolean>(initialPinned);
    const [showTimestamps, setShowTimestampsSignal] = createSignal<boolean>(initialTimestamps);
    this.mode = mode;
    this.setModeSignal = setModeSignal;
    this.tracePinned = tracePinned;
    this.setTracePinnedSignal = setTracePinnedSignal;
    this.showTimestamps = showTimestamps;
    this.setShowTimestampsSignal = setShowTimestampsSignal;

    this.isCompact = createMemo(() => this.mode() === 'compact');
    this.isPreview = createMemo(() => this.mode() === 'preview');
  }

  setMode(mode: ActivityDisplayMode): void {
    if (this.currentMode === mode) return;
    this.currentMode = mode;
    this.setModeSignal(mode);
    try {
      localStorage.setItem(ACTIVITY_DISPLAY_STORAGE_KEY, mode);
    } catch {
      // Ignore storage errors.
    }
  }

  toggleMode(): void {
    this.setMode(this.currentMode === 'preview' ? 'compact' : 'preview');
  }

  setTracePinned(pinned: boolean): void {
    if (this.currentTracePinned === pinned) return;
    this.currentTracePinned = pinned;
    this.setTracePinnedSignal(pinned);
    try {
      localStorage.setItem(TRACE_PINNED_STORAGE_KEY, pinned ? 'true' : 'false');
    } catch {
      // Ignore storage errors.
    }
  }

  toggleTracePinned(): void {
    this.setTracePinned(!this.currentTracePinned);
  }

  setShowTimestamps(show: boolean): void {
    if (this.currentShowTimestamps === show) return;
    this.currentShowTimestamps = show;
    this.setShowTimestampsSignal(show);
    try {
      localStorage.setItem(SHOW_TIMESTAMPS_STORAGE_KEY, show ? 'true' : 'false');
    } catch {
      // Ignore storage errors.
    }
  }

  toggleTimestamps(): void {
    this.setShowTimestamps(!this.currentShowTimestamps);
  }
}
