import js from '@eslint/js';
import tseslint from 'typescript-eslint';
import solidV2Strict from 'eslint-plugin-solid/configs/v2-strict';

export default tseslint.config(
  {
    ignores: ['dist/**', 'node_modules/**', 'public/**'],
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
    // Pure logic/model files copied from Angular may have legacy helper patterns; keep strict Solid rules on TSX & stores.
    files: ['src/core/models/**/*.ts', 'src/core/logic/**/*.ts', 'src/core/routing/**/*.ts', 'src/shared/**/*.ts'],
    rules: {
      '@typescript-eslint/no-explicit-any': 'off',
    },
  },
  {
    // agent-text.ts intentionally strips ANSI escape codes (\x1b, \x07, etc.).
    files: ['src/core/logic/agent-text.ts'],
    rules: {
      'no-control-regex': 'off',
    },
  },
);
