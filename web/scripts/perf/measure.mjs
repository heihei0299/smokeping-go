// Reproducible cold/warm page performance harness for the rewritten frontend.
// It builds the current Go binary, creates a temporary 40-target SQLite store,
// seeds 180 one-minute rounds per target through /api/v1/agent/sync, and drives
// Chromium through the same pages as the app.
//
// Usage (from web/):
//   PLAYWRIGHT_CHROMIUM_EXECUTABLE=/usr/bin/chromium npm run perf:measure
// Env: PERF_RUNS (default 5), PERF_CPU=4|1, PERF_OUT (default ../web/testdata/perf)
import { execFileSync } from "node:child_process";
import { mkdtempSync, mkdirSync, rmSync, writeFileSync } from "node:fs";
import { createHash } from "node:crypto";
import { cpus, tmpdir } from "node:os";
import { dirname, join, resolve } from "node:path";
import { fileURLToPath } from "node:url";
import { setTimeout as sleep } from "node:timers/promises";
import { gzipSync } from "node:zlib";
import { chromium } from "@playwright/test";
import { buildRounds, startServer, sync } from "../lib/smoke-fixture.mjs";

const here = dirname(fileURLToPath(import.meta.url));
const repoRoot = resolve(here, "../../..");
const outDir = resolve(process.env.PERF_OUT || join(repoRoot, "web/testdata/perf"));
const runs = Math.max(1, Number(process.env.PERF_RUNS || 5));
const targetCount = Math.max(1, Number(process.env.PERF_TARGETS || 40));
const roundMinutes = Math.max(1, Number(process.env.PERF_ROUNDS || 180));
const cpuEnabled = process.env.PERF_CPU !== "0";
const agentToken = "perf-agent-token-3d7c2f4a9b1e";

function targetYAML() {
  const lines = [];
  for (let i = 1; i <= targetCount; i++) {
    const id = `t${String(i).padStart(2, "0")}`;
    const host = `192.0.2.${i}`;
    const group = i <= 20 ? "Group A" : "Group B";
    lines.push(
      `  - {id: ${id}, title: "Target ${String(i).padStart(2, "0")}", group: "${group}", host: ${host}, agent: edge1, probes: [icmp]}`,
    );
  }
  return lines.join("\n");
}

