import { TestBed } from '@angular/core/testing';
import { afterEach, beforeEach, describe, expect, it } from 'vitest';
import {
  ACTIVITY_DISPLAY_STORAGE_KEY,
  ChatActivityPreferenceService,
  TRACE_PINNED_STORAGE_KEY,
} from './chat-activity-preference.service';

describe('ChatActivityPreferenceService', () => {
  beforeEach(() => {
    localStorage.removeItem(ACTIVITY_DISPLAY_STORAGE_KEY);
    localStorage.removeItem(TRACE_PINNED_STORAGE_KEY);
    TestBed.resetTestingModule();
  });

  afterEach(() => {
    localStorage.removeItem(ACTIVITY_DISPLAY_STORAGE_KEY);
    localStorage.removeItem(TRACE_PINNED_STORAGE_KEY);
  });

  it('defaults to preview mode and unpinned trace drawer', () => {
    const svc = TestBed.inject(ChatActivityPreferenceService);
    expect(svc.mode()).toBe('preview');
    expect(svc.isPreview()).toBe(true);
    expect(svc.isCompact()).toBe(false);
    expect(svc.tracePinned()).toBe(false);
  });

  it('loads stored mode and pinned state from localStorage', () => {
    localStorage.setItem(ACTIVITY_DISPLAY_STORAGE_KEY, 'compact');
    localStorage.setItem(TRACE_PINNED_STORAGE_KEY, 'true');
    const svc = TestBed.inject(ChatActivityPreferenceService);
    expect(svc.mode()).toBe('compact');
    expect(svc.isCompact()).toBe(true);
    expect(svc.tracePinned()).toBe(true);
  });

  it('falls back to preview on invalid stored mode', () => {
    localStorage.setItem(ACTIVITY_DISPLAY_STORAGE_KEY, 'garbage');
    const svc = TestBed.inject(ChatActivityPreferenceService);
    expect(svc.mode()).toBe('preview');
  });

  it('persists mode and tracePinned updates and toggles', () => {
    const svc = TestBed.inject(ChatActivityPreferenceService);
    svc.setMode('compact');
    expect(svc.mode()).toBe('compact');
    expect(localStorage.getItem(ACTIVITY_DISPLAY_STORAGE_KEY)).toBe('compact');

    svc.toggleMode();
    expect(svc.mode()).toBe('preview');
    expect(localStorage.getItem(ACTIVITY_DISPLAY_STORAGE_KEY)).toBe('preview');

    svc.toggleTracePinned();
    expect(svc.tracePinned()).toBe(true);
    expect(localStorage.getItem(TRACE_PINNED_STORAGE_KEY)).toBe('true');

    svc.setTracePinned(false);
    expect(svc.tracePinned()).toBe(false);
    expect(localStorage.getItem(TRACE_PINNED_STORAGE_KEY)).toBe('false');
  });
});
