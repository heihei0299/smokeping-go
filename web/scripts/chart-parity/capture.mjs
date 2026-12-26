// Capture every line chart from the pre-rewrite implementation ("original")
// and from the current working tree, then compare the rendered pixels.
//
// Usage (from web/):
//   PLAYWRIGHT_CHROMIUM_EXECUTABLE=/usr/bin/chromium npm run capture:charts
//
// Requirements: git, Go, Node, Playwright Chromium, and optionally ImageMagick
// (`magick compare -metric AE`) for pixel-diff counts. Both implementations
// are started as real Go binaries against temporary SQLite stores and seeded
// through POST /api/v1/agent/sync; no production seed endpoint is added.

import { execFileSync, spawn, spawnSync } from "node:child_process";
import { createHash } from "node:crypto";
import {
  existsSync,
  mkdirSync,
  mkdtempSync,
  rmSync,
  writeFileSync,
} from "node:fs";
import { createServer } from "node:net";
import { tmpdir } from "node:os";
import { dirname, join, relative, resolve } from "node:path";
import { fileURLToPath } from "node:url";
import { setTimeout as sleep } from "node:timers/promises";
import { chromium } from "@playwright/test";
import {
  ORIGINAL_REF,
  VARIANTS,
  buildScenarios,
  variantScenarios,
} from "./scenarios.mjs";

const here = dirname(fileURLToPath(import.meta.url));
const repoRoot = resolve(here, "../../..");
const outDir = resolve(repoRoot, "web/testdata/chart-parity");
const agentToken = "chart-parity-agent-token-20261226";
const binDir = mkdtempSync(join(tmpdir(), "smokeping-chart-parity-"));

function parityT0Ms() {
  const raw = (process.env.PARITY_T0 || "").trim();
  if (!raw) return Math.floor(Date.now() / 60_000) * 60_000;
  let ms;
  if (/^\d+$/.test(raw)) {
    const value = Number(raw);
    if (!Number.isSafeInteger(value)) throw new Error(`invalid PARITY_T0: ${raw}`);
    ms = value > 1e12 ? value : value * 1000;
  } else {
    ms = Date.parse(raw);
  }
  if (!Number.isFinite(ms)) throw new Error(`invalid PARITY_T0: ${raw}`);
  return Math.floor(ms / 60_000) * 60_000;
}

const t0Ms = parityT0Ms();
const t0Sec = Math.floor(t0Ms / 1000);
const versions = ["original", "current"];
const SHOWCASE = [
  ["default", "overview-3h", 0],
  ["default", "overview-3h", 1],
  ["default", "target-alpha-stack", 0],
  ["default", "target-alpha-stack", 1],
  ["default", "target-alpha-quick-3h", 0],
  ["default", "target-alpha-quick-24h", 0],
  ["default", "target-alpha-quick-30d", 0],
  ["default", "target-alpha-navigator", 0],
  ["default", "target-beta-tcp-quick-24h", 0],
  ["default", "compare-24h", 0],
  ["logarithmic", "target-alpha-stack", 0],
  ["loss-background", "target-alpha-stack", 0],
  ["uptime-background", "target-alpha-stack", 0],
  ["nodata-unison", "target-gappy-stack", 0],
];

function run(cmd, args, opts = {}) {
  return execFileSync(cmd, args, { stdio: "inherit", ...opts });
}

function buildBinaries() {
  const originalWorktree = join(binDir, "original-src");
  const originalBin = join(binDir, "smokeping-original");
  const currentBin = join(binDir, "smokeping-current");
  let added = false;
  try {
    console.log(`[parity] building original ${ORIGINAL_REF}`);
    run("git", ["worktree", "add", "--detach", originalWorktree, ORIGINAL_REF], {
      cwd: repoRoot,
    });
    added = true;
    run("go", ["build", "-o", originalBin, "./cmd/smokeping"], {
      cwd: originalWorktree,
      env: { ...process.env, CGO_ENABLED: "0" },
    });
    console.log("[parity] building current working tree");
    run("go", ["build", "-o", currentBin, "./cmd/smokeping"], {
      cwd: repoRoot,
      env: { ...process.env, CGO_ENABLED: "0" },
    });
    return { original: originalBin, current: currentBin };
  } finally {
    if (added) {
      try {
        run("git", ["worktree", "remove", "--force", originalWorktree], {
          cwd: repoRoot,
        });
      } catch (err) {
        console.error("[parity] failed to remove git worktree", err);
      }
    }
  }
}

function freePort() {
  return new Promise((resolvePort, reject) => {
    const srv = createServer();
    srv.on("error", reject);
    srv.listen(0, "127.0.0.1", () => {
      const port = srv.address().port;
      srv.close(() => resolvePort(port));
    });
  });
}

function bool(v) {
  return v ? "true" : "false";
}

