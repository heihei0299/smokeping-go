# 前端重写基线（E0）与对照

基线日期：2026-12-26
旧实现基线提交：`c575cb8`（`internal/web/static/app.js` + `jstest/app.test.cjs`）
新实现：Go 页面壳 + `web/src`（Preact 11 / TypeScript / Vite 8 / uPlot 1.6.32）

全量折线图对照（原版 `c575cb8` vs 当前实现，50 个场景、110 对图表，像素一致 110/110）见 [chart-parity/REPORT.md](../chart-parity/REPORT.md)。

## 1. 页面与 URL 参数矩阵

| 页面 | 路由 | 关键查询参数 | 初始行为 |
|---|---|---|---|
| 总览 | `/` | `range`（`1h/3h/6h/24h/7d/1w/30d/1y`）、`start`、`end`（优先于 `range`） | 每个目标一张迷你图；小图按 24 系列分批请求 `uptime=0&smoke=0`；首屏外懒渲染 |
| 目标详情 | `/target/{id}` | `probe`、`range`、`start`、`end` | `probe` 无效/目标不存在 → 404；`start/end` 有效 → Navigator 单图；`range` 有效 → 单张快捷图；否则按 `presentation.detail.ranges` 堆叠 |
| 多主机对比 | `/compare` | 重复或逗号分隔 `series_key`、`range`、`start`、`end` | 未选系列不显示图；最多 24 个有效系列；`start/end` 有效 → Navigator；否则 `range`（默认 `24h`） |

详情页快捷按钮：`3h | 6h | 24h | 1w | 30d`；再次点击当前按钮清除 `range/start/end` 并回到配置时间档堆叠。
对比页按钮：`1h | 3h | 6h | 24h | 1w | 30d | 1y`。
时间文本支持 epoch 秒、`YYYY-MM-DD HH:MM[:SS]`、`YYYY-MM-DD`、`now`（浏览器本地时区）；`end` 超过当前时间截到当前时间。

## 2. Fixtures（`web/testdata/fixtures/`）

| 文件 | 覆盖 |
|---|---|
| `graph-normal.json` | 正常多桶数据、smoke_us、uptime_s、图例统计 |
| `graph-empty.json` | 无点、无 loss 数据、空图例统计 |
| `graph-all-loss.json` | 全丢包、无中位值、整窗 100% 丢包 |
| `graph-single-loss.json` | 单点丢包与 100% 丢包桶 |
| `graph-empty-bucket.json` | 缺失桶 → `buildDetailRows` 插入 null gap |
| `graph-mixed-interval.json` | `step_seconds=60`、`interval_seconds=300`，不应产生假缺口 |
| `graph-retired.json` | 已下线系列 `samples=0`，按 `smoke_us` 长度推断样本数 |
| `target-detail.json` | `GET /api/v1/targets/{id}` 响应：目标、状态、告警、detail_ranges |
| `graph-error.json` | API 错误响应 `{error}`，覆盖前端错误文案 |

## 3. 截图与指标

截图由旧提交工作树与当前构建分别生成（Chromium headless，1280×900，fullPage）：

- `legacy-*.png` / `new-*.png`：`overview-3h|24h|30d`、`target-stack`、`target-3h|24h|30d`、`target-empty`、`compare-3h|24h|30d`
- `legacy-metrics.json` / `new-metrics.json`：每个页面的图表出现耗时、canvas 数量/尺寸、图例与消息文本、Graph API 的 `step_seconds` / `samples` / 点数
- 对照结果：11 个场景的 uPlot 实例与 canvas 数量一致（总览 3 张、详情堆叠 4 档、快捷/对比 1 张、无数据 0 张）；图例文本与关键字段一致；仅数据时间戳与抓取时刻导致数值差异。
- 无数据：`/target/empty` 呈现 4 个无数据时间档文案与空数据表，不创建 uPlot canvas。

## 4. 纯函数与旧测试迁移清单

