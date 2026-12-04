import { Injectable, computed, signal } from '@angular/core';

/**
 * How in-progress agent work (tool calls, thinking chatter, waiting) renders in the chat stream:
 * - 'preview': 1-line status header + fixed-height (~3-line) top-faded rolling preview that collapses
 *   smoothly the moment answer tokens begin streaming.
 * - 'compact': Single-line live status ticker with zero vertical layout shift.
 */
export type ActivityDisplayMode = 'preview' | 'compact';

export const ACTIVITY_DISPLAY_STORAGE_KEY = 'syre.chat.activityDisplay';
export const TRACE_PINNED_STORAGE_KEY = 'syre.chat.tracePinned';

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

@Injectable({ providedIn: 'root' })
export class ChatActivityPreferenceService {
  /** User's chosen activity display density; defaults to 'preview' and persists on this device. */
  readonly mode = signal<ActivityDisplayMode>(readStoredMode());

  /** Whether the desktop Trace Inspector Drawer stays pinned open across turns. */
  readonly tracePinned = signal<boolean>(readStoredPinned());

  readonly isCompact = computed(() => this.mode() === 'compact');
  readonly isPreview = computed(() => this.mode() === 'preview');

  setMode(mode: ActivityDisplayMode): void {
    if (this.mode() === mode) return;
    this.mode.set(mode);
    try {
      localStorage.setItem(ACTIVITY_DISPLAY_STORAGE_KEY, mode);
    } catch {
      // Ignore storage errors.
    }
  }

  toggleMode(): void {
    this.setMode(this.mode() === 'preview' ? 'compact' : 'preview');
  }

  setTracePinned(pinned: boolean): void {
    if (this.tracePinned() === pinned) return;
    this.tracePinned.set(pinned);
    try {
      localStorage.setItem(TRACE_PINNED_STORAGE_KEY, pinned ? 'true' : 'false');
    } catch {
      // Ignore storage errors.
    }
  }

  toggleTracePinned(): void {
    this.setTracePinned(!this.tracePinned());
  }
}
