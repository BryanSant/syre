import { defineConfig } from 'vitest/config';
import solid from '@solidjs/vite-plugin';
import tailwindcss from '@tailwindcss/vite';

const mockPwaRegister = {
  name: 'mock-pwa-register',
  resolveId(id: string) {
    if (id === 'virtual:pwa-register') return '\0virtual:pwa-register';
    return undefined;
  },
  load(id: string) {
    if (id === '\0virtual:pwa-register') {
      return 'export function registerSW() { return async () => {}; }';
    }
    return undefined;
  },
};

export default defineConfig({
  plugins: [tailwindcss(), solid(), mockPwaRegister],
  test: {
    environment: 'jsdom',
    globals: true,
    setupFiles: ['./src/testing/setup.ts'],
    include: ['src/**/*.spec.{ts,tsx}'],
    isolate: true,
    // motion.spec reads styles.css as text (?raw) to check its tokens against motion.ts.
    css: { include: [/styles\.css\?raw$/] },
  },
});
