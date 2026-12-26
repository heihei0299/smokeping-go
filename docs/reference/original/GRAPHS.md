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
| 中位 RTT 折线 `#202020`，其上按丢包分档叠加彩色 `AREA/STACK` 带（0 丢包 `#26ff00` 绿） | `internal/web/static/app.js` 的 detail 图：uPlot 画中位线，`medianSmokePlugin` 沿中位线按每点丢包分档绘制 3px 彩色轨迹（0 丢包绿色）；暗色主题底色改用 `#e5e7eb` |
| smoke：每个排序后的 ping 样本形成多层灰色带（`smokecol`，层数 = 每轮样本数） | 数据只保存每轮的 min/median/avg/max/stddev，没有逐样本序列；改用 `[min, max]` 浅灰带近似 |
| 可选 `loss_background: yes` 的整幅丢包底色 | 未实现（原版默认关闭） |
| 丢包分档按每轮丢包个数：`0, per01, per05, per10, per25, per50, p-1, p`，其中 `p` = 探测每轮样本数、`perNN = max(int(NN%·p), 下限)`；默认颜色 `#26ff00 / #00b8ff / #0059ff / #7e00ff / #ff00ff / #ff5500 / #ff0000 / #a00000` | `lossPalette(samples)` 按上游公式生成键与颜色（重复键按上游哈希覆盖语义，例如 `p=5` 时 4 个丢包为 `#ff0000`、5 个为 `#a00000`）；每点取桶内每轮平均丢包数 `loss_pct/100 × samples` 落入对应档位。`samples` 由 `/api/v1/series` 与 `/api/v1/graph` 返回 |
| 图例：`median rtt: avg max min now sd am/s` 与 `packet loss: avg max min now`；`sd` 为所选区间 median 序列的总体标准差（`get_stddev`），`am/s = 平均中位 / sd` | `#chart-stats` 统计行；`sd` 用 `popStddev(median)`，`am/s = avg(median) / sd`（`sd=0` 时显示 `—`） |
| 可选 uptime 背景、`loss_colors` / `uptime_colors` 自定义表 | 未实现 |
| Navigator 模式（框选/输入时间范围放大） | uPlot 拖拽缩放 x 轴，双击重置到当前范围；时间范围按钮为 1h/3h/24h/7d/30d/1y |

实现：`internal/web/static/app.js` 的 `buildRows`、`lossPalette`、`medianSmokePlugin`、`popStddev`、`initDetail`；页面 `target.html`；接口 `GET /api/v1/series`。

## 2. Overview graph（总览小图）

| 原版要素 | Go 版实现 |
|---|---|
| 每个目标一张小图，主/从节点多线叠加 | 首页每个目标卡片内嵌一张迷你图，叠加该目标所有探测系列 |
| 中位线 + `median ± stddev/2` 深色带（线色 + alpha `0x30`） | 相同：`sdBand` 生成上下界，uPlot `bands` 填充 `color + "30"` |
| 图例 `av md / av ls / sd / am-as`（`sd` = median 序列总体标准差；`am-as = av md / av sd`，`av sd` = 各点 stddev 平均） | 图下方 HTML 图例，数值来自 `/api/v1/graph` 的 `stats`（`median_sd_ms`、`av_md_ms`、`av_ls_pct`、`am_as`；`av_sd_ms` 仍用于 `am_as` 计算） |
| 默认时间范围由 `Presentation.overview.range` 配置 | 固定 24 小时；步长由 `/api/v1/graph` 按保留期自动选择（不再固定 10 分钟） |

实现：`initMinis`、`buildOverlay`；页面 `index.html`。

## 3. Multihost graph（多主机对比）

| 原版要素 | Go 版实现 |
|---|---|
| `targets` 指向多个目标，一次叠加多条中位线，颜色取 `Presentation.multihost.colors` | `/compare` 页面勾选最多 24 个系列，叠加 8 色循环调色板 |
| 中位线 + `± stddev/2` 带、图例统计同 Overview | 相同 |
| 对数纵轴、任选时间范围的 navigator 模式 | 未实现对数轴；保留 6 档时间范围与框选缩放 |

实现：`initCompare`；页面 `compare.html`，后端 `handleCompare` 与 `GET /api/v1/graph`。

## 数据口径差异

- 每轮 `stddev`（`av sd` 的来源）：Go 版保存每轮样本的总体标准差，聚合时取该时间桶内有效轮次的平均值（`rollup_5m/1h.stddev_sum_us / valid_rounds`），且只统计成功样本；原版 `Smokeping::calc_stddev` 把丢失的 ping 以 0 计入均值/方差。有丢包的桶上 Go 版 `av sd` 与 `±sd/2` 带会略小于原版（未改探测端算法）。
- 图例 `sd`（detail 的 `sd`、overview/multihost 的 `sd`）均按原版 `Smokeping::RRDhelpers::get_stddev` 计算：所选区间 median 序列（忽略缺失）的总体标准差。
- detail 的 `am/s = 平均中位 / sd`；overview/multihost 的 `am/as = av md / av sd`（`av sd` = 各点 stddev 平均，同原版 `avmed/avsd`）。
- `av md`、`av ls` 为桶值的算术平均（每个有数据的桶权重相同）。
- 原版基于 RRDtool 的 AVERAGE/MAX/MIN/LAST 聚合；Go 版聚合表保留 min/max/加权平均/中位/标准差，查询时按所选步长合并。
- 从 v2 及更早 schema 升级的 5 分钟/1 小时聚合桶没有标准差（schema v4 用 `stddev_known=0` 标记）：查询返回 `null`，不会显示为 0，也不参与 `av sd`/`am-as`；v3 已有的 `stddev_sum_us` 升级后保留并视为已知，新写入或由 raw 全量重建的桶正常，旧桶只做增量合并时仍保持未知直到下一次全量重建。
- 丢包着色使用的每轮样本数 `p` 来自当前探测配置；已下线系列没有该信息时按 `p=5` 近似。
