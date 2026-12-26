# 原版三类图表与 Go 版实现对照

上游基准是 SmokePing 2.9.0（`lib/Smokeping.pm`、`lib/Smokeping/Graphs.pm`、`etc/config.dist.in`）。本文件是仓库内的对照说明；官网参考图是旧版截图（页脚日期 2007 年），其中的 `end:` 前缀、`1/20` 等 loss 标签与 2.9.0 源码不一致；有冲突时以 2.9.0 源码为准。

参考图（同目录，均为旧版截图，仅作视觉参考；与 2.9.0 源码冲突时以源码为准）：

- [demo.png](demo.png)：官网 demo 的 detail 图（`Last 30 Hours`）
- [reading_detail.png](reading_detail.png)：Reading the Graphs 的 detail 图（`Last 15 Days from mipsrv01`，非默认时间档）
- [reading_overview.png](reading_overview.png)：overview 多系列小图
- [reading_multihost.png](reading_multihost.png)：multihost 对比图（`Last 100 Days`）

实现入口：

- 配置与校验：`internal/config/presentation.go`；页面数据：`internal/web/presentation.go`
- 渲染：`web/src/entries/*.tsx`、`web/src/pages/*.tsx`、`web/src/charts/*`、`web/src/components/*`（Preact + TypeScript，Vite 构建到 `internal/web/static/dist/`）；Go 页面壳模板：`internal/web/templates/layout.html`、`index.html`、`target.html`、`compare.html`
- 数据与聚合：`internal/storage/graph.go`、`query.go`；API：`GET /api/v1/series`、`GET /api/v1/graph`

## 0. Presentation 配置与默认值

| 配置 | 默认值 | Go 版行为 |
|---|---|---|
| `overview.width` / `height` / `range` | `600` / `50` / `10h` | 首页总览小图的尺寸与默认时间范围。 |
| `detail.width` / `height` | `600` / `200` | detail 图尺寸；`/compare` 复用。容器更窄时宽度收缩到可用宽度。 |
| `detail.unison_tolerance` | `2` | detail 时间档纵轴上限的容差分组，见 §1.3；页面数据缺省时按 2 兜底。 |
| `detail.logarithmic` | `false` | detail 与 `/compare` 的对数纵轴。 |
| `detail.loss_background` | `false` | 按丢包分档的整幅背景；抑制 uptime 背景与 `Link Up` 行。 |
| `detail.max_rtt` | 未设置 | 单位秒；封顶 detail 与 `/compare` 的纵轴上限（两种模式均生效）；超限的 median/带端点按 LIMIT 置空。 |
| `detail.nodata_color` | 未设置 | 丢包值未知的区间填充色。 |
| `detail.loss_colors` | 未设置 | 未配置时按探测 `samples` 生成上游默认分档。 |
| `detail.uptime_colors` | 内置 8 档 | 阈值按 uptime 秒数比较。 |
| `detail.ranges` | `3h` / `30h` / `10d` / `360d` 四档 | detail 时间档表；逐档独立取数并堆叠。 |
| `multihost.colors` | 上游 12 色 `004586 … 0084d1` | 总览与 `/compare` 的系列调色板，按系列循环。 |