function configFor({ port, dataDir }) {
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
    ranges:
      - {description: "Last 3 Hours", range: "3h"}
      - {description: "Last 30 Hours", range: "30h"}
      - {description: "Last 10 Days", range: "10d"}
      - {description: "Last 360 Days", range: "360d"}
probes:
  icmp:
    type: ping
    family: ipv4
    samples: 5
    spacing: 100ms
    timeout: 1s
    interval: 60s
agents:
  edge1:
    token: "${agentToken}"
targets:
${targetYAML()}
`;
}

function median(values) {
  if (!values.length) return null;
  const sorted = values.slice().sort((a, b) => a - b);
  const mid = Math.floor(sorted.length / 2);
  return sorted.length % 2 ? sorted[mid] : Math.round((sorted[mid - 1] + sorted[mid]) / 2);
}

function summarize(samples, keys) {
  const out = {};
  for (const key of keys) {
    const vals = samples.map((s) => s[key]).filter((v) => typeof v === "number" && Number.isFinite(v));
    out[key] = vals.length ? median(vals) : null;
  }
  return out;
}

function installPageProbe(page) {
  return page.addInitScript(() => {
    window.__perfFirstChartAt = null;
    window.__perfLongTasks = [];
    window.__perfCanvasAdded = 0;
    try {
      new PerformanceObserver((list) => {
        for (const entry of list.getEntries()) {
          window.__perfLongTasks.push({ start: entry.startTime, duration: entry.duration });
        }
      }).observe({ entryTypes: ["longtask"] });
    } catch {
      // longtask entries are optional
    }
    const mark = () => {
      if (window.__perfFirstChartAt != null) return;
      if (document.querySelector(".uplot canvas")) {
        window.__perfFirstChartAt = performance.now();
      }
    };
    const observe = () => {
      new MutationObserver((records) => {
        for (const record of records) {
          for (const node of record.addedNodes) {
            if (node.nodeType !== 1) continue;
            if (node.matches?.(".uplot canvas") || node.querySelector?.(".uplot canvas")) {
              window.__perfCanvasAdded += 1;
            }
          }
        }
        mark();
      }).observe(document.documentElement, { childList: true, subtree: true });
      mark();
    };
    if (document.documentElement) observe();
    else document.addEventListener("DOMContentLoaded", observe, { once: true });
  });
}

function graphCollector(page) {
  const sizes = [];
  const handler = (response) => {
    let url;
    try {
      url = new URL(response.url());
    } catch {
      return;
    }
    if (url.pathname !== "/api/v1/graph") return;
    sizes.push(response.body().then((body) => body.byteLength).catch(() => null));
  };
  page.on("response", handler);
  return {
    async waitFor(count, timeoutMs = 30_000) {
      const deadline = Date.now() + timeoutMs;
      while (sizes.length < count && Date.now() < deadline) await sleep(40);
      await Promise.all(sizes);
      if (sizes.length < count) throw new Error(`expected ${count} graph responses, got ${sizes.length}`);
      return (await Promise.all(sizes)).filter((n) => typeof n === "number");
    },
    async bytes() {
      const values = await Promise.all(sizes);
      return values.filter((n) => typeof n === "number");
    },
    sizes,
    stop() {
      page.off("response", handler);
    },
  };
}

async function waitFrames(page, frames = 2, settleMs = 60) {
  await page.evaluate(
    (n) =>
      new Promise((resolveFrame) => {
        let left = n;
        const tick = () => (--left <= 0 ? resolveFrame(null) : requestAnimationFrame(tick));
        requestAnimationFrame(tick);
      }),
    frames,
  );
  if (settleMs > 0) await sleep(settleMs);
}

async function firstChart(page) {
  await page.waitForFunction(() => window.__perfFirstChartAt != null, null, { timeout: 30_000 });
  return page.evaluate(() => window.__perfFirstChartAt);
}

async function collect(page) {
  return page.evaluate(() => {
    const resources = performance.getEntriesByType("resource").map((entry) => {
      let path = "";
      try {
        path = new URL(entry.name).pathname;
      } catch {
        // keep ""
      }
      return {
        path,
        start: entry.startTime,
        transferSize: entry.transferSize,
        encodedBodySize: entry.encodedBodySize,
        decodedBodySize: entry.decodedBodySize,
      };
    });
    const targets = resources.filter((r) => r.path === "/api/v1/targets");
    const graph = resources.filter((r) => r.path === "/api/v1/graph");
    const longTasks = window.__perfLongTasks;
    const tbt = longTasks.reduce((sum, task) => sum + Math.max(0, task.duration - 50), 0);
    return {
      first_chart_ms: window.__perfFirstChartAt,
      targets_start_ms: targets.length ? Math.min(...targets.map((r) => r.start)) : null,
      targets_requests: targets.length,
      graph_requests: graph.length,
      graph_decoded_bytes: graph.reduce((sum, r) => sum + (r.decodedBodySize || 0), 0),
      graph_transfer_bytes: graph.reduce((sum, r) => sum + (r.transferSize || 0), 0),
      long_tasks: longTasks.length,
      tbt_ms: Math.round(tbt * 100) / 100,
      canvas_added: window.__perfCanvasAdded,
      js_heap_bytes: performance.memory?.usedJSHeapSize ?? null,
    };
  });
}

async function cpuThrottle(page, rate) {
  if (!rate || rate <= 1) return;
  const cdp = await page.context().newCDPSession(page);
  await cdp.send("Emulation.setCPUThrottlingRate", { rate });
}

async function goOverview(context, { cpu = 1, chunks }) {
  const page = await context.newPage();
  await installPageProbe(page);
  await cpuThrottle(page, cpu);
  const collector = graphCollector(page);
  await page.goto("/", { waitUntil: "domcontentloaded" });
  await page.waitForSelector("#overview-range-buttons", { timeout: 30_000 });
  const first = await firstChart(page);
  const bytes = await collector.waitFor(chunks);
  await waitFrames(page);
  const metrics = await collect(page);
  metrics.first_chart_ms = first;
  metrics.graph_payload_bytes = bytes.reduce((a, b) => a + b, 0);
  return { page, collector, metrics };
}

async function switchOverview(page, collector, range, beforeCount, chunks) {
  const before = await page.evaluate(() => window.__perfCanvasAdded);
  await page.evaluate(() => {
    window.__perfCanvasAdded = 0;
    window.__perfLongTasks.length = 0;
  });
  const start = await page.evaluate(() => performance.now());
  const pending = collector.waitFor(beforeCount + chunks, 30_000);
  await page.locator(`#overview-range-buttons button[data-range="${range}"]`).click();
  await pending;
  await waitFrames(page, 2, 0);
  const switchMs = Math.round((await page.evaluate(() => performance.now())) - start);
  const canvasAdded = await page.evaluate(() => window.__perfCanvasAdded);
  await sleep(60);
  const metrics = await collect(page);
  metrics.switch_ms = switchMs;
  metrics.canvas_added = canvasAdded;
  return { metrics, count: beforeCount + chunks };
}