function lossColorsYAML(rows) {
  if (!rows || !rows.length) return "";
  return (
    "    loss_colors:\n" +
    rows
      .map(
        (r) =>
          `      - {threshold: ${r.threshold}, color: "${r.color}", label: "${r.label}"}`,
      )
      .join("\n") +
    "\n"
  );
}

function configYAML(variant, port, dataDir) {
  const d = variant.detail || {};
  const lines = [];
  if (d.unison_tolerance !== undefined) lines.push(`    unison_tolerance: ${d.unison_tolerance}`);
  if (d.logarithmic !== undefined) lines.push(`    logarithmic: ${bool(d.logarithmic)}`);
  if (d.loss_background !== undefined) lines.push(`    loss_background: ${bool(d.loss_background)}`);
  if (d.uptime_background !== undefined) lines.push(`    uptime_background: ${bool(d.uptime_background)}`);
  if (d.max_rtt !== undefined) lines.push(`    max_rtt: ${d.max_rtt}`);
  if (d.nodata_color !== undefined) lines.push(`    nodata_color: "${d.nodata_color}"`);
  const lossColors = lossColorsYAML(d.loss_colors);

  return `server:
  listen: "127.0.0.1:${port}"
  data_dir: "${dataDir}"
  workers: 16
  freshness: 30m
storage:
  raw: 48h
  rollup_5m: 720h
  rollup_1h: 17520h
presentation:
  overview:
    width: 600
    height: 50
    range: 10h
  detail:
    width: 600
    height: 200
${lines.join("\n")}${lines.length ? "\n" : ""}${lossColors}    ranges:
      - {description: "Last 3 Hours", range: "3h"}
      - {description: "Last 30 Hours", range: "30h"}
      - {description: "Last 10 Days", range: "10d"}
      - {description: "Last 360 Days", range: "360d"}
  multihost:
    colors: ["004586", "ff420e", "ffde20", "579d1c", "7e0021", "83caff", "314004", "aecf00", "4b1f6f", "ff950e", "c5000b", "0084d1"]
probes:
  icmp:
    type: ping
    family: ipv4
    samples: 5
    spacing: 100ms
    timeout: 1s
    interval: 60s
  tcp:
    type: tcping
    port: 443
    samples: 3
    spacing: 100ms
    timeout: 1s
    interval: 60s
agents:
  edge1:
    token: "${agentToken}"
targets:
  - {id: alpha, title: Alpha, group: Lab, host: 192.0.2.1, agent: edge1, probes: [icmp]}
  - {id: beta, title: Beta, group: Lab, host: 192.0.2.2, agent: edge1, probes: [icmp, tcp]}
  - {id: empty, title: Empty Data, group: Empty, host: 192.0.2.3, agent: edge1, probes: [icmp]}
  - {id: lossy, title: All Loss, group: Lab, host: 192.0.2.4, agent: edge1, probes: [icmp]}
  - {id: gappy, title: Gappy, group: Lab, host: 192.0.2.5, agent: edge1, probes: [icmp]}
`;
}

async function startServer(version, binary, variant) {
  const port = await freePort();
  const dir = mkdtempSync(join(binDir, `${variant.id}-${version}-`));
  const dataDir = join(dir, "data");
  const cfgPath = join(dir, "config.yaml");
  writeFileSync(cfgPath, configYAML(variant, port, dataDir), { mode: 0o600 });
  const base = `http://127.0.0.1:${port}`;
  let logs = "";
  const child = spawn(binary, ["serve", "--config", cfgPath, "--log-level", "warn"], {
    cwd: dir,
    stdio: ["ignore", "pipe", "pipe"],
  });
  child.stdout.on("data", (chunk) => (logs += chunk));
  child.stderr.on("data", (chunk) => (logs += chunk));

  const cleanup = async () => {
    if (child.exitCode === null) {
      child.kill("SIGTERM");
      const deadline = Date.now() + 5000;
      while (child.exitCode === null && Date.now() < deadline) await sleep(50);
      if (child.exitCode === null) child.kill("SIGKILL");
    }
    rmSync(dir, { recursive: true, force: true });
  };

  const deadline = Date.now() + 30_000;
  while (Date.now() < deadline) {
    try {
      const res = await fetch(`${base}/readyz`);
      if (res.ok) return { base, cleanup, logs: () => logs };
    } catch {
      // still starting
    }
    if (child.exitCode !== null) {
      throw new Error(`[parity] ${version}/${variant.id} exited early: ${logs}`);
    }
    await sleep(150);
  }
  await cleanup();
  throw new Error(`[parity] timed out waiting for ${version}/${variant.id}: ${logs}`);
}

