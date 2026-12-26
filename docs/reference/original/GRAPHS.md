# 原版三类图表与 Go 版实现对照

原版 SmokePing 2.9.0（`lib/Smokeping.pm` 与 `lib/Smokeping/Graphs.pm`）用 RRDtool 生成三类图。图表含义见官方文档 [Reading the Graphs](https://oss.oetiker.ch/smokeping/doc/reading.en.html) 与 [SmokePing::Graphs](https://oss.oetiker.ch/smokeping/lib/Smokeping::Graphs.en.html)。

本目录保存从官网取回的参考图：

| 文件 | 内容 |
|---|---|
| `demo.png` | 官网首页演示截图 |
| `reading_overview.png` | 官方文档 Overview 示例图 |
| `reading_detail.png` | 官方文档 Detail 示例图 |
| `reading_multihost.png` | 官方文档 Multihost 示例图 |

## 1. Detail graph（单目标详情）

原版要素与 Go 版对应位置：

| 原版要素 | Go 版实现 |
|---|---|
| 中位 RTT 折线，颜色 `#202020` | `internal/web/static/app.js` 的 detail 图，series 1；暗色主题改用 `#e5e7eb` |
| smoke：每个排序后的 ping 样本形成多层灰色带（`smokecol`，层数 = 每轮样本数） | 数据只保存每轮的 min/median/avg/max/stddev，没有逐样本序列；改用 `[min, max]` 浅灰带近似 |
| 可选 `loss_background: yes` 的整幅丢包底色 | 未实现（原版默认关闭） |
| 丢包标记：在每个丢包时刻、中位线高度绘制彩色小块，阈值正比于每轮样本数（默认颜色 `#26ff00 / #00b8ff / #0059ff / #7e00ff / #ff00ff / #ff5500 / #ff0000 / #a00000`） | detail 图 uPlot draw 插件按丢包率阈值着色（0 / ≤1% / ≤5% / ≤10% / ≤25% / ≤50% / <100% / 100%），在中位线上绘制 6px 方块 |
| 图例：`median rtt: avg max min now sd am/s` 与 `packet loss: avg max min now` | `#chart-stats` 统计行，口径一致（`am/s` = 平均中位 / 平均标准差） |
| 可选 uptime 背景、`loss_colors` / `uptime_colors` 自定义表 | 未实现 |
| Navigator 模式（框选/输入时间范围放大） | uPlot 拖拽缩放 x 轴，双击重置到当前范围；时间范围按钮为 1h/3h/24h/7d/30d/1y |

实现：`internal/web/static/app.js` 的 `buildRows`、`lossTicksPlugin`、`initDetail`；页面 `target.html`。

## 2. Overview graph（总览小图）

| 原版要素 | Go 版实现 |
|---|---|
| 每个目标一张小图，主/从节点多线叠加 | 首页每个目标卡片内嵌一张迷你图，叠加该目标所有探测系列 |
| 中位线 + `median ± stddev/2` 深色带（线色 + alpha `0x30`） | 相同：`sdBand` 生成上下界，uPlot `bands` 填充 `color + "30"` |
| 图例 `av md / av ls / av sd / am-as` | 图下方 HTML 图例，数值来自 `/api/v1/graph` 的 `stats` |
| 默认时间范围由 `Presentation.overview.range` 配置 | 固定 24 小时、步长 10 分钟 |

实现：`initMinis`、`buildOverlay`；页面 `index.html`。

## 3. Multihost graph（多主机对比）

| 原版要素 | Go 版实现 |
|---|---|
| `targets` 指向多个目标，一次叠加多条中位线，颜色取 `Presentation.multihost.colors` | `/compare` 页面勾选最多 24 个系列，叠加 8 色循环调色板 |
| 中位线 + `± stddev/2` 带、图例统计同 Overview | 相同 |
| 对数纵轴、任选时间范围的 navigator 模式 | 未实现对数轴；保留 6 档时间范围与框选缩放 |

实现：`initCompare`；页面 `compare.html`，后端 `handleCompare` 与 `GET /api/v1/graph`。

## 数据口径差异

- 原版 `stddev` 由一个 RRA 槽内所有 ping 样本的总体标准差算出；Go 版保存每轮样本标准差，聚合时取该时间桶内有效轮次的平均值（`rollup_5m/1h.stddev_sum_us / valid_rounds`）。
- `av md`、`av ls` 为桶值的算术平均（每个有数据的桶权重相同），`am/as = av md / av sd`。
- 原版基于 RRDtool 的 AVERAGE/MAX/MIN/LAST 聚合；Go 版聚合表保留 min/max/加权平均/中位/标准差，查询时按所选步长合并。
