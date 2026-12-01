import { DestroyRef, Injectable, computed, effect, inject, signal } from '@angular/core';

export type ThemePreference = 'system' | 'light' | 'dark';
export type ResolvedTheme = 'light' | 'dark';

export const THEME_STORAGE_KEY = 'syre.theme';
const DARK_THEME_COLOR = '#111214';
const LIGHT_THEME_COLOR = '#f5f6f8';

function readStoredPreference(): ThemePreference {
  try {
    const v = localStorage.getItem(THEME_STORAGE_KEY);
    if (v === 'light' || v === 'dark') return v;
  } catch {
    // Ignore storage errors (private mode, disabled storage).
  }
  return 'system';
}

function queryOsDark(): boolean {
  if (typeof window === 'undefined' || typeof window.matchMedia !== 'function') return true;
  return window.matchMedia('(prefers-color-scheme: dark)').matches;
}

@Injectable({ providedIn: 'root' })
export class ThemeService {
  private readonly destroyRef = inject(DestroyRef);

  /** User's chosen preference; 'system' honors the OS color scheme. */
  readonly preference = signal<ThemePreference>(readStoredPreference());

  /** Whether the OS currently prefers dark mode. */
  readonly osDark = signal<boolean>(queryOsDark());

  /** Active resolved theme applied to the document. */
  readonly resolved = computed<ResolvedTheme>(() => {
    const pref = this.preference();
    if (pref === 'light' || pref === 'dark') return pref;
    return this.osDark() ? 'dark' : 'light';
  });

  readonly isDark = computed(() => this.resolved() === 'dark');

  constructor() {
    if (typeof window !== 'undefined' && typeof window.matchMedia === 'function') {
      const mql = window.matchMedia('(prefers-color-scheme: dark)');
      this.osDark.set(mql.matches);
      const onChange = (e: MediaQueryListEvent) => this.osDark.set(e.matches);
      if (typeof mql.addEventListener === 'function') {
        mql.addEventListener('change', onChange);
        this.destroyRef.onDestroy(() => mql.removeEventListener('change', onChange));
      } else if (typeof mql.addListener === 'function') {
        mql.addListener(onChange);
        this.destroyRef.onDestroy(() => mql.removeListener(onChange));
      }
    }

    this.applyToDocument(this.resolved());
    effect(() => {
      this.applyToDocument(this.resolved());
    });
  }

  setPreference(pref: ThemePreference): void {
    this.preference.set(pref);
    try {
      if (pref === 'system') localStorage.removeItem(THEME_STORAGE_KEY);
      else localStorage.setItem(THEME_STORAGE_KEY, pref);
    } catch {
      // Ignore storage errors.
    }
    this.applyToDocument(this.resolved());
  }

  private applyToDocument(theme: ResolvedTheme): void {
    if (typeof document === 'undefined') return;
    const root = document.documentElement;
    root.dataset['theme'] = theme;
    root.classList.toggle('dark', theme === 'dark');
    root.classList.toggle('light', theme === 'light');
    root.style.colorScheme = theme;
    const meta = document.querySelector<HTMLMetaElement>('meta[name="theme-color"]');
    if (meta) meta.content = theme === 'dark' ? DARK_THEME_COLOR : LIGHT_THEME_COLOR;
  }
}
