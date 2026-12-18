import { resolve } from 'node:path';
import { defineConfig } from 'vite';

// `npm run build` writes the client into cmd/dev/web, which the dev server
// embeds, so `go run ./cmd/dev` serves it without Node installed.
// `npm run dev` serves it with hot reload on :5173 and proxies /ws and the
// house dashboard's API to a running `go run ./cmd/dev` on :8080.
const gateway = process.env.CRASH_GATEWAY ?? '127.0.0.1:8080';

export default defineConfig({
  build: {
    outDir: '../cmd/dev/web',
    emptyOutDir: true,
    target: 'es2022',
    chunkSizeWarningLimit: 1500,
    rollupOptions: {
      input: {
        main: resolve(import.meta.dirname, 'index.html'),
        admin: resolve(import.meta.dirname, 'admin.html'),
      },
    },
  },
  server: {
    port: 5173,
    proxy: {
      '/ws': {
        target: `ws://${gateway}`,
        ws: true,
        // The gateway accepts same-origin browsers only: present the
        // proxied socket as coming from the gateway's own origin.
        changeOrigin: true,
        rewriteWsOrigin: true,
      },
      '/admin/api': { target: `http://${gateway}`, changeOrigin: true },
    },
  },
});