async function sync(base, results) {
  const res = await fetch(`${base}/api/v1/agent/sync`, {
    method: "POST",
    headers: {
      "Content-Type": "application/json",
      Authorization: `Bearer ${agentToken}`,
    },
    body: JSON.stringify({ protocol: 1, agent_id: "edge1", results }),
  });
  if (res.status === 429) {
    const raw = res.headers.get("retry-after");
    const waitSec = Math.max(1, Math.ceil(Number(raw) || 1));
    await sleep(waitSec * 1000 + 250);
    return sync(base, results);
  }
  const text = await res.text();
  if (!res.ok) throw new Error(`agent sync failed: HTTP ${res.status} ${text}`);
  return JSON.parse(text);
}

function sortedPings(values) {
  return values.slice().sort((a, b) => a - b);
}

function buildRounds(assignments) {
  const rounds = [];
  const baseUS = {
    alpha: 40_000,
    beta: { icmp: 26_000, tcp: 45_000 },
    gappy: 18_000,
    lossy: 20_000,
  };
  const baseFor = (a) =>
    typeof baseUS[a.target_id] === "number"
      ? baseUS[a.target_id]
      : baseUS[a.target_id][a.probe_name];

  // 30 hours of one-minute rounds: covers both quick ranges and the three
  // short configured detail tiers. Older detail tiers still exercise the
  // long-span x-axis behaviour with the data that is present.
  for (let idx = 0; idx < assignments.length; idx++) {
    const a = assignments[idx];
    if (a.target_id === "empty") continue;
    const sent = Math.max(1, Number(a.probe.samples || 5));
    for (let offset = 1; offset <= 1800; offset++) {
      // A 31-minute hole in gappy exercises buildDetailRows() gap markers and
      // nodata_color painting.
      if (a.target_id === "gappy" && offset >= 90 && offset <= 120) continue;
      const t = t0Sec - offset * 60;
      let received = 0;
      let pings = [];
      let values = { min: 0, median: 0, avg: 0, max: 0, stddev: 0 };
      if (a.target_id === "lossy") {
        received = 0;
      } else {
        let loss = 0;
        if ((offset + idx * 7) % 37 === 0) loss++;
        if ((offset + idx * 11) % 151 === 0) loss++;
        if ((offset + idx * 13) % 419 === 0) loss++;
        loss = Math.min(loss, sent - 1);
        received = sent - loss;
        const base = baseFor(a);
        const wave = Math.round(1500 * Math.sin(offset / 11 + idx));
        const jitter = (offset * 37) % 1500;
        const spike = a.target_id === "alpha" && offset >= 600 && offset <= 606 ? 40_000 : 0;
        pings = sortedPings(
          Array.from({ length: received }, (_v, j) => base + j * 2000 + wave + jitter + spike),
        );
        if (pings.length) {
          const sum = pings.reduce((acc, v) => acc + v, 0);
          const avg = sum / pings.length;
          const variance =
            pings.reduce((acc, v) => acc + (v - avg) * (v - avg), 0) / pings.length;
          values = {
            min: pings[0],
            median: pings[Math.floor(pings.length / 2)],
            avg: Math.round(avg),
            max: pings[pings.length - 1],
            stddev: Math.round(Math.sqrt(variance)),
          };
        }
      }
      rounds.push({
        series_key: a.series_key,
        scheduled_at: new Date(t * 1000).toISOString(),
        sent,
        received,
        rtt_min_us: values.min,
        rtt_median_us: values.median,
        rtt_avg_us: values.avg,
        rtt_max_us: values.max,
        rtt_stddev_us: values.stddev,
        duration_ms: 5,
        resolved_addr: "192.0.2.1",
        resolved_set: ["192.0.2.1"],
        pings_us: pings,
      });
    }
  }
  return rounds;
}

async function seed(base, assignments) {
  const rounds = buildRounds(assignments);
  for (let i = 0; i < rounds.length; i += 500) {
    await sync(base, rounds.slice(i, i + 500));
  }
  const res = await fetch(`${base}/api/v1/targets`);
  if (!res.ok) throw new Error(`seed check failed: HTTP ${res.status}`);
  const payload = await res.json();
  const alpha = (payload.targets || []).find((t) => t.id === "alpha");
  if (!alpha || !alpha.series?.some((s) => s.has_data)) {
    throw new Error("seed rounds were not visible through /api/v1/targets");
  }
}

async function waitForCharts(page, sc) {
  if (sc.waitMessage) {
    await page.waitForFunction(
      (msg) => (document.body.innerText || "").includes(msg),
      sc.waitMessage,
      { timeout: 30_000 },
    );
  }
  if (sc.kind === "overview") {
    // Mini graphs are lazy (IntersectionObserver). Scroll every card through
    // the viewport so both the legacy IIFE and the Preact component mount
    // every expected uPlot instance.
    const cards = page.locator(".mini-graph");
    const n = await cards.count();
    for (let i = 0; i < n; i++) {
      await cards.nth(i).scrollIntoViewIfNeeded();
      await sleep(30);
    }
    await page.evaluate(() => window.scrollTo(0, 0));
  }
  if (sc.selector && sc.expectedCharts > 0) {
    await page.waitForFunction(
      ({ selector, expected }) =>
        document.querySelectorAll(`${selector} canvas`).length >= expected,
      { selector: sc.selector, expected: sc.expectedCharts },
      { timeout: 30_000 },
    );
  }
  await page.evaluate(
    () => new Promise((resolveFrame) =>
      requestAnimationFrame(() => requestAnimationFrame(() => resolveFrame(null))),
    ),
  );
  await sleep(80);
}

