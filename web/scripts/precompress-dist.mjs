import { constants, brotliCompressSync, gzipSync } from "node:zlib";
import { readdirSync, readFileSync, writeFileSync } from "node:fs";
import { fileURLToPath } from "node:url";
import { join } from "node:path";

const assetsDir = fileURLToPath(
  new URL("../../internal/web/static/dist/assets/", import.meta.url),
);
let count = 0;
for (const name of readdirSync(assetsDir).sort()) {
  if (!/\.(?:js|css)$/.test(name)) continue;
  const input = readFileSync(join(assetsDir, name));
  writeFileSync(join(assetsDir, `${name}.gz`), gzipSync(input, { level: 9 }));
  writeFileSync(
    join(assetsDir, `${name}.br`),
    brotliCompressSync(input, {
      params: { [constants.BROTLI_PARAM_QUALITY]: 11 },
    }),
  );
  count += 1;
}
console.log(`precompressed ${count} dist asset(s) (gzip -9 + brotli -11)`);
