import js from '@eslint/js';
import tseslint from 'typescript-eslint';
import solidV2Strict from 'eslint-plugin-solid/configs/v2-strict';

export default tseslint.config(
  {
    ignores: ['dist/**', 'node_modules/**', 'public/**', 'test-results/**'],
  },
  js.configs.recommended,
  ...tseslint.configs.recommended,
  {
    files: ['src/**/*.{ts,tsx}'],
    ...solidV2Strict,
    rules: {
      ...solidV2Strict.rules,
      '@typescript-eslint/no-unused-vars': [
        'error',
        { argsIgnorePattern: '^_', varsIgnorePattern: '^_' },
      ],
    },
  },
  {
    // Playwright reads a fixture's dependencies from its destructured first parameter, so a
    // fixture with none is written `async ({}, use) => …`.
    files: ['e2e/fixtures.ts'],
    rules: {
      'no-empty-pattern': 'off',
    },
  },
  {
    // ANSI escape & NUL validators intentionally match control bytes (\x00, \x1b, \x07, etc.).
    files: [
      'src/core/state/agent-text.ts',
      'src/features/terminal/ansi-line.ts',
      'src/features/chat/transcript/tool-view.ts',
      'src/shared/work-context/branch-template.ts',
    ],
    rules: {
      'no-control-regex': 'off',
    },
  },
);