async function goDetail(context, { cpu = 1 } = {}) {
  const page = await context.newPage();
  await installPageProbe(page);
  await cpuThrottle(page, cpu);
  const collector = graphCollector(page);
  await page.goto("/target/t01?probe=icmp", { waitUntil: "domcontentloaded" });
  await page.waitForSelector("#chart-message", { timeout: 30_000 });
  const first = await firstChart(page);
  const bytes = await collector.waitFor(4);
  await waitFrames(page);
  await page.waitForFunction(
    () => document.querySelectorAll("#detail-ranges .detail-range .uplot canvas").length >= 4,
    null,
    { timeout: 30_000 },
  );
  const stackReady = await page.evaluate(() => performance.now());
  const metrics = await collect(page);
  metrics.first_chart_ms = first;
  metrics.stack_ready_ms = stackReady;
  metrics.graph_payload_bytes = bytes.reduce((a, b) => a + b, 0);
  return { page, collector, metrics };
}

async function goCompare(context, keys, { cpu = 1 } = {}) {
  const page = await context.newPage();
  await installPageProbe(page);
  await cpuThrottle(page, cpu);
  const collector = graphCollector(page);
  const qs = keys.map((k) => `series_key=${encodeURIComponent(k)}`).join("&");
  await page.goto(`/compare?${qs}`, { waitUntil: "domcontentloaded" });
  await page.waitForSelector("#compare-panel", { timeout: 30_000 });
  const first = await firstChart(page);
  const bytes = await collector.waitFor(1);
  await waitFrames(page);
  const metrics = await collect(page);
  metrics.first_chart_ms = first;
  metrics.graph_payload_bytes = bytes.reduce((a, b) => a + b, 0);
  return { page, collector, metrics };
}

async function runOnce(browser, base, keys, chunks) {
  const out = {};
  const context = await browser.newContext({
    baseURL: base,
    viewport: { width: 1280, height: 900 },
    locale: "zh-CN",
    timezoneId: "UTC",
  });
  try {
    // Cold context (empty browser cache), then warm navigation in the same context.
    const cold = await goOverview(context, { chunks });
    out.overview_cold = cold.metrics;
    let count = cold.collector.sizes.length;
    const switched = await switchOverview(cold.page, cold.collector, "24h", count, chunks);
    out.overview_switch = switched.metrics;
    count = switched.count;
    cold.collector.stop();
    await cold.page.close();

    const warm = await goOverview(context, { chunks });
    out.overview_warm = warm.metrics;
    warm.collector.stop();
    await warm.page.close();

    const detail = await goDetail(context);
    out.detail_stack = detail.metrics;
    let detailCount = detail.collector.sizes.length;
    await detail.page.locator('#detail-range-buttons button[data-range="6h"]').click();
    await detail.collector.waitFor(detailCount + 1);
    detailCount = detail.collector.sizes.length;
    await waitFrames(detail.page, 2);
    await detail.page.evaluate(() => {
      window.__perfCanvasAdded = 0;
      window.__perfLongTasks.length = 0;
    });
    const quickStart = await detail.page.evaluate(() => performance.now());
    await detail.page.locator('#detail-range-buttons button[data-range="24h"]').click();
    await detail.collector.waitFor(detailCount + 1);
    await waitFrames(detail.page, 2, 0);
    const quickSwitchMs = Math.round(
      (await detail.page.evaluate(() => performance.now())) - quickStart,
    );
    const quickCanvasAdded = await detail.page.evaluate(() => window.__perfCanvasAdded);
    await sleep(60);
    out.detail_quick = {
      ...(await collect(detail.page)),
      switch_ms: quickSwitchMs,
      canvas_added: quickCanvasAdded,
    };
    detail.collector.stop();
    await detail.page.close();

    const compare = await goCompare(context, keys);
    out.compare = compare.metrics;
    compare.collector.stop();
    await compare.page.close();
  } finally {
    await context.close();
  }

  if (!cpuEnabled) return out;

  // 4x CPU variants use fresh contexts to match the plan's cold-cache targets.
  const cpuCtx = await browser.newContext({
    baseURL: base,
    viewport: { width: 1280, height: 900 },
    locale: "zh-CN",
    timezoneId: "UTC",
  });
  try {
    const overview = await goOverview(cpuCtx, { cpu: 4, chunks });
    out.overview_cold_cpu4 = overview.metrics;
    overview.collector.stop();
    await overview.page.close();
    const detail = await goDetail(cpuCtx, { cpu: 4 });
    out.detail_stack_cpu4 = detail.metrics;
    detail.collector.stop();
    await detail.page.close();
    const compare = await goCompare(cpuCtx, keys, { cpu: 4 });
    out.compare_cpu4 = compare.metrics;
    compare.collector.stop();
    await compare.page.close();
  } finally {
    await cpuCtx.close();
  }
  return out;
}

