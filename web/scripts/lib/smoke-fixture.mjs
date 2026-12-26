// Shared smoke-test fixture: build/start a Go server, seed rounds through the
// real agent sync API, and generate the deterministic parity data set.
// Used by chart-parity capture, the Playwright webServer and the perf harness.

import { spawn } from "node:child_process";
import { mkdtempSync, rmSync, writeFileSync } from "node:fs";
import { createServer } from "node:net";
import { tmpdir } from "node:os";
import { join } from "node:path";
import { setTimeout as sleep } from "node:timers/promises";

export function freePort() {
  return new Promise((resolve, reject) => {
    const srv = createServer();
    srv.on("error", reject);
    srv.listen(0, "127.0.0.1", () => {
      const port = srv.address().port;
      srv.close(() => resolve(port));
    });
  });
}

export async function sync(base, results, options = {}) {
  const {
    agentToken,
    agentId = "edge1",
    retries = 5,
  } = options;
  if (!agentToken) throw new Error("sync requires agentToken");
  const res = await fetch(`${base}/api/v1/agent/sync`, {
    method: "POST",
    headers: {
      "Content-Type": "application/json",
      Authorization: `Bearer ${agentToken}`,
    },
    body: JSON.stringify({ protocol: 1, agent_id: agentId, results }),
  });
  if (res.status === 429 && retries > 0) {
    const raw = res.headers.get("retry-after");
    const waitSec = Math.max(1, Math.ceil(Number(raw) || 1));
    await sleep(waitSec * 1000 + 250);
    return sync(base, results, { ...options, retries: retries - 1 });
  }
  const text = await res.text();
  if (!res.ok) throw new Error(`agent sync failed: HTTP ${res.status} ${text}`);
  return JSON.parse(text);
}

function sortedPings(values) {
  return values.slice().sort((a, b) => a - b);
}

// 30 hours of one-minute rounds by default. The exact formulas are shared by
// chart parity and the perf harness so chart shapes stay reproducible.
export function buildRounds(assignments, options = {}) {
  const {
    t0Sec = Math.floor(Date.now() / 60_000) * 60,
    minutes = 1800,
  } = options;
  const rounds = [];
  const baseUS = {
    alpha: 40_000,
    beta: { icmp: 26_000, tcp: 45_000 },
    gappy: 18_000,
    lossy: 20_000,
  };
  const baseFor = (a) => {
    if (typeof baseUS[a.target_id] === "number") return baseUS[a.target_id];
    if (baseUS[a.target_id]?.[a.probe_name] != null) {
      return baseUS[a.target_id][a.probe_name];
    }
    // Perf datasets have generated target ids; derive a stable probe rate.
    let h = 2166136261;
    for (const ch of `${a.target_id}/${a.probe_name}`) {
      h ^= ch.charCodeAt(0);
      h = Math.imul(h, 16777619);
    }
    return 20_000 + (Math.abs(h) % 30_000) + (a.probe_name === "tcp" ? 8_000 : 0);
  };

  for (let idx = 0; idx < assignments.length; idx++) {
    const a = assignments[idx];
    if (a.target_id === "empty") continue;
    const sent = Math.max(1, Number(a.probe.samples || 5));
    for (let offset = 1; offset <= minutes; offset++) {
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

export async function seed(base, assignments, options = {}) {
  const rounds = options.rounds || buildRounds(assignments, options);
  const batchSize = options.batchSize || 500;
  for (let i = 0; i < rounds.length; i += batchSize) {
    await sync(base, rounds.slice(i, i + batchSize), options);
  }
  return rounds;
}

// startServer writes a config function result into a temporary data dir,
// starts the binary, waits for /readyz, and returns a cleanup function that
// terminates the child and removes the temporary directory.
export async function startServer(options) {
  const {
    binary,
    configFor,
    label = "smokeping-smoke",
    logLevel = "warn",
    workRoot,
  } = options;
  if (!configFor) throw new Error("startServer requires configFor");
  const dir = mkdtempSync(join(workRoot || tmpdir(), `${label}-`));
  const dataDir = join(dir, "data");
  const port = await freePort();
  const cfgPath = join(dir, "config.yaml");
  writeFileSync(cfgPath, configFor({ port, dataDir, dir }), { mode: 0o600 });
  const base = `http://127.0.0.1:${port}`;
  let logs = "";
  const child = spawn(binary, ["serve", "--config", cfgPath, "--log-level", logLevel], {
    cwd: dir,
    stdio: ["ignore", "pipe", "pipe"],
  });
  child.stdout.on("data", (chunk) => (logs += chunk));
  child.stderr.on("data", (chunk) => (logs += chunk));

  let cleaned = false;
  const cleanup = async () => {
    if (cleaned) return;
    cleaned = true;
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
      if (res.ok) {
        return { base, port, dir, dataDir, logs: () => logs, cleanup };
      }
    } catch {
      // still starting
    }
    if (child.exitCode !== null) {
      await cleanup();
      throw new Error(`[${label}] server exited early: ${logs}`);
    }
    await sleep(150);
  }
  await cleanup();
  throw new Error(`[${label}] timed out waiting for server: ${logs}`);
}
