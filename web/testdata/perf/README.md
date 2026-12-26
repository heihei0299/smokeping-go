# 前端性能测量

可复现入口是 `web/scripts/perf/measure.mjs`（`npm run perf:measure`），它使用共享夹具
`web/scripts/lib/smoke-fixture.mjs` 构建当前 Go 二进制、启动临时 SQLite 服务、通过真实
`POST /api/v1/agent/sync` 注入合成数据，再用 Playwright Chromium 驱动页面。

## 环境与命令

- Node 24+/26、Go（`go.mod` 版本）、Playwright Chromium（可用 `PLAYWRIGHT_CHROMIUM_EXECUTABLE` 指定）。
- 默认：40 目标 × 180 个一分钟轮次，5 次运行取数值中位数；视口 1280×900，`zh-CN`、`UTC`。
- CPU 4× 场景通过 CDP `Emulation.setCPUThrottlingRate(4)` 限制；可用 `PERF_CPU=0` 关闭。

```bash
cd web
PLAYWRIGHT_CHROMIUM_EXECUTABLE=/usr/bin/chromium npm run perf:measure
# 1000 目标档（单次、关闭 CPU 限制以缩短执行时间）
PERF_TARGETS=1000 PERF_ROUNDS=180 PERF_RUNS=1 PERF_CPU=0 \
  PERF_OUT=/tmp/smokeping-perf-1000 PLAYWRIGHT_CHROMIUM_EXECUTABLE=/usr/bin/chromium \
  npm run perf:measure
```

环境变量：`PERF_RUNS`（默认 5）、`PERF_TARGETS`（默认 40）、`PERF_ROUNDS`（默认 180）、
`PERF_CPU=0|4`（默认启用 4× CPU 场景）、`PERF_OUT`（默认 `web/testdata/perf/`）。

## 场景与指标

- `overview_cold`：新上下文冷加载 `/`，首个 `.uplot canvas` 的 `performance.now()`；等待 2 个 graph 请求（40 目标时为两个 24-series 批次）完成。
- `overview_warm`：同一上下文新页面加载 `/`，利用浏览器静态资源缓存。
- `overview_switch`：暖页面点击 `24h` 范围按钮，统计点击到两个 graph 响应完成并经过两帧的时间与 `canvas_added`（应为 0）。
- `detail_stack`：冷加载 `/target/t01?probe=icmp`，首图时间、四档堆叠就绪时间。
- `detail_quick`：详情从 6h 快捷范围切到 24h，统计切换时间与 `canvas_added`（应为 0）。
- `compare`：`/compare` 携带两个 `series_key` 冷加载。
- `*_cpu4`：同场景在 4× CPU 下运行；记录 `longtask` 的 TBT（`Σ max(0, duration-50)`）。
- 每个场景同时记录 resource timing 中的 `/api/v1/targets` 起始时间、graph 请求数、graph 解码字节数、传输字节数、JS 堆与 `canvas_added`。
- 额外 API payload probe：直接请求 24-series/24h `compact=1` graph 与详情四档，记录解码与 gzip-9 字节数。

`latest.json` 保存环境（Node/Go/Chromium/CPU/视口/git HEAD）、原始每次样本与中位数；`REPORT.md` 为可读摘要。
每次运行会覆盖 `latest.json`/`REPORT.md`，如需保留基线请复制为带日期与目标数的文件。
`1000-targets.json` 保留了 `PERF_TARGETS=1000 PERF_ROUNDS=180 PERF_RUNS=1 PERF_CPU=0` 的原始样本。

## 当前 40 目标 × 180 轮结果（5 次中位数）

| 场景 | 首图/切换 ms | targets 起始 ms | graph 请求 | graph 解码 B | TBT ms | canvas added |
|---|---:|---:|---:|---:|---:|---:|
| overview_cold | 324.4 | 21.2 | 2 | 1,162,986 | 20 | 18 |
| overview_warm | 330 | 16.8 | 2 | 1,162,986 | 13 | 18 |
| overview_switch | 194 | — | 4 | — | 0 | 0 |
| overview_cold_cpu4 | 919.7 | 45.4 | 2 | — | 185 | 18 |
| detail_stack | 240.7 | — | 4 | 116,965 | 0 | 4 |
| detail_stack_cpu4 | 635.8 | — | 4 | — | 103 | 4 |
| detail_quick | 169 | — | 6 | — | 0 | 0 |
| compare | 175.4 | 14 | 1 | 40,672 | 0 | 1 |
| compare_cpu4 | 648.3 | 51.4 | 1 | — | 49 | 1 |

API payload probe：compare 24-series/24h `compact=1` 解码 607,032 B / gzip-9 36,256 B；
详情堆叠四档解码 99,608 B（P2-3 目标 ≤700,000 / ≤75,000 / ≤160,000，已满足，未触发空桶裁剪）。

## 1000 目标档实测（单次，`PERF_CPU=0`）

1000 目标 × 180 轮：`overview_cold` 首图 1599.5 ms、`overview_warm` 1017.2 ms、
24h 切换 1280 ms；graph 请求 21 个（48-series 批次；原 24-series 批次为 42），
总 graph 解码约 29.1 MB（`fields=overlay` 投影；未投影 compact 响应约 42.3 MB）；
详情/对比不变（4 / 1 个 graph 请求）。

## 解释与限制

- 合成轮次数值高度规律，gzip 率偏乐观；本机回环无 WAN RTT，不能代表真实网络绝对耗时。
- 首次测量包含模块解析和数据构造，暖测量仍重新拉取 graph（`/api/v1/graph` 响应不带缓存头）；`fields=overlay` 与 `compact=1` 是当前前端的默认请求模式。
- 仅覆盖 1280×900、DPR=1、无 GPU 限制；DPR=2、移动端、真实网络、滚动到底部全部 mini 图的创建成本未纳入墙钟门槛。
- 4× CPU TBT 为单次运行中每个场景的采样，跨运行取中位数；不以其绝对值承诺生产设备结果。