function medianScenario(samples) {
  if (!samples.length) return {};
  const keys = Array.from(new Set(samples.flatMap((s) => Object.keys(s))));
  const numeric = keys.filter((k) =>
    samples.some((s) => typeof s[k] === "number" && Number.isFinite(s[k])),
  );
  return { runs: samples.length, ...summarize(samples, numeric) };
}

function writeOutput(result) {
  mkdirSync(outDir, { recursive: true });
  writeFileSync(join(outDir, "latest.json"), `${JSON.stringify(result, null, 2)}\n`);
  const lines = [
    "# Frontend performance measurement",
    "",
    `Generated: ${result.generated_at}`,
    "",
    `- Dataset: ${result.dataset.targets} targets × ${result.dataset.rounds} one-minute rounds.`,
    `- Runs: ${result.runs} (median for numeric fields).`,
    `- Browser: Chromium headless, 1280×900, zh-CN, UTC.`,
    `- CPU variants: ${cpuEnabled ? "4× via CDP Emulation.setCPUThrottlingRate." : "disabled (PERF_CPU=0)."}`,
    "",
    "| Scenario | runs | first chart ms | targets start ms | graph req | graph payload B | TBT ms | canvas added |",
    "|---|---:|---:|---:|---:|---:|---:|---:|",
  ];
  const order = [
    "overview_cold",
    "overview_warm",
    "overview_switch",
    "overview_cold_cpu4",
    "detail_stack",
    "detail_stack_cpu4",
    "detail_quick",
    "compare",
    "compare_cpu4",
  ];
  for (const name of order) {
    const s = result.scenarios[name];
    if (!s) continue;
    lines.push(
      `| ${name} | ${s.runs} | ${s.switch_ms ?? s.first_chart_ms ?? "—"} | ${s.targets_start_ms ?? "—"} | ${s.graph_requests ?? "—"} | ${s.graph_payload_bytes ?? "—"} | ${s.tbt_ms ?? "—"} | ${s.canvas_added ?? "—"} |`,
    );
  }
  lines.push("", "Raw per-run samples are stored in `latest.json`.", "");
  if (result.payloads) {
    lines.push(
      "## API payload probes",
      "",
      `- Compare 24 series / 24h: decoded ${result.payloads.compare_24h.decoded_bytes} B, gzip-9 ${result.payloads.compare_24h.gzip_bytes} B.`,
      `- Detail stack 4 ranges: decoded ${result.payloads.detail_stack.decoded_bytes} B.`,
      "",
    );
  }
  writeFileSync(join(outDir, "REPORT.md"), lines.join("\n"));
}