function stateOf(page) {
  return page.evaluate(() => {
    const norm = (v) => (v || "").replace(/\s+/g, " ").trim();
    const text = (el) => ((el && (el.innerText || el.textContent)) || "").replace(/\s+/g, " ").trim();
    const visible = (el) => el.getClientRects().length > 0;
    const all = (selector) =>
      Array.from(document.querySelectorAll(selector)).filter(visible).map(text);
    return {
      body_text: norm(document.body.innerText),
      message: text(document.querySelector("#chart-message, #compare-message")),
      titles: all(".detail-title"),
      messages: all(".detail-message"),
      legends: all(".detail-legend, .graph-legend"),
      footers: all(".graph-footer"),
      table_note: text(document.querySelector("#table-note")),
      table_text: text(document.querySelector("#series-table tbody")),
      table_rows: document.querySelectorAll("#series-table tbody tr").length,
      compare_title_range: text(document.querySelector("#compare-title-range")),
    };
  });
}

function parseAE(stderr, stdout) {
  const s = `${stderr || ""}\n${stdout || ""}`.trim();
  const m = s.match(/(\d+(?:\.\d+)?)/);
  return m ? Number(m[1]) : NaN;
}

function pixelDiff(a, b) {
  const r = spawnSync("magick", ["compare", "-metric", "AE", a, b, "null:"], {
    encoding: "utf8",
  });
  if (r.error) return { error: r.error.message, pixels: null };
  const raw = `${r.stderr || ""}${r.stdout || ""}`.trim();
  if (r.status !== 0 && r.status !== 1) {
    return { error: `magick compare exited ${r.status}`, pixels: null, raw, status: r.status };
  }
  const pixels = parseAE(r.stderr, r.stdout);
  return {
    pixels: Number.isFinite(pixels) ? pixels : null,
    raw,
    status: r.status,
  };
}

function chartPayloadHash(data) {
  // meta.created_at differs between two server starts and is not chart data.
  const series = (data.series || []).map((s) => ({
    series_key: s.series_key,
    probe_desc: s.probe_desc,
    samples: s.samples,
    interval_seconds: s.interval_seconds,
    // compact=1 omits nil optional point fields; normalize both encodings
    // to the full endpoint's explicit null shape before hashing.
    points: (s.points || []).map((p) => ({
      t: p.t,
      has_data: p.has_data,
      rtt_median_ms: p.rtt_median_ms ?? null,
      rtt_avg_ms: p.rtt_avg_ms ?? null,
      rtt_min_ms: p.rtt_min_ms ?? null,
      rtt_max_ms: p.rtt_max_ms ?? null,
      rtt_stddev_ms: p.rtt_stddev_ms ?? null,
      loss_pct: p.loss_pct ?? null,
      round_count: p.round_count ?? null,
      smoke_us: p.smoke_us ?? null,
      uptime_s: p.uptime_s ?? null,
    })),
    stats: s.stats,
  }));
  const payload = {
    from: data.from,
    to: data.to,
    step_seconds: data.step_seconds,
    unit: data.unit,
    series,
  };
  return createHash("sha256").update(JSON.stringify(payload)).digest("hex");
}

function normalizeGraphUrl(raw) {
  const url = new URL(raw, "http://parity.invalid");
  const params = Array.from(url.searchParams.entries())
    .filter(([key]) => key !== "compact")
    .sort(([a], [b]) => a.localeCompare(b));
  return `${url.pathname}?${new URLSearchParams(params).toString()}`;
}

function sideBySide(a, b, out) {
  mkdirSync(dirname(out), { recursive: true });
  const r = spawnSync("magick", [a, b, "+append", out], { encoding: "utf8" });
  return !r.error && r.status === 0;
}

function graphSignatures(records) {
  return records
    .map((r) => ({
      url: normalizeGraphUrl(r.url),
      status: r.status,
      sha256: r.sha256,
    }))
    .sort((a, b) => (a.url + a.sha256).localeCompare(b.url + b.sha256));
}

function comparableState(state) {
  const normalizeText = (value) =>
    value
      .replace(/\bv\d+\.\d+\.\d+-\S+/g, "v<build>")
      .replace(/\d+ (?:秒|分钟|小时|天)前/g, "<relative-age>");
  const walk = (value) => {
    if (typeof value === "string") return normalizeText(value);
    if (Array.isArray(value)) return value.map(walk);
    if (value && typeof value === "object") {
      return Object.fromEntries(
        Object.entries(value).map(([key, item]) => [key, walk(item)]),
      );
    }
    return value;
  };
  return walk(state);
}

