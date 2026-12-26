import { resolve } from "node:path";
import { fileURLToPath } from "node:url";
import { defineConfig } from "vite";
import preact from "@preact/preset-vite";

const root = fileURLToPath(new URL(".", import.meta.url));

export default defineConfig({
  base: "/static/dist/",
  plugins: [preact()],
  build: {
    target: "es2022",
    outDir: "../internal/web/static/dist",
    emptyOutDir: true,
    manifest: true,
    rollupOptions: {
      input: {
        overview: resolve(root, "src/entries/overview.tsx"),
        target: resolve(root, "src/entries/target.tsx"),
        compare: resolve(root, "src/entries/compare.tsx"),
      },
    },
  },
  server: {
    host: "127.0.0.1",
    port: 5173,
    strictPort: true,
    cors: {
      origin: [/^https?:\/\/(localhost|127\.0\.0\.1)(:\d+)?$/],
    },
  },
});
