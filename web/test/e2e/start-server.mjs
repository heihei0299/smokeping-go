// Playwright webServer entry: builds the real Go binary, starts it against a
// temporary SQLite data directory, seeds synthetic rounds through the agent
// sync API, then exposes it through the configured public port.
import { execFileSync } from "node:child_process";
import { createServer as createHttpServer, request as httpRequest } from "node:http";
import { mkdtempSync, rmSync } from "node:fs";
import { tmpdir } from "node:os";
import { dirname, join, resolve } from "node:path";
import { fileURLToPath } from "node:url";
import { setTimeout as sleep } from "node:timers/promises";
import {
  buildRounds,
  startServer,
  sync,
} from "../../scripts/lib/smoke-fixture.mjs";

const here = dirname(fileURLToPath(import.meta.url));
const repoRoot = resolve(here, "../../..");
const port = Number(process.env.E2E_PORT || 18080);
const base = `http://127.0.0.1:${port}`;
const agentToken = "e2e-agent-token-1234567890";
const tempDir = mkdtempSync(join(tmpdir(), "smokeping-go-e2e-"));
const binPath = join(tempDir, "smokeping");

function configFor({ port: upstreamPort, dataDir }) {
  return `server:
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
}

let stopping = false;
let exitCode = 0;
let upstream = null;
let proxyServer = null;

async function cleanup() {
  if (stopping) return;
  stopping = true;
  try {
    proxyServer?.close();
  } catch {
    // proxy may not be listening yet
  }
  try {
    await upstream?.cleanup();
  } catch {
    // best effort cleanup
  }
  await sleep(300);
  try {
    rmSync(tempDir, { recursive: true, force: true });
  } catch {
    // best effort cleanup
  }
}

process.on("SIGTERM", async () => {
  await cleanup();
  process.exit(exitCode);
});
process.on("SIGINT", async () => {
  await cleanup();
  process.exit(exitCode);
});
process.on("exit", () => {
  try {
    rmSync(tempDir, { recursive: true, force: true });
  } catch {
    // ignore
  }
});

console.log(`[e2e] building smokeeping-go binary in ${tempDir}`);
execFileSync("go", ["build", "-o", binPath, "./cmd/smokeping"], {
  cwd: repoRoot,
  stdio: "inherit",
});

try {
  upstream = await startServer({
    binary: binPath,
    label: "smokeping-go-e2e",
    configFor,
  });
  const initial = await sync(upstream.base, [], { agentToken });
  const rounds = buildRounds(initial.assignments || [], { minutes: 180 });
  for (let i = 0; i < rounds.length; i += 400) {
    await sync(upstream.base, rounds.slice(i, i + 400), { agentToken });
  }
  const check = await fetch(`${upstream.base}/api/v1/targets`);
  if (!check.ok) throw new Error(`targets check failed: HTTP ${check.status}`);
  const payload = await check.json();
  const alpha = (payload.targets || []).find((t) => t.id === "alpha");
  if (!alpha || !alpha.series?.some((s) => s.has_data)) {
    throw new Error("seed rounds were not visible through /api/v1/targets");
  }
  proxyServer = createHttpServer((req, res) => {
    const proxied = httpRequest(
      {
        hostname: "127.0.0.1",
        port: upstream.port,
        method: req.method,
        path: req.url,
        headers: req.headers,
      },
      (up) => {
        res.writeHead(up.statusCode || 502, up.headers);
        up.pipe(res);
      },
    );
    proxied.on("error", () => {
      if (!res.headersSent) res.writeHead(502, { "Content-Type": "text/plain" });
      res.end("bad gateway");
    });
    req.pipe(proxied);
  });
  await new Promise((resolveListen, reject) => {
    proxyServer.once("error", reject);
    proxyServer.listen(port, "127.0.0.1", resolveListen);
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