async function measurePayloads(base, assignments, t0Sec) {
  const fetchBody = async (params) => {
    const qs = new URLSearchParams(params);
    const res = await fetch(`${base}/api/v1/graph?${qs.toString()}`, {
      headers: { Accept: "application/json" },
    });
    if (!res.ok) throw new Error(`payload probe failed: HTTP ${res.status}`);
    const body = Buffer.from(await res.arrayBuffer());
    return { body, json: JSON.parse(body.toString("utf8")) };
  };
  const common = {
    from: new Date((t0Sec - 24 * 3600) * 1000).toISOString(),
    to: new Date(t0Sec * 1000).toISOString(),
    uptime: "0",
    smoke: "0",
    compact: "1",
  };
  const compareParams = new URLSearchParams(common);
  for (const a of assignments.slice(0, 24)) compareParams.append("series_key", a.series_key);
  const compare = await fetchBody(compareParams);
  const ranges = [3 * 3600, 30 * 3600, 10 * 86400, 360 * 86400];
  let detailBytes = 0;
  for (const seconds of ranges) {
    const qs = new URLSearchParams({
      series_key: assignments[0].series_key,
      from: new Date((t0Sec - seconds) * 1000).toISOString(),
      to: new Date(t0Sec * 1000).toISOString(),
      uptime: "0",
      smoke: "0",
      compact: "1",
    });
    const res = await fetch(`${base}/api/v1/graph?${qs.toString()}`);
    if (!res.ok) throw new Error(`detail payload probe failed: HTTP ${res.status}`);
    detailBytes += (await res.arrayBuffer()).byteLength;
  }
  return {
    compare_24h: {
      series: 24,
      points: (compare.json.series || []).reduce((n, s) => n + (s.points || []).length, 0),
      decoded_bytes: compare.body.byteLength,
      gzip_bytes: gzipSync(compare.body, { level: 9 }).byteLength,
    },
    detail_stack: { ranges: 4, decoded_bytes: detailBytes },
  };
}

async function main() {
  const temp = mkdtempSync(join(tmpdir(), "smokeping-perf-bin-"));
  const bin = join(temp, "smokeping");
  let server = null;
  let browser = null;
  try {
    console.log("[perf] building current Go binary");
    execFileSync("go", ["build", "-o", bin, "./cmd/smokeping"], {
      cwd: repoRoot,
      stdio: "inherit",
      env: { ...process.env, CGO_ENABLED: "0" },
    });
    server = await startServer({
      binary: bin,
      label: "smokeping-perf",
      configFor,
    });
    console.log(`[perf] seeding ${targetCount} targets × ${roundMinutes} rounds`);
    const t0Sec = Math.floor(Date.now() / 60_000) * 60;
    const initial = await sync(server.base, [], { agentToken });
    const assignments = initial.assignments || [];
    const rounds = buildRounds(assignments, { minutes: roundMinutes, t0Sec });
    for (let i = 0; i < rounds.length; i += 500) {
      await sync(server.base, rounds.slice(i, i + 500), { agentToken });
    }
    const keys = assignments.slice(0, 2).map((a) => a.series_key);
    const overviewBatch = assignments.length > 240 ? 48 : 24;
    const overviewChunks = Math.ceil(assignments.length / overviewBatch);
    const payloads = await measurePayloads(server.base, assignments, t0Sec);
    browser = await chromium.launch({
      headless: true,
      executablePath: process.env.PLAYWRIGHT_CHROMIUM_EXECUTABLE || undefined,
    });
    const samples = [];
    for (let i = 0; i < runs; i++) {
      console.log(`[perf] run ${i + 1}/${runs}`);
      samples.push(await runOnce(browser, server.base, keys, overviewChunks));
    }
    const scenarios = {};
    for (const name of Object.keys(samples[0] || {})) {
      scenarios[name] = medianScenario(samples.map((sample) => sample[name]));
    }
    const result = {
      generated_at: new Date().toISOString(),
      dataset: { targets: assignments.length, rounds: roundMinutes },
      runs,
      environment: {
        node: process.version,
        go: execFileSync("go", ["version"], { cwd: repoRoot, encoding: "utf8" }).trim(),
        chromium: await browser.version(),
        chromium_executable: process.env.PLAYWRIGHT_CHROMIUM_EXECUTABLE || "playwright-managed",
        platform: process.platform,
        arch: process.arch,
        cpu: cpus()[0]?.model || "unknown",
        cpu_count: cpus().length,
        cpu_throttle: cpuEnabled ? 4 : 1,
        viewport: "1280x900",
        timezone: "UTC",
        locale: "zh-CN",
        git_commit: execFileSync("git", ["rev-parse", "HEAD"], {
          cwd: repoRoot,
          encoding: "utf8",
        }).trim(),
      },
      payloads,
      scenarios,
      samples,
    };
    writeOutput(result);
    console.log(`[perf] wrote ${join(outDir, "latest.json")}`);
  } finally {
    await browser?.close();
    await server?.cleanup();
    rmSync(temp, { recursive: true, force: true });
  }
}

main().catch((err) => {
  console.error("[perf] failed:", err);
  process.exitCode = 1;
});