async function captureVersion(browser, base, assignments, variant, version, t0) {
  const context = await browser.newContext({
    viewport: { width: 1280, height: 2000 },
    locale: "zh-CN",
    timezoneId: "UTC",
  });
  const page = await context.newPage();
  await page.clock.setFixedTime(new Date(t0 * 1000));
  const pageErrors = [];
  const consoleErrors = [];
  page.on("pageerror", (err) => pageErrors.push(String(err)));
  page.on("console", (msg) => {
    if (msg.type() === "error") consoleErrors.push(msg.text());
  });
  const result = {
    scenarios: {},
    errors: [],
    page_errors: pageErrors,
    console_errors: consoleErrors,
  };

  for (const sc of variantScenarios(variant, buildScenarios(assignments, t0))) {
    const pageErrorStart = pageErrors.length;
    const consoleErrorStart = consoleErrors.length;
    const recordRuntimeErrors = () => {
      for (const err of pageErrors.slice(pageErrorStart)) {
        result.errors.push({ scenario: sc.id, error: `pageerror: ${err}` });
      }
      for (const err of consoleErrors.slice(consoleErrorStart)) {
        result.errors.push({ scenario: sc.id, error: `console: ${err}` });
      }
    };
    const graphRecords = [];
    const graphPending = [];
    const onResponse = (response) => {
      if (response.status() >= 400) {
        const url = new URL(response.url());
        result.errors.push({
          scenario: sc.id,
          error: `HTTP ${response.status()} ${url.pathname}${url.search}`,
        });
      }
      if (!response.url().includes("/api/v1/graph?")) return;
      graphPending.push(
        (async () => {
          const url = new URL(response.url());
          let sha256 = null;
          try {
            sha256 = chartPayloadHash(await response.json());
          } catch {
            sha256 = "unparseable";
          }
          graphRecords.push({
            url: `${url.pathname}${url.search}`,
            status: response.status(),
            sha256,
          });
        })(),
      );
    };
    page.on("response", onResponse);
    await page.goto(`${base}${sc.url}`, { waitUntil: "domcontentloaded" });
    try {
      await waitForCharts(page, sc);
    } catch (err) {
      result.errors.push({ scenario: sc.id, error: String(err) });
      await Promise.allSettled(graphPending);
      page.off("response", onResponse);
      recordRuntimeErrors();
      continue;
    }
    await Promise.allSettled(graphPending);
    page.off("response", onResponse);
    recordRuntimeErrors();

    const state = await stateOf(page);
    const locator = page.locator(sc.selector);
    const chartCount = await locator.count();
    const charts = [];
    for (let i = 0; i < chartCount; i++) {
      const el = locator.nth(i);
      await el.scrollIntoViewIfNeeded();
      await sleep(10);
      const geometry = await el.evaluate((node) => {
        const rect = node.getBoundingClientRect();
        const canvas = node.querySelector("canvas");
        const canvasRect = canvas ? canvas.getBoundingClientRect() : null;
        return {
          css_width: rect.width,
          css_height: rect.height,
          canvas_width: canvas ? canvas.width : null,
          canvas_height: canvas ? canvas.height : null,
          canvas_css_width: canvasRect ? canvasRect.width : null,
          canvas_css_height: canvasRect ? canvasRect.height : null,
        };
      });
      const rel = join(version, variant.id, `${sc.id}-${i}.png`);
      const file = join(outDir, rel);
      mkdirSync(dirname(file), { recursive: true });
      await el.screenshot({ path: file });
      charts.push({
        index: i,
        file: rel,
        ...geometry,
      });
    }
    result.scenarios[sc.id] = {
      url: sc.url,
      kind: sc.kind,
      expected_charts: sc.expectedCharts,
      chart_count: chartCount,
      charts,
      graph_requests: graphSignatures(graphRecords),
      state,
    };
  }
  await context.close();
  return result;
}

