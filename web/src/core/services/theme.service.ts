import { createEffect, createMemo, createRoot, createSignal, type Accessor, type Setter } from 'solid-js';

export type ThemePreference = 'system' | 'light' | 'dark';
export type ResolvedTheme = 'light' | 'dark';
export type CodeAccent = 'periwinkle' | 'cyan' | 'amber';

export const THEME_STORAGE_KEY = 'syre.theme';
export const CODE_ACCENT_STORAGE_KEY = 'syre.codeAccent';
const DARK_THEME_COLOR = '#111214';
const LIGHT_THEME_COLOR = '#f5f6f8';

function readStoredPreference(): ThemePreference {
  try {
    const v = localStorage.getItem(THEME_STORAGE_KEY);
    if (v === 'system' || v === 'light' || v === 'dark') return v;
  } catch {
    // Ignore storage errors (private mode, disabled storage).
  }
  return 'dark';
}

function readStoredCodeAccent(): CodeAccent {
  try {
    const v = localStorage.getItem(CODE_ACCENT_STORAGE_KEY);
    if (v === 'periwinkle' || v === 'cyan' || v === 'amber') return v;
  } catch {
    // Ignore storage errors.
  }
  return 'periwinkle';
}

function queryOsDark(): boolean {
  if (typeof window === 'undefined' || typeof window.matchMedia !== 'function') return true;
  return window.matchMedia('(prefers-color-scheme: dark)').matches;
}

export class ThemeService {
  /** User's chosen preference; defaults to 'dark', 'system' honors the OS color scheme. */
  readonly preference: Accessor<ThemePreference>;
  private readonly setPreferenceSignal: Setter<ThemePreference>;

  /** Coding accent preset applied to chat markdown inline code, markers, and quotes. */
  readonly codeAccent: Accessor<CodeAccent>;
  private readonly setCodeAccentSignal: Setter<CodeAccent>;

  /** Whether the OS currently prefers dark mode. */
  readonly osDark: Accessor<boolean>;
  private readonly setOsDark: Setter<boolean>;
  private currentOsDark: boolean;

  /** Active resolved theme applied to the document. */
  readonly resolved: Accessor<ResolvedTheme>;

  readonly isDark: Accessor<boolean>;

  private readonly disposeRoot: () => void;

  constructor() {
    const initialPref = readStoredPreference();
    const initialAccent = readStoredCodeAccent();
    const initialOsDark = queryOsDark();
    this.currentOsDark = initialOsDark;

    const [preference, setPreferenceSignal] = createSignal<ThemePreference>(initialPref);
    const [codeAccent, setCodeAccentSignal] = createSignal<CodeAccent>(initialAccent);
    const [osDark, setOsDark] = createSignal<boolean>(initialOsDark);
    this.preference = preference;
    this.setPreferenceSignal = setPreferenceSignal;
    this.codeAccent = codeAccent;
    this.setCodeAccentSignal = setCodeAccentSignal;
    this.osDark = osDark;
    this.setOsDark = setOsDark;

    this.resolved = createMemo<ResolvedTheme>(() => {
      const pref = this.preference();
      if (pref === 'light' || pref === 'dark') return pref;
      return this.osDark() ? 'dark' : 'light';
    });

    this.isDark = createMemo(() => this.resolved() === 'dark');

    const initialTheme: ResolvedTheme =
      initialPref === 'light' || initialPref === 'dark'
        ? initialPref
        : initialOsDark
          ? 'dark'
          : 'light';
    this.applyToDocument(initialTheme);
    this.applyCodeAccent(initialAccent);

    this.disposeRoot = createRoot((dispose) => {
      createEffect(
        () => this.resolved(),
        (theme) => {
          this.applyToDocument(theme);
        },
      );
      createEffect(
        () => this.codeAccent(),
        (accent) => {
          this.applyCodeAccent(accent);
        },
      );
      createEffect(
        () => undefined,
        () => {
          if (typeof window === 'undefined' || typeof window.matchMedia !== 'function') return;
          const mql = window.matchMedia('(prefers-color-scheme: dark)');
          const onChange = (e: MediaQueryListEvent) => {
            this.currentOsDark = e.matches;
            this.setOsDark(e.matches);
          };
          mql.addEventListener('change', onChange);
          return () => mql.removeEventListener('change', onChange);
        },
      );
      return dispose;
    });
  }

  dispose(): void {
    this.disposeRoot();
  }

  setPreference(pref: ThemePreference): void {
    this.setPreferenceSignal(pref);
    try {
      localStorage.setItem(THEME_STORAGE_KEY, pref);
    } catch {
      // Ignore storage errors.
    }
    const next: ResolvedTheme =
      pref === 'light' || pref === 'dark' ? pref : this.currentOsDark ? 'dark' : 'light';
    this.applyToDocument(next);
  }

  setCodeAccent(accent: CodeAccent): void {
    this.setCodeAccentSignal(accent);
    try {
      localStorage.setItem(CODE_ACCENT_STORAGE_KEY, accent);
    } catch {
      // Ignore storage errors.
    }
    this.applyCodeAccent(accent);
  }

  private applyCodeAccent(accent: CodeAccent): void {
    if (typeof document === 'undefined') return;
    document.documentElement.dataset['codeAccent'] = accent;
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
