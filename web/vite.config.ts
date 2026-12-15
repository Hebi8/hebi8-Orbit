import { defineConfig } from 'vite';
import react from '@vitejs/plugin-react';
import tailwindcss from '@tailwindcss/vite';

export default defineConfig({
  plugins: [react(), tailwindcss()],
  server: {
    port: 5173,
    proxy: {
      '/api': 'http://127.0.0.1:4310',
      '/ws': {
        target: 'ws://127.0.0.1:4310',
        ws: true,
      },
    },
  },
  build: {
    outDir: 'dist',
    emptyOutDir: true,
    sourcemap: false,
    rollupOptions: {
      output: {
        manualChunks(id) {
          if (!id.includes('node_modules')) return undefined;
          // Keep static review dependencies in the same retryable chunk. WebKit caches
          // failures per module URL. Grammars and themes remain separate dynamic imports.
          if (/shiki|react-diff-view|diff-match-patch|gitdiff-parser/.test(id)) return undefined;
          return 'vendor';
        },
      },
    },
  },
});
