/**
 * Monaco, loaded only when a file viewer first opens (SYR-YKPXR): the editor core and
 * Monarch tokenizers for the languages file-language.ts names, with no language
 * services (read-only needs highlighting, not IntelliSense), so the one worker it needs
 * is the editor worker (diffs, links). Everything here is in its own lazy chunk; the
 * service worker does not prefetch it (ngsw-config.json).
 */
import * as monaco from 'monaco-editor/editor/editor.api';
import 'monaco-editor/languages/definitions/typescript/register';
import 'monaco-editor/languages/definitions/javascript/register';
import 'monaco-editor/languages/definitions/go/register';
import 'monaco-editor/languages/definitions/python/register';
import 'monaco-editor/languages/definitions/rust/register';
import 'monaco-editor/languages/definitions/java/register';
import 'monaco-editor/languages/definitions/kotlin/register';
import 'monaco-editor/languages/definitions/swift/register';
import 'monaco-editor/languages/definitions/cpp/register';
import 'monaco-editor/languages/definitions/objective-c/register';
import 'monaco-editor/languages/definitions/csharp/register';
import 'monaco-editor/languages/definitions/ruby/register';
import 'monaco-editor/languages/definitions/php/register';
import 'monaco-editor/languages/definitions/shell/register';
import 'monaco-editor/languages/definitions/powershell/register';
import 'monaco-editor/languages/definitions/bat/register';
import 'monaco-editor/languages/definitions/sql/register';
import 'monaco-editor/languages/definitions/yaml/register';
import 'monaco-editor/languages/definitions/ini/register';
import 'monaco-editor/languages/definitions/markdown/register';
import 'monaco-editor/languages/definitions/html/register';
import 'monaco-editor/languages/definitions/xml/register';
import 'monaco-editor/languages/definitions/css/register';
import 'monaco-editor/languages/definitions/scss/register';
import 'monaco-editor/languages/definitions/less/register';
import 'monaco-editor/languages/definitions/graphql/register';
import 'monaco-editor/languages/definitions/protobuf/register';
import 'monaco-editor/languages/definitions/hcl/register';
import 'monaco-editor/languages/definitions/lua/register';
import 'monaco-editor/languages/definitions/perl/register';
import 'monaco-editor/languages/definitions/r/register';
import 'monaco-editor/languages/definitions/scala/register';
import 'monaco-editor/languages/definitions/dart/register';
import 'monaco-editor/languages/definitions/elixir/register';
import 'monaco-editor/languages/definitions/clojure/register';
import 'monaco-editor/languages/definitions/dockerfile/register';

export const THEME = 'syre-dark';
export const THEME_LIGHT = 'syre-light';

(self as unknown as { MonacoEnvironment: monaco.Environment }).MonacoEnvironment = {
  getWorker: () =>
    new Worker(new URL('./monaco.worker', import.meta.url), {
      type: 'module',
      name: 'monaco-editor',
    }),
};

// JSON has no Monarch tokenizer in Monaco (its JSON support is a language service with
// its own worker); this small one colours keys, strings, numbers and literals.
monaco.languages.register({
  id: 'json',
  extensions: ['.json', '.jsonc', '.jsonl'],
  aliases: ['JSON'],
});
monaco.languages.setMonarchTokensProvider('json', {
  tokenizer: {
    root: [
      [/"(?:[^"\\]|\\.)*"(?=\s*:)/, 'type'],
      [/"(?:[^"\\]|\\.)*"/, 'string'],
      [/-?\d+(?:\.\d+)?(?:[eE][+-]?\d+)?/, 'number'],
      [/\b(?:true|false|null)\b/, 'keyword'],
      [/\/\/.*$/, 'comment'],
      [/\/\*/, 'comment', '@comment'],
      [/[{}[\],:]/, 'delimiter'],
    ],
    comment: [
      [/[^/*]+/, 'comment'],
      [/\*\//, 'comment', '@pop'],
      [/[/*]/, 'comment'],
    ],
  },
});

// The app's surfaces and text (styles.css :root) so the editor sits in the page.
monaco.editor.defineTheme(THEME, {
  base: 'vs-dark',
  inherit: true,
  rules: [],
  colors: {
    'editor.background': '#111214',
    'editor.foreground': '#d4d4d8',
    'editorGutter.background': '#111214',
    'editorLineNumber.foreground': '#5c5f68',
    'editorLineNumber.activeForeground': '#9a9ca4',
    'editor.lineHighlightBackground': '#ffffff08',
    'editor.lineHighlightBorder': '#00000000',
    'editor.selectionBackground': '#264f78',
    'editor.inactiveSelectionBackground': '#3a3d4180',
    'editorIndentGuide.background1': '#ffffff0d',
    'editorWidget.background': '#1e1f24',
    'editorWidget.border': '#26282e',
    'editorStickyScroll.background': '#16171a',
    'scrollbarSlider.background': '#ffffff1a',
    'scrollbarSlider.hoverBackground': '#ffffff26',
    'scrollbarSlider.activeBackground': '#ffffff33',
    'diffEditor.insertedTextBackground': '#3fb95033',
    'diffEditor.removedTextBackground': '#f8514933',
    'diffEditor.insertedLineBackground': '#3fb9501f',
    'diffEditor.removedLineBackground': '#f851491f',
    'diffEditor.diagonalFill': '#ffffff0d',
    'diffEditor.unchangedRegionBackground': '#16171a',
    focusBorder: '#00000000',
  },
});

monaco.editor.defineTheme(THEME_LIGHT, {
  base: 'vs',
  inherit: true,
  rules: [],
  colors: {
    'editor.background': '#f5f6f8',
    'editor.foreground': '#16171a',
    'editorGutter.background': '#f5f6f8',
    'editorLineNumber.foreground': '#8e929c',
    'editorLineNumber.activeForeground': '#4e5159',
    'editor.lineHighlightBackground': '#00000008',
    'editor.lineHighlightBorder': '#00000000',
    'editor.selectionBackground': '#add6ff80',
    'editor.inactiveSelectionBackground': '#e5ebf1',
    'editorIndentGuide.background1': '#00000010',
    'editorWidget.background': '#ffffff',
    'editorWidget.border': '#d8dbe2',
    'editorStickyScroll.background': '#eceef2',
    'scrollbarSlider.background': '#00000024',
    'scrollbarSlider.hoverBackground': '#00000038',
    'scrollbarSlider.activeBackground': '#0000004d',
    'diffEditor.insertedTextBackground': '#227a3c29',
    'diffEditor.removedTextBackground': '#c4323229',
    'diffEditor.insertedLineBackground': '#227a3c17',
    'diffEditor.removedLineBackground': '#c4323217',
    'diffEditor.diagonalFill': '#00000010',
    'diffEditor.unchangedRegionBackground': '#eceef2',
    focusBorder: '#00000000',
  },
});

export { monaco };
