import { TestBed } from '@angular/core/testing';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { THEME_STORAGE_KEY, ThemeService } from './theme.service';

describe('ThemeService', () => {
  let listeners: Array<(e: MediaQueryListEvent) => void> = [];
  let matchesDark = true;

  function stubMatchMedia(dark: boolean): void {
    matchesDark = dark;
    listeners = [];
    vi.stubGlobal('matchMedia', (query: string) => ({
      matches: query === '(prefers-color-scheme: dark)' ? matchesDark : false,
      media: query,
      addEventListener: (_: string, fn: (e: MediaQueryListEvent) => void) => listeners.push(fn),
      removeEventListener: (_: string, fn: (e: MediaQueryListEvent) => void) => {
        listeners = listeners.filter((l) => l !== fn);
      },
    }));
  }

  beforeEach(() => {
    localStorage.clear();
    document.documentElement.removeAttribute('data-theme');
    document.documentElement.classList.remove('dark', 'light');
    document.documentElement.style.colorScheme = '';
    stubMatchMedia(true);
  });

  afterEach(() => {
    vi.unstubAllGlobals();
    TestBed.resetTestingModule();
    localStorage.clear();
  });

  it('defaults to honoring the OS color scheme (dark)', () => {
    const svc = TestBed.inject(ThemeService);
    expect(svc.preference()).toBe('system');
    expect(svc.resolved()).toBe('dark');
    expect(document.documentElement.dataset['theme']).toBe('dark');
    expect(document.documentElement.classList.contains('dark')).toBe(true);
  });

  it('defaults to honoring the OS color scheme (light)', () => {
    stubMatchMedia(false);
    const svc = TestBed.inject(ThemeService);
    expect(svc.preference()).toBe('system');
    expect(svc.resolved()).toBe('light');
    expect(document.documentElement.dataset['theme']).toBe('light');
    expect(document.documentElement.classList.contains('light')).toBe(true);
    expect(document.documentElement.classList.contains('dark')).toBe(false);
  });

  it('follows live OS color scheme changes when set to system', () => {
    const svc = TestBed.inject(ThemeService);
    expect(svc.resolved()).toBe('dark');

    matchesDark = false;
    listeners.forEach((fn) => fn({ matches: false } as MediaQueryListEvent));
    TestBed.tick();
    expect(svc.resolved()).toBe('light');
    expect(document.documentElement.dataset['theme']).toBe('light');
  });

  it('persists explicit light/dark choices and removes storage key on system', () => {
    const svc = TestBed.inject(ThemeService);

    svc.setPreference('light');
    expect(localStorage.getItem(THEME_STORAGE_KEY)).toBe('light');
    expect(svc.resolved()).toBe('light');
    expect(document.documentElement.dataset['theme']).toBe('light');

    svc.setPreference('dark');
    expect(localStorage.getItem(THEME_STORAGE_KEY)).toBe('dark');
    expect(svc.resolved()).toBe('dark');
    expect(document.documentElement.dataset['theme']).toBe('dark');

    svc.setPreference('system');
    expect(localStorage.getItem(THEME_STORAGE_KEY)).toBeNull();
    expect(svc.resolved()).toBe('dark');
  });

  it('restores saved preference on startup', () => {
    localStorage.setItem(THEME_STORAGE_KEY, 'light');
    const svc = TestBed.inject(ThemeService);
    expect(svc.preference()).toBe('light');
    expect(svc.resolved()).toBe('light');
    expect(document.documentElement.dataset['theme']).toBe('light');
  });
});