function compareVariant(variant, data) {
  const out = {
    variant: variant.id,
    scenarios: [],
    totals: { charts: 0, identical: 0, different: 0, dimensions_mismatch: 0 },
    errors: [],
  };
  for (const scId of Object.keys(data.original.scenarios)) {
    const orig = data.original.scenarios[scId];
    const cur = data.current.scenarios[scId];
    const row = {
      scenario: scId,
      url: orig.url,
      original_charts: orig.chart_count,
      current_charts: cur.chart_count,
      text_equal:
        JSON.stringify(comparableState(orig.state)) ===
        JSON.stringify(comparableState(cur.state)),
      graph_requests_equal:
        JSON.stringify(graphSignatures(orig.graph_requests)) ===
        JSON.stringify(graphSignatures(cur.graph_requests)),
      charts: [],
    };
    const n = Math.max(orig.chart_count, cur.chart_count);
    for (let i = 0; i < n; i++) {
      const a = orig.charts[i];
      const b = cur.charts[i];
      const pair = {
        index: i,
        original: a ? a.file : null,
        current: b ? b.file : null,
        original_geometry: a
          ? {
              css_width: a.css_width,
              css_height: a.css_height,
              canvas_width: a.canvas_width,
              canvas_height: a.canvas_height,
            }
          : null,
        current_geometry: b
          ? {
              css_width: b.css_width,
              css_height: b.css_height,
              canvas_width: b.canvas_width,
              canvas_height: b.canvas_height,
            }
          : null,
        pixel_diff: null,
        diff_raw: null,
        identical: false,
      };
      if (a && b) {
        out.totals.charts++;
        const diff = pixelDiff(join(outDir, a.file), join(outDir, b.file));
        pair.pixel_diff = diff.pixels;
        pair.diff_raw = diff.raw || diff.error || null;
        const geometryEqual =
          a.canvas_width === b.canvas_width &&
          a.canvas_height === b.canvas_height &&
          Math.abs(a.css_width - b.css_width) < 0.01 &&
          Math.abs(a.css_height - b.css_height) < 0.01;
        if (!geometryEqual || diff.pixels === null || diff.pixels > 0) {
          if (!geometryEqual || diff.pixels === null) out.totals.dimensions_mismatch++;
          else out.totals.different++;
          pair.identical = false;
          const sbs = join(
            "side-by-side",
            `${variant.id}--${scId}--${i}.png`,
          );
          if (
            sideBySide(
              join(outDir, a.file),
              join(outDir, b.file),
              join(outDir, sbs),
            )
          ) {
            pair.side_by_side = sbs;
          }
        } else {
          out.totals.identical++;
          pair.identical = true;
        }
      } else {
        out.errors.push({ scenario: scId, chart: i, error: "chart missing on one side" });
      }
      row.charts.push(pair);
    }
    if (orig.chart_count !== cur.chart_count) {
      out.errors.push({
        scenario: scId,
        error: `chart count ${orig.chart_count} != ${cur.chart_count}`,
      });
    }
    for (const [label, side] of [
      ["original", orig],
      ["current", cur],
    ]) {
      if (side.chart_count !== side.expected_charts) {
        out.errors.push({
          scenario: scId,
          error: `${label} chart count ${side.chart_count} != expected ${side.expected_charts}`,
        });
      }
    }
    if (!row.graph_requests_equal) {
      out.errors.push({ scenario: scId, error: "graph API requests/responses differ" });
    }
    if (!row.text_equal) {
      out.errors.push({ scenario: scId, error: "page text/legend state differs" });
    }
    out.scenarios.push(row);
  }
  return out;
}

function markdownLink(path, label) {
  return `[${label}](${path})`;
}

function ensureShowcaseImages(comparison) {
  for (const [variantId, scenarioId, idx] of SHOWCASE) {
    const variant = comparison.variants.find((v) => v.variant === variantId);
    const scenario = variant?.scenarios.find((s) => s.scenario === scenarioId);
    const pair = scenario?.charts.find((c) => c.index === idx);
    if (!pair?.original || !pair?.current) continue;
    const out = join(
      outDir,
      "side-by-side",
      `${variantId}--${scenarioId}--${idx}.png`,
    );
    if (!existsSync(out)) {
      sideBySide(join(outDir, pair.original), join(outDir, pair.current), out);
    }
    pair.side_by_side = relative(outDir, out);
  }
}

