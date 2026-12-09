import { defineConfig } from 'vite';
import solid from '@solidjs/vite-plugin';
import tailwindcss from '@tailwindcss/vite';
import { VitePWA } from 'vite-plugin-pwa';

export default defineConfig({
  plugins: [
    tailwindcss(),
    // Static SPA mode — NEVER enable start: true (Syre serves static files via Go embed).
    solid(),
    VitePWA({
      strategies: 'injectManifest',
      srcDir: 'src',
      filename: 'sw.ts',
      // Manual registration in main.tsx so desktop WebViews (window.__syreHost) never register a SW.
      injectRegister: false,
      manifest: false, // Served from public/manifest.webmanifest
      injectManifest: {
        // Precache only the lightweight app shell; keep lazy chunks (shiki, xterm, modals) on-demand.
        globPatterns: ['index.html', 'theme-init.js', 'manifest.webmanifest', 'favicon.ico', 'logo.svg', 'crown.svg', 'agents/*.svg', 'assets/index-*.{js,css}'],
      },
      devOptions: {
        enabled: false,
      },
    }),
  ],
  server: {
    port: 4200,
    proxy: {
      '/api': 'http://127.0.0.1:8420',
      '/ws': {
        target: 'ws://127.0.0.1:8420',
        ws: true,
      },
      '/mcp': 'http://127.0.0.1:8420',
    },
  },
  build: {
    target: 'es2022',
    sourcemap: false,
    // Fonts stay files: a browser fetches only the subsets (unicode ranges) a page uses,
    // instead of every small one being inlined into the entry stylesheet.
    assetsInlineLimit: (file) => (/\.(woff2?|ttf)$/.test(file) ? false : undefined),
    rollupOptions: {
      output: {
        // Consistent content-hashed naming under assets/ matching internal/controller/embed.go.
        entryFileNames: 'assets/[name]-[hash].js',
        chunkFileNames: 'assets/[name]-[hash].js',
        assetFileNames: 'assets/[name]-[hash][extname]',
      },
    },
  },
});
