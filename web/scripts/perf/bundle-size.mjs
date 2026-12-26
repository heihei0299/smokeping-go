// Reports entry closures from the committed Vite manifest using the
// precompressed sidecars (gzip -9 and brotli -11) as wire sizes.
import { existsSync, readFileSync, statSync } from "node:fs";
import { fileURLToPath } from "node:url";
import { join } from "node:path";
import { brotliCompressSync, constants, gzipSync } from "node:zlib";

const distDir = fileURLToPath(new URL("../../../internal/web/static/dist/", import.meta.url));
const manifest = JSON.parse(readFileSync(join(distDir, ".vite/manifest.json"), "utf8"));

function sizeOf(rel) {
  const file = join(distDir, rel);
  const raw = statSync(file).size;
  const gzPath = `${file}.gz`;
  const brPath = `${file}.br`;
  const data = existsSync(gzPath) && existsSync(brPath) ? null : readFileSync(file);
  const gzip = existsSync(gzPath) ? statSync(gzPath).size : gzipSync(data, { level: 9 }).length;
  const brotli = existsSync(brPath)
    ? statSync(brPath).size
    : brotliCompressSync(data, { params: { [constants.BROTLI_PARAM_QUALITY]: 11 } }).length;
  return { raw, gzip, brotli };
}

function closure(key, seen = new Set()) {
  if (seen.has(key)) return seen;
  seen.add(key);
  for (const imp of manifest[key]?.imports || []) closure(imp, seen);
  return seen;
}

const entries = Object.entries(manifest).filter(([, chunk]) => chunk.isEntry);
const shared = new Set();
const rows = [];
for (const [key, chunk] of entries) {
  const keys = closure(key);
  const jsFiles = new Set();
  const cssFiles = new Set();
  for (const k of keys) {
    const c = manifest[k];
    if (c?.file?.endsWith(".js")) jsFiles.add(c.file);
    for (const css of c?.css || []) cssFiles.add(css);
  }
  const sum = (files) =>
    [...files].reduce(
      (acc, rel) => {
        const s = sizeOf(rel);
        acc.raw += s.raw;
        acc.gzip += s.gzip;
        acc.brotli += s.brotli;
        return acc;
      },
      { raw: 0, gzip: 0, brotli: 0 },
    );
  const js = sum(jsFiles);
  const css = sum(cssFiles);
  for (const k of keys) if (k !== key) shared.add(k);
  rows.push({
    entry: key,
    js_raw: js.raw,
    js_gzip: js.gzip,
    js_brotli: js.brotli,
    css_raw: css.raw,
    css_gzip: css.gzip,
    css_brotli: css.brotli,
  });
}
const asyncChunks = Object.entries(manifest)
  .filter(([, chunk]) => chunk.isDynamicEntry)
  .map(([key, chunk]) => {
    const js = chunk.file ? sizeOf(chunk.file) : { raw: 0, gzip: 0, brotli: 0 };
    let css = { raw: 0, gzip: 0, brotli: 0 };
    for (const rel of chunk.css || []) {
      const s = sizeOf(rel);
      css = {
        raw: css.raw + s.raw,
        gzip: css.gzip + s.gzip,
        brotli: css.brotli + s.brotli,
      };
    }
    return {
      chunk: key,
      file: chunk.file,
      js_raw: js.raw,
      js_gzip: js.gzip,
      js_brotli: js.brotli,
      css_raw: css.raw,
      css_gzip: css.gzip,
      css_brotli: css.brotli,
    };
  });
console.log(
  JSON.stringify({ entries: rows, shared_chunks: [...shared], async_chunks: asyncChunks }, null, 2),
);