function writeReport(comparison) {
  const all = comparison.variants.flatMap((v) => v.scenarios);
  const chartPairs = all.flatMap((s) => s.charts);
  const totalCharts = chartPairs.filter((c) => c.original && c.current).length;
  const identical = chartPairs.filter((c) => c.identical).length;
  const different = chartPairs.filter(
    (c) => c.original && c.current && !c.identical,
  ).length;
  const missing = chartPairs.filter(
    (c) => !c.original || !c.current,
  ).length;
  const textEqual = all.filter((s) => s.text_equal).length;
  const graphEqual = all.filter((s) => s.graph_requests_equal).length;
  const errors = comparison.variants.flatMap((v) =>
    v.errors.map((e) => ({ variant: v.id, ...e })),
  );
  const allErrors = [...comparison.errors, ...errors];

  const showcaseRows = [];
  for (const [variantId, scenarioId, idx] of SHOWCASE) {
    const v = comparison.variants.find((x) => x.variant === variantId);
    const s = v?.scenarios.find((x) => x.scenario === scenarioId);
    const pair = s?.charts.find((c) => c.index === idx);
    if (!pair?.original || !pair?.current) continue;
    const sbs = join(
      "side-by-side",
      `${variantId}--${scenarioId}--${idx}.png`,
    );
    const sp = join(outDir, sbs);
    if (existsSync(sp)) {
      showcaseRows.push(
        `### ${variantId} / ${scenarioId} / chart ${idx}\n\n![原版 | 当前](${sbs})\n`,
      );
    } else {
      showcaseRows.push(
        `### ${variantId} / ${scenarioId} / chart ${idx}\n\n` +
          `${markdownLink(pair.original, "原版")} · ${markdownLink(pair.current, "当前")}\n`,
      );
    }
  }

  const lines = [];
  lines.push("# 原版折线图与当前实现对照\n");
  lines.push(
    `- 原版基准：\`${comparison.original_ref}\`（重写前实现；Go 二进制在临时 worktree 中构建）。\n` +
      `- 当前实现：本次运行的工作树（Go 二进制重新构建）。\n` +
      `- 数据：同一批通过 \`POST /api/v1/agent/sync\` 注入的 30 小时合成数据；两个版本使用相同时间戳、相同系列键与相同 JSON 轮次。\n` +
      `- 浏览器：Chromium headless，1280×2000 视口，\`zh-CN\`、\`UTC\`；页面时钟固定在 \`${comparison.frozen_time}\`，保证 x 轴与日期文本一致。\n` +
      `- 状态文本比较覆盖整页可见文本、图例、页脚、消息与系列表内容；仅归一化构建版本号和相对年龄（后者由服务端时钟生成），其余文本必须完全一致。\n` +
      `- 图像比较：\`magick compare -metric AE\` 统计不同像素数；0 表示像素级一致。\n`,
  );
  lines.push("## 汇总\n");
  lines.push(
    `- 场景：${all.length} 个；与图相关的 API 查询/响应一致：${graphEqual}/${all.length}。\n` +
      `- 文本状态（消息、标题、图例、表注）：一致 ${textEqual}/${all.length}。\n` +
      `- 图表对：${totalCharts} 对；像素一致 ${identical} 对，存在差异 ${different} 对，缺图/数量不一致 ${missing} 对。\n` +
      `- 执行错误：${allErrors.length} 条。\n`,
  );
  lines.push(
    "Graph API 一致指请求 URL 完全一致，且响应中的时间范围、步长、系列、点与统计载荷一致（忽略 `meta.created_at` 的服务启动时间差）。\n",
  );
  if (allErrors.length) {
    lines.push("### 执行错误\n");
    for (const e of allErrors) {
      lines.push(`- ${e.variant || ""} / ${e.scenario || ""}: ${e.error}`);
    }
    lines.push("");
  }
  lines.push("## 逐场景结果\n");
  lines.push(
    "| 变体 | 场景 | 原版图表 | 当前图表 | 像素一致 | 最大差异像素 | 文本一致 | Graph 一致 |",
  );
  lines.push("|---|---|---:|---:|---:|---:|---|---|");
  for (const v of comparison.variants) {
    for (const s of v.scenarios) {
      const pairs = s.charts.filter((c) => c.original && c.current);
      const same = pairs.filter((c) => c.identical).length;
      const maxDiff = pairs.reduce(
        (m, c) => (c.pixel_diff !== null && c.pixel_diff > m ? c.pixel_diff : m),
        0,
      );
      lines.push(
        `| ${v.variant} | ${s.scenario} | ${s.original_charts} | ${s.current_charts} | ${same}/${pairs.length} | ${maxDiff} | ${s.text_equal ? "是" : "否"} | ${s.graph_requests_equal ? "是" : "否"} |`,
      );
    }
  }
  lines.push("");
  lines.push("## 选定的并排对照\n");
  lines.push("每张并排图左侧为原版，右侧为当前实现。\n");
  lines.push(showcaseRows.join("\n"));
  const differing = chartPairs.filter(
    (c) => c.original && c.current && !c.identical,
  );
  if (differing.length) {
    lines.push("## 有差异的图表\n");
    for (const v of comparison.variants) {
      for (const s of v.scenarios) {
        for (const c of s.charts) {
          if (c.original && c.current && !c.identical) {
            lines.push(
              `- ${v.variant} / ${s.scenario} / chart ${c.index}: ` +
                `${c.pixel_diff === null ? "无法比较（尺寸不一致或比较失败）" : `${c.pixel_diff} 像素不同`} · ` +
                `${markdownLink(c.side_by_side || c.original, "并排图")}\n`,
            );
          }
        }
      }
    }
    lines.push("");
  }
  lines.push("## 全量图表对索引\n");
  for (const v of comparison.variants) {
    for (const s of v.scenarios) {
      if (!s.charts.length) {
        lines.push(`- ${v.variant} / ${s.scenario}: 无图表（0/0）\n`);
        continue;
      }
      const parts = s.charts.map((c) => {
        const links = [
          markdownLink(c.original, "原版"),
          markdownLink(c.current, "当前"),
        ];
        if (c.side_by_side) links.push(markdownLink(c.side_by_side, "并排"));
        return `${c.index}: ${links.join(" / ")}`;
      });
      lines.push(`- ${v.variant} / ${s.scenario} — ${parts.join("；")}\n`);
    }
  }
  lines.push("");
  lines.push("## 全量产物\n");
  lines.push(
    "- 原版图表：`original/<variant>/<scenario>-<index>.png`\n" +
      "- 当前图表：`current/<variant>/<scenario>-<index>.png`\n" +
      "- 机器可读结果：[comparison.json](comparison.json)\n" +
      "- 捕获状态：[metrics.json](metrics.json)\n",
  );
  lines.push("## 复现\n");
  lines.push(
    "```bash\ncd web\nPARITY_T0=1798281840 PLAYWRIGHT_CHROMIUM_EXECUTABLE=/usr/bin/chromium npm run capture:charts\n```\n\n" +
      "`PARITY_T0` 可使用 Unix 秒、毫秒或 ISO 时间；省略时取运行时刻的分钟，以便对照结果可复现。\n",
  );
  writeFileSync(join(outDir, "REPORT.md"), lines.join("\n"));
}

