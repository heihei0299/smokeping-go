// Playwright webServer entry: builds the real Go binary, starts it against a
// temporary SQLite data directory, and seeds synthetic rounds through the
// agent sync API. No production seed command or test-only endpoint is added.
import { execFileSync, spawn } from "node:child_process";
import { mkdtempSync, rmSync, writeFileSync } from "node:fs";
import { createServer as createHttpServer, request as httpRequest } from "node:http";
import { createServer as createNetServer } from "node:net";
import { tmpdir } from "node:os";
import { dirname, join, resolve } from "node:path";
import { fileURLToPath } from "node:url";
import { setTimeout as sleep } from "node:timers/promises";

const here = dirname(fileURLToPath(import.meta.url));
const repoRoot = resolve(here, "../../..");
const port = Number(process.env.E2E_PORT || 18080);
const base = `http://127.0.0.1:${port}`;
const upstreamPort = await freePort();
const upstreamBase = `http://127.0.0.1:${upstreamPort}`;
const agentToken = "e2e-agent-token-1234567890";
const tempDir = mkdtempSync(join(tmpdir(), "smokeping-go-e2e-"));
const binPath = join(tempDir, "smokeping");
const cfgPath = join(tempDir, "config.yaml");
const dataDir = join(tempDir, "data");

function freePort() {
  return new Promise((resolve, reject) => {
    const srv = createNetServer();
    srv.on("error", reject);
    srv.listen(0, "127.0.0.1", () => {
      const assigned = srv.address().port;
      srv.close(() => resolve(assigned));
    });
  });
}

console.log(`[e2e] building smokeeping-go binary in ${tempDir}`);
execFileSync("go", ["build", "-o", binPath, "./cmd/smokeping"], {
  cwd: repoRoot,
  stdio: "inherit",
});

const config = `server:
  listen: "127.0.0.1:${upstreamPort}"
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
  - id: alpha
    title: Alpha
    group: Lab
    host: 192.0.2.1
    agent: edge1
    probes: [icmp]
  - id: beta
    title: Beta
    group: Lab
    host: 192.0.2.2
    agent: edge1
    probes: [icmp, tcp]
  - id: empty
    title: Empty Data
    group: Empty
    host: 192.0.2.3
    agent: edge1
    probes: [icmp]
`;
writeFileSync(cfgPath, config, { mode: 0o600 });

let stopping = false;
let exitCode = 0;
let proxyServer = null;

async function cleanup() {
  if (stopping) return;
  stopping = true;
  try {
    child.kill("SIGTERM");
  } catch {
    // process may already have exited
  }
  try {
    proxyServer?.close();
  } catch {
    // proxy may not be listening yet
  }
  await sleep(300);
  try {
    child.kill("SIGKILL");
  } catch {
    // already gone
  }
  try {
    rmSync(tempDir, { recursive: true, force: true });
  } catch {
    // best effort cleanup
  }
}

const child = spawn(binPath, ["serve", "--config", cfgPath, "--log-level", "warn"], {
  cwd: tempDir,
  stdio: ["ignore", "inherit", "inherit"],
});

child.on("exit", (code, signal) => {
  if (stopping) return;
  console.error(`[e2e] server exited unexpectedly code=${code} signal=${signal}`);
  process.exit(1);
});

process.on("SIGTERM", async () => {
  await cleanup();
  process.exit(exitCode);
});
process.on("SIGINT", async () => {
  await cleanup();
  process.exit(exitCode);
});
process.on("exit", () => {
  if (!stopping) {
    try {
      child.kill("SIGKILL");
    } catch {
      // ignore
    }
    try {
      rmSync(tempDir, { recursive: true, force: true });
    } catch {
      // ignore
    }
  }
});

async function waitReady() {
  const deadline = Date.now() + 30_000;
  while (Date.now() < deadline) {
    try {
      const res = await fetch(`${upstreamBase}/readyz`);
      if (res.ok) return;
    } catch {
      // server still starting
    }
    await sleep(150);
  }
  throw new Error("timed out waiting for /readyz");
}

async function sync(results) {
  const res = await fetch(`${upstreamBase}/api/v1/agent/sync`, {
    method: "POST",
    headers: {
      "Content-Type": "application/json",
      Authorization: `Bearer ${agentToken}`,
    },
    body: JSON.stringify({ protocol: 1, agent_id: "edge1", results }),
  });
  const text = await res.text();
  if (!res.ok) throw new Error(`agent sync failed: HTTP ${res.status} ${text}`);
  return JSON.parse(text);
}

function buildRounds(assignments) {
  const nowMinute = Math.floor(Date.now() / 60_000) * 60;
  const rounds = [];
  for (const a of assignments) {
    if (a.target_id === "empty") continue;
    const sent = Math.max(1, Number(a.probe?.samples || 5));
    for (let i = 179; i >= 0; i--) {
      const t = nowMinute - i * 60;
      const lost = i % 23 === 0 ? 1 : 0;
      const received = sent - lost;
      const baseUs = 18_000 + ((i * 37) % 12_000) + (a.probe_name === "tcp" ? 4000 : 0);
      const pings = Array.from({ length: received }, (_v, j) => baseUs + j * 900 + ((i * 7 + j) % 500));
      const median = pings.length ? pings[Math.floor(pings.length / 2)] : 0;
      const avg = pings.length ? Math.round(pings.reduce((sum, v) => sum + v, 0) / pings.length) : 0;
      rounds.push({
        series_key: a.series_key,
        scheduled_at: new Date(t * 1000).toISOString(),
        sent,
        received,
        rtt_min_us: pings.length ? pings[0] : 0,
        rtt_median_us: median,
        rtt_avg_us: avg,
        rtt_max_us: pings.length ? pings[pings.length - 1] : 0,
        rtt_stddev_us: pings.length ? 500 : 0,
        duration_ms: 5,
        resolved_addr: "192.0.2.1",
        resolved_set: ["192.0.2.1"],
        pings_us: pings,
      });
    }
  }
  return rounds;
}

try {
  await waitReady();
  const initial = await sync([]);
  const rounds = buildRounds(initial.assignments || []);
  for (let i = 0; i < rounds.length; i += 400) {
    await sync(rounds.slice(i, i + 400));
  }
  const check = await fetch(`${upstreamBase}/api/v1/targets`);
  if (!check.ok) throw new Error(`targets check failed: HTTP ${check.status}`);
  const payload = await check.json();
  const alpha = (payload.targets || []).find((t) => t.id === "alpha");
  if (!alpha || !alpha.series?.some((s) => s.has_data)) {
    throw new Error("seed rounds were not visible through /api/v1/targets");
  }
  proxyServer = createHttpServer((req, res) => {
    const upstream = httpRequest(
      {
        hostname: "127.0.0.1",
        port: upstreamPort,
        method: req.method,
        path: req.url,
        headers: req.headers,
      },
      (up) => {
        res.writeHead(up.statusCode || 502, up.headers);
        up.pipe(res);
      },
    );
    upstream.on("error", () => {
      if (!res.headersSent) res.writeHead(502, { "Content-Type": "text/plain" });
      res.end("bad gateway");
    });
    req.pipe(upstream);
  });
  await new Promise((resolve, reject) => {
    proxyServer.once("error", reject);
    proxyServer.listen(port, "127.0.0.1", resolve);
  });
  console.log(`[e2e] seeded ${rounds.length} rounds; server ready at ${base}`);
} catch (err) {
  console.error("[e2e] startup failed:", err);
  exitCode = 1;
  await cleanup();
  process.exit(1);
}

// Keep the webServer process alive until Playwright terminates it.
setInterval(() => {}, 1 << 30);