| 旧 `app.js` 函数 | 新位置 | 旧测试覆盖 |
|---|---|---|
| `parseTimeInput`、`parseRangeParams`、`formatTimeInput`、`rrdTickLabel` | `web/src/lib/time.ts` | 全部迁入 `web/src/lib/core.test.ts` |
| `formatSecondsSI`、`displayLossRange` | `web/src/lib/format.ts` | 同上 |
| `lossPalette`、`customLossPalette`、`lossBinAt`、`lossColorAt`、`lossLegendBins`、`lcback`、`normalizeHexColor`、`lossBackgroundColor`、`uptimePalette`、`uptimeBinAt`、`smokeColor` | `web/src/lib/colors.ts` | 同上 |
| `popStddev`、`statsOf`、`detailUpperLimits`、`navigatorUpper`、`detailMaxMedian`、`logLowerLimit` | `web/src/lib/stats.ts` | 同上 |
| `buildDetailRows`、`smokeFallbackRuns`、`detailSource`、`fitChartWidth`、`overviewLabels`、`seriesLabel`、`detailLegendModel`、`detailTableModel` | `web/src/lib/detail.ts` | 同上 + fixture 测试 |
| `buildOverlay`、图例格式化、`overviewLabels` | `web/src/lib/overlay.ts`、`web/src/charts/createChart.ts` | `core.test.ts` 的 overlay 测试迁入 `buildOverlayPlot` |
| `loadPresentation` | `web/src/lib/presentation.ts` | 组件测试 + Go `data-presentation` 测试 |
| 详情绘图层（smoke/loss/uptime/nodata/median band/findmax） | `web/src/charts/detailDraw.ts`、`web/src/lib/detail.ts` | `web/src/charts/detailDraw.test.ts` + `fixtures.test.ts` + `components.test.tsx` |
| `initDetail` / `initMinis` / `initCompare` | `web/src/pages/*.tsx` + `web/src/components/*.tsx` | Vitest 组件/生命周期 + Playwright 关键流程 |

测试数量：旧 32 个 Node 用例全部有 Vitest 对应断言；新增 API 客户端（含图数据 TTL 缓存与 in-flight 去重、`fields=overlay` 查询）、畸形数据、fixture、组件 DOM、绘图分层、暗色偏好缓存与图表生命周期（20 次切换销毁重建）、异步图表加载器测试，共 87 个 Vitest 用例。Playwright 6 个场景覆盖总览范围切换、详情堆叠/快捷范围/Navigator、对比增删重绘、无数据/接口错误、无效时间输入报错、逗号分隔/重复/无效 `series_key` 的对比选择解析。

## 5. 资源体积（gzip -9）

| 页面 | 旧 JS gzip | 新 JS gzip | 差值 |
|---|---:|---:|---:|
| 总览 | 45,030 B（app.js + uPlot IIFE） | 41,090 B | -3,940 B |
| 详情 | 45,030 B | 43,437 B | -1,593 B |
| 对比 | 45,030 B | 40,859 B | -4,171 B |

CSS：旧 `app.css + uPlot.min.css` 15,519 B（gzip 3,895 B）；新 `app.css + Vite 共享 CSS` 15,306 B（gzip 3,823 B）。均未超过 E0 基线 +20 KB JS gzip 门槛。

## 6. 首次图表出现耗时（本机回环，单次/重复采样，ms）

| 场景 | 旧实现 | 新实现 |
|---|---:|---:|
| 总览 24h（复用浏览器缓存后） | 110–139 | 147–209 |
| 详情堆叠 4 档 | 181–323 | 209–246 |
| 详情快捷 3h（直接打开） | 124–155 | 138–251 |
| 对比 24h | 120–146 | 108–140 |
| 详情快捷点击 3h（堆叠→单图） | 103–148 | 190–203 |
| 详情快捷点击 24h | 133–135 | 152–167 |
| 对比点击 3h | 100–114 | 115–125 |

说明：新实现新增 `/api/v1/targets`（或单目标）接口与客户端渲染，并保留页面壳/状态二次渲染；详情快捷切换在本地采样中比旧直接 DOM 更新慢约 40–100 ms（未达到“≤+10%”目标），但所有场景均在 250 ms 内且 JS 体积更小。后续如需严格达标，可把堆叠图保留为隐藏实例或减少快捷切换时的整页 state 重渲染。

## 7. 复现命令

```bash
# 旧实现（提交 c575cb8）
git worktree add --detach /tmp/smokeping-legacy c575cb8
(cd /tmp/smokeping-legacy && go build -o /tmp/smokeping-legacy/smokeping-legacy ./cmd/smokeping)

# 新实现
go build -o /tmp/smokeping-new ./cmd/smokeping

# 截图与指标：E0 阶段一次性人工采样（启动临时 SQLite、通过 POST /api/v1/agent/sync
# 注入 540 轮合成数据后用 Chromium 截取 11 个场景）。仓库未保留该一次性采样脚本；
# 日常回归使用 web 的 Vitest 与 Playwright，图表对照使用 scripts/chart-parity。
```

生产二进制不含 seed 接口；浏览器回归由 `web/test/e2e/start-server.mjs` 使用临时 Go 二进制与临时 SQLite 完成。
