import { describe, expect, it } from 'vitest';
import { LANGUAGES, languageFor } from '../../shared/file-viewer/file-language';
import { REGISTERED_SHIKI_LANGS, highlightCodeLines, normalizeShikiLang } from './shiki-highlight';

describe('shiki-highlight curated language registry', () => {
  it('registers a grammar loader for every language returned by languageFor()', () => {
    const registered = new Set(REGISTERED_SHIKI_LANGS);
    for (const lang of LANGUAGES) {
      expect(registered.has(lang), `Missing Shiki loader for ${lang}`).toBe(true);
    }
  });

  it('maps common filenames and aliases accurately', () => {
    expect(languageFor('Main.java')).toBe('java');
    expect(languageFor('App.kt')).toBe('kotlin');
    expect(languageFor('Scene.swift')).toBe('swift');
    expect(languageFor('engine.cpp')).toBe('cpp');
    expect(languageFor('Cargo.toml')).toBe('toml');
    expect(languageFor('config.yaml')).toBe('yaml');
    expect(languageFor('AndroidManifest.xml')).toBe('xml');
    expect(languageFor('Makefile')).toBe('makefile');
    expect(normalizeShikiLang('ts')).toBe('typescript');
    expect(normalizeShikiLang('bash')).toBe('shellscript');
    expect(normalizeShikiLang('unknown-ext')).toBe('plaintext');
  });

  it('tokenizes representative languages cleanly with the JS regex engine (zero WASM)', async () => {
    const samples: Array<[string, string]> = [
      ['java', 'public class Main { int x = 42; }'],
      ['kotlin', 'data class User(val name: String)'],
      ['swift', 'struct Point { let x: Int }'],
      ['cpp', '#include <vector>\nint main() { return 0; }'],
      ['go', 'package main\nfunc main() {}'],
      ['rust', 'fn main() { println!("hi"); }'],
      ['toml', '[package]\nname = "syre"'],
      ['yaml', 'name: syre\nport: 8420'],
      ['xml', '<manifest version="1.0" />'],
      ['json', '{"ok": true}'],
      ['typescript', 'export const x: number = 1;'],
    ];

    for (const [lang, code] of samples) {
      const lines = await highlightCodeLines(code, lang, 'dark');
      expect(lines.length).toBeGreaterThan(0);
      expect(lines.flat().map((t) => t.content).join('')).toContain(code.split('\n')[0]);
    }
  });
});