注意：`detail.ranges` 是本项目对上游 `Presentation.detail` 两列表（描述 + 时间值）的 YAML 映射；2.9.0 没有 `detail.ranges` 这个字面配置键。配置项的校验与说明见 [configuration.md](../../configuration.md#presentation)。

## 1. Detail graph（单目标详情）

### 1.1 数据、rank 与 smoke

- 每轮保存排序后的逐样本 RTT（`rounds.pings_us`，schema v5）。查询桶内按秩求平均：`smoke_us[i]` 是桶内各轮第 `i` 个排序样本的均值；未知秩为 `null`。API 按当前探测的 `samples` 补齐/截断，单次响应超过 60000 个逐秩值时只丢弃 `smoke` 字段，其他数据不变。
- 点序列按 `step` 与 `interval_seconds` 断缺口：相邻点时间差 `>= step + interval`（`interval` 缺失时用 `step`）即插入 `null` 缺口；因此 `step == interval` 时缺一个桶就会断开。
- 丢包样本在排序序列两端对齐（`floor(loss/2)` 个空在低秩端，其余在高秩端），与上游 `probes/base.pm` 的 `rrdupdate_string` 一致。
- v4 及更早升级来的轮次没有 `pings_us`，旧聚合桶 `rank_known=0`。查询合并 rollup 行时忽略 `rank_known=0` 的行（其 min/max/avg/stddev 等其它聚合仍参与），不再因此把整个桶的 smoke 置空；只有桶内没有任何带 rank 的行时该桶不返回 smoke。detail 对没有可用 smoke 秩值的行改用桶的 `rtt_min_ms`/`rtt_max_ms` 画半透明浅灰 `[min,max]` 近似带（连续至少 2 点，`min <= max`，下界需在轴值域内；超过纵轴上限的部分由画布裁切；颜色 `rgba(148,163,184,0.28)`）。已知 `samples` 为 1 或 2（`samples > 0 && samples < 3`）时不回退；samples 未知（0）时允许回退；混合新旧桶时只对缺少可用 smoke 的连续段回退，不覆盖已有 smoke 的点。
- smoke 层数为 `floor(samples/2)`，每层是一对秩 `(ibot, itop = samples + 1 - ibot)`，绘制 `[rank_ibot, rank_itop]` 的不透明灰色带。颜色为 `int(190 / (samples/2) * (samples/2 - ibot)) + 50` 的等值 RGB 灰。`samples < 3` 不画烟雾层，图例增加 `(Not enough pings to draw any smoke.)`。
- 颜色示例（外到内）：
  - `p=20`（10 层）：`#dddddd #cacaca #b7b7b7 #a4a4a4 #919191 #7e7e7e #6b6b6b #585858 #454545 #323232`
  - `p=10`（5 层）：`#cacaca #a4a4a4 #7e7e7e #585858 #323232`
  - `p=5`（2 层）：`#a4a4a4 #585858`
  - `p=4`（2 层）：`#919191 #323232`；`p=3`（1 层）：`#717171`

### 1.2 丢包分档与中位带

- 每点丢包个数按 `loss_pct × samples / 100` 取平均丢包数（`samples` 来自当前探测配置；已下线系列 API 的 `samples=0` 时，若 points 带 `smoke_us` 则用其数组长度推断，推断不到才按 5 近似）。
- 未配置 `detail.loss_colors` 时使用上游默认分档，键为 `0, per01, per05, per10, per25, per50, p-1, p`，其中 `perNN = max(int(NN% × p), 下限)`，重复阈值后写覆盖前写。标签由 `display_range(lower, upper)` 生成：`upper < lower` 时返回 `upper`，否则区间为 `lower-upper`，相等时为 `lower`。
  - `p=20`：阈值 `0,1,2,3,5,10,19,20`，颜色 `#26ff00 #00b8ff #0059ff #7e00ff #ff00ff #ff5500 #ff0000 #a00000`，标签 `0, 1, 2, 3, 4-5, 6-10, 11-19, 20/20`。
  - `p=5`：阈值 `0,1,2,3,4,5`，颜色 `#26ff00 #00b8ff #0059ff #7e00ff #ff0000 #a00000`，标签 `0, 1, 2, 3, 4, 5/5`（`p-1` 覆盖 `per25`，`p` 覆盖 `per50`）。
- 自定义 `loss_colors` 按 `(上一阈值, 当前阈值]` 匹配，不自动补 0 档；阈值大于 `samples` 的档在绘制和图例中跳过，超过最后一个阈值的丢包不着色。默认分档把超过 `p` 的丢包计入最后一档。
- 中位带按 `median ± swidth` 绘制，`swidth = 纵轴上限 / 图高`；像素上每边至少 1px（总厚至少 2px）。上游由 `AREA/STACK` 画在 `LINE1:median` 之上形成同样效果。
- `loss_background=yes` 的背景色使用 `lcback`（RGB→HSL，`L=(1-L)*2/3+L`）变浅；0 丢包档的 `lcback` 为空，不绘制背景。默认色对应关系与上游一致（如 `#26ff00 → #b6ffa9`、`#a00000 → #ff8a8a`）。

### 1.3 时间档、纵轴上限与标题

- 每一档从 `presentation.detail.ranges` 取（默认 3h / 30h / 10d / 360d），按当前时间向前推该秒数独立请求 API，页面同时堆叠成功加载的时间档；加载失败或无数据点的档不绘制，也不参与 unison 上限计算。每档独立缩放但有共同的纵轴上限规则。
- 上限为上游 `findmax`/`unison_tolerance` 的近似：取每档查询到的中位最大值，排序后取下标 `floor((n-1)/2)`（偶数档为下中位）；与 `med × tolerance` / `med / tolerance` 范围内的档组成 unison 组，共用组内最大档 × 1.2；超出容差的档用自身最大值 × 1.2；最后受 `detail.max_rtt` 封顶。没有有效容差时所有档共用全档最大 × 1.2。超过上限的 median 不绘制（对应上游 `LIMIT` 成 UNKNOWN）。
- Navigator 模式（URL `start`/`end`）不使用 `findmax`，上限为所选范围最大中位数 × 1.5；没有有效中位数时按 `1 × 1.5` 兜底。
- 每档标题为 `<时间档描述> from <source>`（默认 `Last 3 Hours from ...`）；`source` 依次取 `agent_id`、`probe_name`、`host`、`target_title`、`series_key`。不拼 `to <target title>`，也没有 `htmltitle` 开关。

### 1.4 坐标轴

- 纵轴标签固定为 `Seconds`，刻度用 SI 前缀（例如 `0.01` 秒显示 `10 m`，`0.0005` 秒显示 `500 µ`），SI 文本格式为近似实现，不保证与 RRDtool 逐字符一致；线性模式固定 `0..上限`。对数模式的下界：上限 `> 0.01` 用 `0.001`，否则用 `0.0001`；若该下界仍不小于上限（极小上限），改为 `上限 / 10` 以保持 uPlot 对数轴有效。
- 横轴为近似实现：跨度 `> 45d` 用 `Week N`，`> 2d` 用 `Www dd`，`≤ 15m` 用 `HH:MM:SS`，其余用 `HH:MM`；时间按浏览器本地时区显示。不是 RRDtool 自动 x-grid 的精确结果。
- 无 RRDtool 水印、边框和字体；页面沿用站点 CSS 主题，线色在深色主题下改用 `#e5e7eb`（浅色主题 `#202020`）。

### 1.5 绘制顺序（Go 实际顺序）

1. 可选整幅背景：`loss_background` 的丢包分档背景，或 `uptime_colors` 的 uptime 背景（二者互斥）。
2. `floor(samples/2)` 层 smoke 灰带。
3. 在 smoke 之后，把同一背景色在 `cp2`（第 2 秩，即排序样本数组的第 2 个秩位，含两端对齐的丢包空位；不是第二低成功样本）以下重画一遍，对应上游 `@upsmoke` / `@losssmoke`。
4. 中位线（1px）。
5. 按丢包分档着色的中位带（盖在中位线上）。
6. `nodata_color`：丢包值未知的区间填满高度。
7. 没有 `HRULE:0` 零基线。

背景/uptime/nodata 都按点的区间 `[t_i, t_{i+1})` 画整高或到 `cp2` 的矩形，是 RRDtool `AREA` 的近似。

### 1.6 图例（英文，图内下方）

图例按以下顺序输出（HTML 文本，不是 RRDtool GPRINT）：

- 可选 `Link Up:     <last> days  (` + uptime 档位色块与标签 + `)`；仅当 `loss_background` 关闭且存在 uptime 数据时出现。
- `median rtt:  <avg> avg  <max> max  <min> min  <now> now  <sd> ms sd  <am/s> am/s`
  - `avg/max/min/now` 是查询到的中位数序列统计，带 SI 前缀和 `s`；`sd` 为这些中位值的总体标准差（秒 × 1000 显示 ms）；`am/s = 平均中位 / sd`。
- `packet loss:  <avg> % avg  <max> % max  <min> % min  <now> % now`
- `packet loss window:  <total> % total  <recv>/<sent> recv/sent`（本地附加行；整窗丢包率为 `1-Σrecv/Σsent`，使用同一查询窗口内所有桶的收发总数，空窗口显示 `— % total  no packets`）。
- `loss color:` 后接按阈值升序的色块与标签（默认表见 §1.2；自定义表取第 3 列标签）。
- `samples < 3` 时追加 `(Not enough pings to draw any smoke.)`。
- `probe:  <samples> <probe_desc> every <interval>s`（`probe_desc` 由探测类型生成，如 `ICMP Echo Pings (56 Bytes)`）；字段间空格与 `probe:` 后的对齐为近似（HTML 文本排版，不保证与 RRDtool GPRINT 的列宽一致）。
- 日期行：浏览器本地时间，C locale 风格（如 `Fri Dec 26 12:44:03 2026`）；**没有 `end:` 前缀**（2.9.0 源码如此；旧参考图带 `end:` 属旧版），也不支持 `strftime`。

### 1.7 可选图层与 Navigator

- `logarithmic`、`loss_background`、`nodata_color`、`loss_colors`、`uptime_colors`、`max_rtt`、`width`/`height`、uptime 背景与 `Link Up` 行均已接入；其中 uptime 背景与 `Link Up` 行默认关闭（`presentation.detail.uptime_background: false`），需要与上游默认行为一致时显式设为 `true`。
- uptime 数据来自按系列记录的规范解析地址集合变更（`address_changes`）。每轮把解析器 `Set` 返回的该族全部可用地址（排序去重）写入 `resolved_set`，变更判定比较集合而不是轮转选中的单个地址，因此多 A 地址轮转不会重置 uptime；旧 agent 没有 `resolved_set` 时回退单地址 `resolved_addr`（限制见 §5）。首次观测记录为基线，单点 uptime 为点时间距最近一次集合变更的秒数；首次观测之前的时间点仍为未知。旧库升级时，旧的按 target 键记录的历史会复制到同 target 的每个系列；升级后的旧时间点仍可能因缺少更早的基线而为未知。`address_changes` 随 `rollup_1h` 保留点清理，并每个系列保留切点之前的最新一条作为锚点。上游在整轮全丢包后删除 `.adr` 使 uptime 归零/未知，本项目未实现该行为（已接受差异）。`uptime_background=false`（默认）、`loss_background=yes` 时 uptime 背景与 `Link Up` 行都不显示。
- 快捷时间范围：详情页工具栏按钮 `3h|6h|24h|1w|30d` 把页面切换为单张时间窗曲线（标题如 `Last 3 Hours from <source>`，按当前时间向前取数，URL `range` 保存选择）；再点当前按钮回到配置档位堆叠。这是本项目的便捷入口，不属于上游 detail 交互。
- Navigator：`/target/{id}?probe=NAME&start=...&end=...` 或页面表单；有效范围时隐藏配置档位，只显示一张 `Navigator Graph`（标题为 `Navigator Graph from <source>`），保留框选缩放与双击重置。`end` 超过当前时间时截断到当前时间后再应用默认 `start` 规则。时间格式与默认值见 [configuration.md](../../configuration.md#图表时间范围navigator)。

## 2. Overview graph（总览小图）

- 首页每个目标卡片一张迷你图，叠加该目标的所有探测系列；系列按 48 个一批请求 `/api/v1/graph`，首屏外的小图按可见性懒渲染。总览与 `/compare` 请求带 `uptime=0&smoke=0`，只取绘图需要的 median/stddev/丢包字段以降低查询和响应成本。
- 尺寸与默认范围来自 `presentation.overview`（600×50、10h）；URL `start`/`end` 有效时覆盖范围，否则 URL `range`（`3h|6h|24h|1w|30d` 等支持的档位）覆盖，最后回退 `overview.range`。首页没有 Navigator 表单，无效参数被忽略。
- 纵轴为固定线性 `0..upper`（`upper` 由所绘数据最大 median/带端点 × 1.2 近似；无正值时为 1），`Seconds` + SI 刻度，x 轴刻度同 §1.4 为近似；不使用 `overview.max_rtt`（未实现），也无对数模式。
- 画法：每条系列 `median` 折线 + `median ± rtt_stddev/2` 带，带填充为线色前 6 位加 `30` alpha；颜色按 `presentation.multihost.colors` 循环。没有 smoke、丢包着色、loss_background/nodata/uptime 背景。
- 图例列（HTML）：`av md / av ls / av sd / am/as`。
  - `av md` = 查询点中位数平均；`av ls` = 丢包百分比平均；
  - `av sd` = 各点 `rtt_stddev_ms`（每轮样本标准差）的时间平均，不是中位序列标准差；
  - `am/as = av md / av sd`。
- 系列标签：单系列为 `med RTT`；多系列为 `median RTT from <source>`，`source` 依次尝试唯一的 `agent_id`、唯一的 `probe_name`、`probe @ agent`，仍不唯一时用 `series_key`。
- 页脚：聚合后的探测描述（不同探测描述为 `various probes`）+ 日期（浏览器本地时间）。
- 统计字段由 API 基于查询点计算（`computeGraphStats`）：`av_md_ms`、`av_ls_pct`、`av_sd_ms`、`median_sd_ms`（中位序列总体标准差）、`am_as`；`stats.samples` 是有数据点的个数，不是探测每轮样本数。查询层同时返回整窗收发总数，API 暴露 `total_sent`、`total_received`、`total_loss_pct`（`/api/v1/series` 在顶层，`/api/v1/graph` 在每个系列的 `stats` 内）；`total_loss_pct = (1 - total_received/total_sent) × 100`，只统计返回图点对应的桶，无发送数据时为 `null`。

## 3. Multihost graph（多主机对比）

- `/compare` 是独立页面：勾选最多 24 个系列，叠加中位线与 `median ± rtt_stddev/2` 带；尺寸取 `presentation.detail.width/height`，颜色按 `multihost.colors` 循环。
- 图例列：`av md / av ls / sd / am/as`。`sd` 用 `median_sd_ms`（中位序列总体标准差）；`am/as = av md / av sd`（`av sd` 是每轮样本标准差的平均）。两者分母不同，与上游 2.9.0 一致。
- 页脚：聚合探测描述 + 日期。标题为时间范围标题或 `Navigator Graph`，来自页面按钮/URL，不是 detail 时间档描述。
- 时间范围：按钮 `1h / 3h / 6h / 24h / 1w / 30d / 1y`（默认 `24h`，保存在 URL `range`），以及 Navigator `start`/`end`（有效时覆盖 `range`）。不堆叠 `detail.ranges` 时间档。
- 纵轴与总览共用固定范围：线性 `0..upper`，对数下界按 §1.4；`upper` 由查询数据最大 median/带端点 × 1.2 近似，并受 `detail.max_rtt` 封顶（线性与对数模式都生效）；超过 `upper` 的 median/带端点按 LIMIT 置空，不再只是被视口裁切。`logarithmic` 生效；`unison_tolerance` 不作用于 `/compare`。
- 无 smoke、丢包着色带、loss_background、uptime 背景、nodata。
- 与上游的语义差异：原版 multihost 是 target 的 `host = /path1 /path2...` 多路径语法，颜色按目标轮转，标题为 detail 时间档描述；Go 版用独立 `/compare` 页按系列勾选，系列标签为 `group / target_title / probe [@ agent]`。

## 4. 数据口径差异

- 每轮 RTT 只统计成功回复；Go 版偶数个成功样本的中位数取中间两值平均，上游 `rrdupdate_string` 取 `times[int(entries/2)]`（偶数时取上中位）。
- Go 版每轮 `stddev` 只对成功样本求总体标准差；上游 `calc_stddev` 把缺失的 ping 当 0 计入均值/方差，分母只计已知样本。有丢包的桶上 Go 版 `av sd` 与 `±sd/2` 带会略小于原版。
- `av md`、`av ls` 是查询桶值的算术平均（每个有数据的桶权重相同），不是 RRDtool 按时间加权/`AVERAGE` CF 的结果；`total_loss_pct` 则是整窗按收发样本数加权的丢包率，两者在桶内轮次数不均或存在部分桶时可能不同。
- detail 图例的 `sd` 是查询步长下中位值序列的总体标准差；查询步长变化会影响该数值，和上游 `get_stddev` 对 RRD 数据源的取数不完全一致。
- detail 丢包分档使用 `loss_pct × 当前 samples / 100` 还原平均丢包个数；历史轮次的样本数与当前探测配置不同时会有近似误差。`/api/v1/graph` 与 `/api/v1/series` 的 `samples`/`interval_seconds` 取当前探测 assignment；已下线系列没有当前配置（`samples=0`），前端先用 `smoke_us` 数组长度推断，推断不到才按 `samples=5` 近似；probe 行中的 interval 同样来自当前 assignment。
- 原版基于 RRDtool 的 AVERAGE/MAX/MIN/LAST 聚合；Go 版聚合表保留 min/max/加权平均/中位/标准差，查询时按所选步长合并，桶的对齐与步长选择由 API 决定。未显式指定 `step` 时，自动步长会对齐所选系列探测间隔的最小公倍数与存储聚合粒度，使每个查询桶都包含整数个探测轮次，避免 `step < interval` 时规则空桶被前端误判为数据缺口。
- 上游在存在 uptime 数据时默认绘制 uptime 背景与 `Link Up` 行；本项目默认关闭这两项（`presentation.detail.uptime_background: false`），避免整幅彩色背景覆盖图表。
- 从更早 schema 升级的 5 分钟/1 小时聚合桶可能没有标准差（`stddev_known=0`）：查询返回 `null`，不会显示为 0，也不参与 `av sd`/`am/as`；旧桶在增量合并时仍保持未知，直到全量重建。
- 旧轮次（`pings_us` 为 NULL）没有逐样本数据；旧聚合桶行（`rank_known=0`）不贡献 smoke，但其它聚合仍参与，混合新旧行时新行仍可产生 smoke；升级只影响新数据。
- uptime 来自 Go 版按系列记录的规范地址集合变更，而不是原版的 `<rrd>.adr` 文件。首次观测即记为基线，因此地址从未变化时 uptime 从首次观测起持续增长（不是未知）；首次观测之前的点为未知。上游整轮全丢包后删除 `.adr` 使下次恢复重新计时，本项目不实现（已接受差异）；旧 agent 无 `resolved_set` 时按单地址轮转比较（限制见 §5）。

## 5. 仍为近似或未实现的差异

- `findmax` 以每档查询到的桶内最大中位数近似，未实现上游的 `--end -int(age/detail.width)` 截断与 `width = overview.width` 采样；unison 分组、×1.2 与 `max_rtt` 封顶按规格实现。
- overview 与 compare 的纵轴用固定 `0..upper`；`upper` 由查询数据最大 median/带端点 × 1.2 近似（无正值时 1），不是 RRDtool `--alt-autoscale-max` 的精确结果。
- 横轴刻度是近似的 `rrdTickLabel` 规则（浏览器本地时区），不是 RRDtool 自动 x-grid 的精确刻度。
- 没有 RRDtool 水印、边框、字体与 `--font*`；页面使用站点 CSS 主题，深色主题有独立线色/背景适配。
- Presentation 只接受 §0 与 [configuration.md](../../configuration.md#presentation) 列出的本地键；上游 2.9.0 的其它 Presentation 键因严格 YAML 校验会报未知字段并被拒绝（不是忽略）：`template`、`charset`、`htmltitle`、`graphborders`、`literalsearch`、`colortext`、`colorborder`、`colorbackground`、`overview.max_rtt`、`overview.median_color`、`overview.strftime`、`detail.strftime`、`charts`、`hierarchies`，以及 `detail` 的两列表 `table`（本地用 `detail.ranges` 映射）。因此 detail 图内标题固定为 `<desc> from <source>`，总览无图内标题，日期固定为本地时间格式。
- 配置校验比上游更严格：颜色（`nodata_color`、`loss_colors.color`、`uptime_colors.color`、`multihost.colors` 各元素）必须是 6 位小写 hex（不带 `#`；上游部分字段正则更宽，例如 `multihost.colors` 为 `[0-9a-z]{6}`、`loss_colors` 颜色为 `[0-9a-f]+`）；`loss_colors`/`uptime_colors` 的 `label` 与 `ranges.description` 非空且不超过 256 字节、不能含控制字符或非法 UTF-8；阈值必须为不小于 0 的有限数；时间档与 `overview.range` 必须为 `\d+[smhdwy]` 且数值大于 0（上游正则允许 `0`）；`loss_colors`/`uptime_colors`/`ranges`/`multihost.colors` 若显式给出空列表会被拒绝；`detail.max_rtt`/`unison_tolerance` 必须为有限数且分别 `> 0`/`> 1`。
- uptime/nodata/loss_background 用按点区间矩形近似，没有 `HRULE:0`，也没有 RRDtool `AREA`/`STACK` 在未知值上的精确传播。
- `/compare` 仍是独立页面：不是原版 `host =` 多主机语法，不堆叠 detail 时间档，仍用 `range` 按钮（`1h|3h|6h|24h|1w|30d|1y`）并手选最多 24 个系列；`max_rtt` 封顶与过滤语义、`unison_tolerance` 不作用等见 §3。
- 限制：旧 agent 不发送 `resolved_set`，多地址轮转时 uptime 按单个 `resolved_addr` 的变化可能误判为频繁换址；旧服务端使用 `DisallowUnknownFields`，会拒绝带 `pings_us`/`resolved_set` 的 agent 载荷，因此升级顺序必须是先服务端后 agent。
- 总览没有 Navigator 表单，但接受 URL `start`/`end` 与 `range`（首页快捷按钮 `3h|6h|24h|1w|30d`）；无效参数静默回退到 `overview.range`。
- Navigator 文本时间按浏览器本地时区解析（上游按服务器本地时区），只支持纯数字 epoch、`now`、`YYYY-MM-DD HH:MM[:SS]`、`YYYY-MM-DD`，不支持上游 JS 的相对时间；`end` 超过当前时间会截到当前时间；标题为 `Navigator Graph from <source>`，没有上游的 `as seen from <slave>` 拼法；没有 `epoch_start`/`epoch_end` 与 cropper 交互。
- 总览系列名用 agent/probe 来源（`median RTT from <source>`），不是上游的 `General.display_name || hostname` 或 slave display_name；`/compare` 系列名为 `group / target_title / probe [@ agent]`；不提供 `overview.median_color`。
- 原版 `Presentation.charts` Top-N 榜单页未实现。
- 旧数据没有逐秩 smoke 时，detail 用桶的 `[min,max]` 浅灰带近似（§1.1），不是上游逐样本 smoke；`samples` 为 1 或 2 时不回退。