async function main() {
  rmSync(outDir, { recursive: true, force: true });
  mkdirSync(outDir, { recursive: true });
  const binaries = buildBinaries();
  const browser = await chromium.launch({
    headless: true,
    executablePath: process.env.PLAYWRIGHT_CHROMIUM_EXECUTABLE || undefined,
  });
  const comparison = {
    original_ref: ORIGINAL_REF,
    frozen_time: new Date(t0Ms).toISOString(),
    t0_seconds: t0Sec,
    generated_at: new Date().toISOString(),
    variants: [],
    errors: [],
  };
  const metrics = {
    original_ref: ORIGINAL_REF,
    frozen_time: new Date(t0Ms).toISOString(),
    t0_seconds: t0Sec,
    generated_at: comparison.generated_at,
    variants: {},
  };
  const errorsBefore = [];

  try {
    for (const variant of VARIANTS) {
      console.log(`[parity] variant ${variant.id}`);
      const variantData = {};
      let referenceKeys = null;
      for (const version of versions) {
        const server = await startServer(version, binaries[version], variant);
        try {
          const initial = await sync(server.base, []);
          const assignments = initial.assignments || [];
          const keys = assignments.map((a) => `${a.target_id}/${a.probe_name}=${a.series_key}`).sort();
          if (referenceKeys === null) referenceKeys = keys;
          else if (JSON.stringify(referenceKeys) !== JSON.stringify(keys)) {
            throw new Error(`assignment mismatch between original and current for ${variant.id}`);
          }
          await seed(server.base, assignments);
          variantData[version] = await captureVersion(
            browser,
            server.base,
            assignments,
            variant,
            version,
            t0Sec,
          );
          if (variantData[version].errors.length) {
            errorsBefore.push(
              ...variantData[version].errors.map((e) => ({
                variant: variant.id,
                version,
                ...e,
              })),
            );
          }
        } catch (err) {
          errorsBefore.push({ variant: variant.id, version, error: String(err) });
          throw err;
        } finally {
          const logs = server.logs();
          if (logs.trim()) console.error(logs.trim().split("\n").slice(-20).join("\n"));
          await server.cleanup();
        }
      }
      const compared = compareVariant(variant, variantData);
      comparison.variants.push(compared);
      metrics.variants[variant.id] = variantData;
      console.log(
        `[parity] ${variant.id}: identical ${compared.totals.identical}/${compared.totals.charts}, errors ${compared.errors.length}`,
      );
    }
  } catch (err) {
    comparison.errors.push({ error: String(err), stack: err?.stack });
    console.error(err);
    process.exitCode = 1;
  } finally {
    await browser.close();
    rmSync(binDir, { recursive: true, force: true });
  }

  comparison.errors.push(...errorsBefore);
  ensureShowcaseImages(comparison);
  writeFileSync(
    join(outDir, "comparison.json"),
    JSON.stringify(comparison, null, 2) + "\n",
  );
  writeFileSync(join(outDir, "metrics.json"), JSON.stringify(metrics, null, 2) + "\n");
  writeReport(comparison);

  const allErrors = [
    ...comparison.errors,
    ...comparison.variants.flatMap((v) => v.errors),
  ];
  const hasPixelDiff = comparison.variants.some((v) =>
    v.scenarios.some((s) =>
      s.charts.some((c) => c.original && c.current && !c.identical),
    ),
  );
  if (allErrors.length || hasPixelDiff) {
    process.exitCode = 1;
  }
  console.log(`[parity] report: ${relative(repoRoot, join(outDir, "REPORT.md"))}`);
}

await main();
