# 原版三类图表与 Go 版实现对照

本文件说明 Go 版 Web 图表的数据口径、绘制规则和与上游 SmokePing 2.9.0 的差异。上游基准是 `lib/Smokeping.pm`、`lib/Smokeping/Graphs.pm` 和 `etc/config.dist.in`；本目录中的官网参考图是旧版截图（页脚日期为 2007 年），其中 `end:` 前缀、`1/20` 等 loss 标签与 2.9.0 源码不一致，有冲突时以 2.9.0 源码为准。

实现入口：

- 配置类型与默认值：`internal/settings/presentation.go`；YAML 映射与校验：`internal/config/presentation.go`；页面展示数据：`internal/web/views/presentation.go`；
- 页面与绘制：`web/src/entries/*.tsx`、`web/src/pages/*.tsx`、`web/src/components/*.tsx`、`web/src/charts/*.ts`、`web/src/lib/*.ts`；
- 页面壳模板：`internal/web/templates/layout.html`、`index.html`、`target.html`、`compare.html`；
- 存储与聚合：`internal/storage/graph.go`、`query.go`、`ingest.go`；API：`GET /api/v1/series`、`GET /api/v1/graph`。

## 0. Presentation 配置与默认值

| 配置 | 默认值 | Go 版行为 |
|---|---|---|
| `overview.width` / `height` / `range` | `600` / `50` / `10h` | 首页总览小图的尺寸和默认时间范围；有效 URL `range` 或 `start`/`end` 会覆盖 `range`。 |
| `detail.width` / `height` | `600` / `200` | 详情图尺寸，对比图复用；容器更窄时实际宽度会收缩。 |
| `detail.unison_tolerance` | `2` | 详情时间档纵轴上限的容差分组；对比图不使用。 |
| `detail.logarithmic` | `false` | 详情图和对比图的对数纵轴。 |
| `detail.loss_background` | `false` | 按丢包分档的整幅背景；开启时抑制 uptime 背景和 `Link Up` 图例行。 |
| `detail.uptime_background` | `false` | 显式设为 `true` 时才绘制 uptime 背景与 `Link Up` 行；`loss_background: true` 时仍被抑制。 |
| `detail.max_rtt` | 未设置 | 单位秒；封顶详情图和对比图的纵轴上限（线性、对数模式都生效），超过上限的绘制值按 LIMIT 置空。 |
| `detail.nodata_color` | 未设置 | 丢包值未知的区间填充色。 |
| `detail.loss_colors` | 未设置 | 未配置时按当前探测的 `samples` 生成上游默认丢包分档。 |
| `detail.uptime_colors` | 内置 8 档 | 阈值按 uptime 秒数比较。 |
| `detail.ranges` | `3h` / `30h` / `10d` / `360d` 四档 | 详情图时间档表；逐档独立取数并堆叠。 |
| `multihost.colors` | 上游 12 色 `004586 … 0084d1` | 总览和对比图的系列调色板，按系列循环。 |

`detail.ranges` 是本项目对上游 `Presentation.detail` 两列表（描述 + 时间值）的 YAML 映射；2.9.0 没有 `detail.ranges` 这个字面配置键。字段约束、默认时间档和完整示例见 [配置参考](../../configuration.md#presentation)。

图表保留站点 CSS 主题和自身配色，不使用原版 RRDtool 的水印、边框和字体。深色主题下详情图中位线使用 `#e5e7eb`，浅色主题使用 `#202020`。

## 1. Detail graph（单目标详情）

### 1.1 数据、rank 与 smoke

- 每轮探测保存成功样本的 RTT，排序后以微秒存储在 `rounds.pings_us`（schema v5 起）。旧轮次没有逐样本数据，旧聚合桶的 `rank_known` 为 0。
- 查询桶内按秩求平均：`smoke_us[i]` 是桶内各轮第 `i` 个排序样本的均值；没有样本的秩为 `null`。API 对已有的 smoke 数组按当前探测的 `samples` 补齐或截断；`samples=0`（已下线系列）时不改写存储数组长度。单次响应中 smoke 值总数超过 60000 时，整个响应的 `smoke_us` 会被清空，其他点字段保持不变。
- 点序列按查询 `step` 和系列的 `interval_seconds` 断开缺口：前端只保留 `has_data` 的点；相邻点时间差大于等于 `step + interval`（`interval` 缺失时用 `step`）时插入一个 `null` 缺口。因此 `step == interval` 时缺少一个桶就会断开。
- 丢包样本在排序序列两端对齐：低端放置 `floor(loss/2)` 个空位，其余空位放在高端。这与上游 `probes/base.pm` 的 `rrdupdate_string` 对齐规则一致。
- 查询合并 rollup 行时，忽略 `rank_known=0` 的行对 smoke 的贡献，但其 min/max/avg/stddev 等其他聚合仍参与。只有桶内没有任何带 rank 的行时，该桶才没有 smoke；混合新旧行时，新行仍可产生 smoke。
- 没有可用 smoke 的点，详情图可以对连续的至少 2 个点使用桶的 `[rtt_min_ms, rtt_max_ms]` 画半透明浅灰带（`rgba(148,163,184,0.28)`）。回退要求 `min <= max`、下界在纵轴值域内，上界超过纵轴上限时由画布裁切；已知 `samples` 为 1 或 2 时不回退，`samples` 未知（0）时允许回退；连续段中已有 smoke 的点不会被回退覆盖。
- smoke 层数为 `floor(samples/2)`，每层使用一对秩 `(ibot, itop = samples + 1 - ibot)`，绘制两秩之间的不透明灰色带。每层颜色为 `int(190 / (samples/2) * (samples/2 - ibot)) + 50` 对应的等值 RGB 灰。`samples < 3` 时不画烟雾层，并在图例中显示 `(Not enough pings to draw any smoke.)`。

颜色示例（由外到内）：

- `p=20`（10 层）：`#dddddd #cacaca #b7b7b7 #a4a4a4 #919191 #7e7e7e #6b6b6b #585858 #454545 #323232`；
- `p=10`（5 层）：`#cacaca #a4a4a4 #7e7e7e #585858 #323232`；
- `p=5`（2 层）：`#a4a4a4 #585858`；
- `p=4`（2 层）：`#919191 #323232`；`p=3`（1 层）：`#717171`。

### 1.2 丢包分档与中位带

- 每个点的丢包个数按 `loss_pct × samples / 100` 计算。`samples` 来自当前探测配置；已下线系列 API 返回 `samples=0` 时，前端先用 `smoke_us` 数组长度推断，推断不到才按 5 近似。历史轮次的样本数与当前配置不同时，这里会产生近似误差。
- 未配置 `detail.loss_colors` 时，默认分档从 `0, per01, per05, per10, per25, per50, p-1, p` 生成；`perNN = max(int(NN% × p), 下限)`，默认下限依次为 `1、2、3、4、5`。同一阈值重复时，后一次写入覆盖前一次写入。阈值对应的标签由 `displayRange(lower, upper)` 生成：`upper < lower` 时取 `upper`，否则相等时取 `lower`，否则为 `lower-upper`。
  - `p=20`：阈值 `0,1,2,3,5,10,19,20`；颜色 `#26ff00 #00b8ff #0059ff #7e00ff #ff00ff #ff5500 #ff0000 #a00000`；标签 `0, 1, 2, 3, 4-5, 6-10, 11-19, 20/20`。
  - `p=5`：阈值 `0,1,2,3,4,5`；颜色 `#26ff00 #00b8ff #0059ff #7e00ff #ff0000 #a00000`；标签 `0, 1, 2, 3, 4, 5/5`（`p-1` 覆盖 `per25`，`p` 覆盖 `per50`）。
- 默认分档查找时，丢包数先钳制在 `0..p`，再按升序阈值落入最后一个满足 `x <= threshold` 的档；超过 `p` 的丢包归入最后一档。
- 自定义 `loss_colors` 按 `(上一阈值, 当前阈值]` 匹配，第一行从丢包数 0 开始生效，不自动补充 0 档；阈值大于 `samples` 的行不绘制也不进入图例；超过最后一个阈值的丢包不着色。同一阈值重复出现时同样以后一行为准。
- 中位带按 `median ± swidth` 绘制，`swidth = 纵轴上限 / 图高`；由于像素至少保留 1px 半宽（总厚至少 2px），小图高或小上限时带仍可见。绘制顺序位于中位线之上。
- `loss_background: true` 时，整幅背景使用丢包分档颜色经 `lcback` 变换后的浅色：在 HSL 中令 `L = (1-L) × 2/3 + L`，再转回 RGB 并截断取整。0 丢包档不绘制背景，未知丢包也不绘制背景。默认颜色对应关系与上游一致，例如 `#26ff00 → #b6ffa9`、`#a00000 → #ff8a8a`。

### 1.3 时间档、纵轴上限与标题

- 每一档从 `presentation.detail.ranges` 读取（默认 `3h / 30h / 10d / 360d`），以当前时间向前推该跨度，逐档独立请求 `/api/v1/graph`，页面按数组顺序堆叠成功加载的档。加载失败或没有数据点的档不创建图表，也不参与 unison 上限计算。
- 每档的最大值取该档查询点中位数的最大值。把所有有效档的最大值排序后，取下标 `floor((n-1)/2)` 的值作为分组基准（偶数档取较低的中位数）。
- 与基准值满足 `基准/tolerance <= 该档最大值 <= 基准×tolerance` 的档属于同一个 unison 组，共用组内最大档的 `×1.2` 作为纵轴上限；组外档使用自身最大值的 `×1.2`。最后应用 `detail.max_rtt` 封顶。没有有效容差时，所有档共用全档最大值的 `×1.2`。
- 超过上限的中位值以及超限的带端点按 LIMIT 置空，不再绘制。smoke 带的下端要求位于轴值域内、上端不小于下端，超过上限的上端由画布裁切。
- Navigator 模式不使用 `findmax`：上限取所选范围最大中位数的 `1.5` 倍；没有有效中位数时取 `1 × 1.5` 兜底。详情页的单张快捷时间范围使用 `detailUpperLimits` 的单档计算，即按该档最大值乘以 `1.2`，再受 `max_rtt` 封顶。
- 时间档图的标题为 `<description> from <source>`；快捷范围为 `Last 3 Hours from <source>`、`Last 6 Hours from <source>`、`Last 24 Hours from <source>`、`Last 7 Days from <source>`、`Last 30 Days from <source>`；Navigator 为 `Navigator Graph from <source>`。`source` 依次取 `agent_id`、`probe_name`、`host`、`target_title`、`series_key`，都没有时显示 `unknown`。不拼接上游的 `to <target title>`，也不支持 `htmltitle` 开关。

### 1.4 坐标轴

- 纵轴标签固定为 `Seconds`，刻度数值使用 SI 前缀格式化（例如 `0.01` 秒显示为 `10 m`，`0.0005` 秒显示为 `500 µ`；单位由轴标签 `Seconds` 说明）。这是与 RRDtool 相近的近似实现，不保证逐字符一致。
- 线性模式纵轴固定为 `0..上限`。对数模式的下界为：上限大于 `0.01` 时至多 `0.001`，否则至多 `0.0001`；若该下界仍不小于上限，则取 `上限 / 10`，以保持 uPlot 对数轴有效。
- 横轴刻度标签按跨度近似 RRDtool：跨度大于 45 天使用 `Week N`（ISO 周号），大于 2 天使用 `Www dd`，不超过 15 分钟使用 `HH:MM:SS`，其他情况使用 `HH:MM`。时间按浏览器本地时区显示。
- 没有 RRDtool 水印、边框、字体和 `--font*` 选项；字体使用站点 CSS 的 system-ui 字体。

### 1.5 绘制顺序（Go 实际顺序）

1. 可选整幅背景：`loss_background: true` 时使用丢包分档背景；否则在 `uptime_background: true` 且存在 uptime 数据时使用 uptime 分档背景。两者互斥。
2. `floor(samples/2)` 层 smoke 灰带（仅在 `samples >= 3` 时）。
3. 缺少 smoke 的连续段使用桶 `[min,max]` 的浅灰回退带。
4. 如果存在整幅背景，在 smoke 之后把同一背景色在第二低秩样本（`smoke_us` 数组的第二个秩位）以下重新覆盖一遍，对应上游的 `@upsmoke` / `@losssmoke` 重绘。
5. 1px 中位线（深色主题 `#e5e7eb`，浅色主题 `#202020`）。
6. 按每点丢包分档着色的 `median ± swidth` 带，盖在中位线上。
7. `nodata_color` 区域：丢包值未知的区间填满绘图区高度。

所有图层在绘图区裁剪，空点、缺口和 LIMIT 置空的点会断开相应连续段。

### 1.6 图例（英文，图内下方）

图例使用 HTML 文本和色块，不是 RRDtool GPRINT 的位图排版；空格和对齐为近似实现。顺序如下：

- 可选的 `Link Up:     <days> days  (...)`：仅当 `uptime_background: true`、`loss_background: false`、存在 uptime 数据且末尾有 uptime 秒数时出现。天数取最后一个有效 uptime 秒数除以 86400 后保留 1 位小数，括号内列出全部 uptime 颜色档位。
- `median rtt:  <avg> avg  <max> max  <min> min  <now> now  <sd> ms sd  <am/s> am/s`：`avg`、`max`、`min`、`now` 是查询到的中位序列统计，使用秒的 SI 格式并追加 `s`（例如 `0.123` 秒显示为 `123 ms`）；`sd` 是中位序列的总体标准差，换算为毫秒后保留 1 位小数；`am/s = 平均中位 / sd`。
- `packet loss:  <avg> % avg  <max> % max  <min> % min  <now> % now`：每项保留 2 位小数。
- `packet loss window:  <total> % total  <recv>/<sent> recv/sent`：这是本项目附加的本地图例行。`total` 使用同一查询窗口内所有桶的收发总数，`total = 1 - Σrecv / Σsent`（保留 2 位小数）；整窗没有发送数据时显示 `— % total  no packets`。
- `loss color:` 后接按阈值升序、且阈值不大于当前 `samples` 的颜色色块和标签。
- `samples < 3` 时追加 `(Not enough pings to draw any smoke.)`。
- `probe:  <samples> <probe_desc> every <interval>s`：`probe_desc` 例如 `ICMP Echo Pings (56 Bytes)`、`TCP Connect`、`UDP Echo Pings (56 Bytes)` 或 `UDP Closed Port (56 Bytes)`。
- 日期行：以 `payload.to` 为准，按浏览器本地时间显示为 C locale 风格，例如 `Fri Dec 26 12:44:03 2026`；2.9.0 源码没有 `end:` 前缀，本实现同样不添加，也不支持 `strftime`。

### 1.7 可选图层与 Navigator

- `logarithmic`、`loss_background`、`uptime_background`、`nodata_color`、`loss_colors`、`uptime_colors`、`max_rtt`、`width`/`height` 均已接入。`uptime_background` 是本地增加的可选开关，默认关闭；上游在有 uptime 数据时默认显示 uptime 背景和 `Link Up` 行。
- uptime 来自按系列记录的规范解析地址集合变更（`address_changes`）。每轮把解析器 `Set` 返回的该族全部可用地址排序去重写入 `resolved_set`；后端比较整个集合的变化，而不是只比较轮转选中的单个地址，因此多 A 地址轮转不会重置 uptime。首次观测记录为基线，首次观测之前的时间点 uptime 为未知；单点 uptime 为点时间距最近一次集合变更的秒数。旧 agent 没有 `resolved_set` 时回退到单个 `resolved_addr` 的变化判断；旧库升级时，旧的按 target 记录的地址变更会复制到同 target 的每个系列。
- `address_changes` 随 `rollup_1h` 保留点清理，并为每个系列保留切点之前的最新一条记录作为锚点。上游在整轮全丢包后删除 `.adr` 使下次恢复重新计时，本项目不实现这一行为，只记录解析地址集合本身的变化。
- 空背景优先级：`loss_background: true` 时使用丢包分档整幅背景；只有它为 `false` 且 `uptime_background: true` 时才使用 uptime 背景。`Link Up` 行也同步受这两个开关控制。
- 详情页工具栏的快捷按钮把页面切换为一张时间窗曲线；再次点击当前按钮，会清除 URL 中的 `range`/`start`/`end` 并回到 `presentation.detail.ranges` 堆叠。选择保存在 URL 的 `range` 参数中。
- Navigator 表单/URL 的 `start`/`end` 使用单张 `Navigator Graph`；页面保留 uPlot 框选放大和双击重置。有效的 `start`/`end` 优先于 `range` 和配置时间档；`end` 超过当前时间时先截到当前时间再应用默认规则。时间格式、默认值和无效范围的回退规则见 [配置参考](../../configuration.md#图表时间范围navigator)。

## 2. Overview graph（总览小图）

- 首页每个目标卡片一张迷你图，叠加该目标的所有探测系列。总览请求带 `uptime=0&smoke=0&compact=1&fields=overlay`，只返回绘图需要的 median/stddev 字段和统计。
- 图表按可见性懒创建：小图进入视口附近（`IntersectionObserver` 的 `rootMargin` 为 `300px 0px`）后才创建 uPlot 实例；首屏外的小图不会在初始加载时全部创建。数据批次按系列分批：不超过 240 个系列时每批 24 个，超过 240 个时每批最多 48 个。各批返回后逐批更新；数据变化优先原地更新已有图表实例，系列集合、颜色、尺寸结构或对数模式等变化时重建。某批失败时，已有部分图表会保留，只有尚无任何已显示数据时才显示错误。
- 尺寸和默认范围来自 `presentation.overview`（默认 `600×50`、`10h`）；有效的 URL `start`/`end` 覆盖范围，否则有效 `range` 覆盖，最后回退到 `overview.range`。首页没有 Navigator 表单。
- 纵轴固定为线性 `0..upper`，`upper` 取所有绘制的 median 和 `median ± rtt_stddev/2` 端点最大值乘以约 `1.2`；无正值时 `upper=1`。不使用 `overview.max_rtt`，也不支持对数模式。
- 每条系列绘制 `median` 折线（线宽 1.4px）和 `median ± rtt_stddev/2` 带；带填充为该系列颜色加 `30` alpha 十六进制。颜色按 `multihost.colors` 循环。没有 smoke、丢包着色、整幅背景和 nodata。
- 图例字段为 `av md / av ls / av sd / am/as`：
  - `av md`：有数据桶的中位 RTT 平均；
  - `av ls`：丢包百分比平均；
  - `av sd`：各点 `rtt_stddev_ms`（每轮样本标准差）的桶平均，不是中位序列标准差；
  - `am/as = av_md_ms / av_sd_ms`（`av_sd_ms` 大于 0 时）。
- 系列标签：单系列为 `med RTT`；多系列时，如果所有系列的 `agent_id` 非空且互不相同，使用 agent ID；否则如果所有 `probe_name` 非空且互不相同，使用探测名；否则逐系列使用 `probe @ agent`、探测名、agent ID、目标标题或系列键中可用的来源。来源仍不唯一时，所有行使用 `median RTT from <series_key>`。多系列标题前缀为 `median RTT from `。
- 页脚聚合查询到的探测描述：所有系列描述相同时显示该描述，不同时显示 `various probes`；日期取查询响应的 `to`，按浏览器本地时间显示。
- 统计字段由 API 对返回点计算：`av_md_ms`、`av_ls_pct`、`av_sd_ms`、`median_sd_ms` 和 `am_as`。`stats.samples` 是有数据的桶数，不是探测每轮样本数。整窗 `total_sent`、`total_received` 和 `total_loss_pct` 按桶内的发送/接收总数汇总，`total_loss_pct = (1 - total_received / total_sent) × 100`；没有发送数据时为 `null`。

## 3. Multihost graph（多主机对比）

- `/compare` 是独立的页面，不是上游 target 语法中的 `host = /path1 /path2`。页面从所有目标/探测系列中勾选最多 24 个系列；可选项超过 40 个时显示筛选框，最多展示前 200 个匹配项，已选但未显示的系列通过隐藏表单字段保留并继续参与 URL 查询。
- 系列标签格式为 `group / target_title / probe_name [@ agent_id]`（缺少某段时省略对应部分，缺少所有标签段时退回系列键）。颜色按 `presentation.multihost.colors` 循环。
- 对比图复用 `presentation.detail.width/height`，绘制中位线和 `median ± rtt_stddev/2` 带；没有 smoke、丢包着色带、整幅背景、uptime 背景和 nodata。请求带 `uptime=0&smoke=0&compact=1&fields=overlay`。
- 纵轴固定为线性 `0..upper`；`upper` 取绘制的 median 与带端点最大值乘以约 `1.2`，然后受 `detail.max_rtt` 封顶。`logarithmic: true` 时使用对数轴，下界规则同 §1.4；超过上限的值以及对数模式下非正的值置空。`unison_tolerance` 不作用于对比图。
- 图例字段为 `av md / av ls / sd / am/as`。`sd` 使用 API 的 `median_sd_ms`（中位序列总体标准差）；`av md / av ls` 取查询点平均；`am/as = av_md_ms / av_sd_ms`，其中 `av_sd_ms` 是各点样本标准差的平均。两个 `sd` 的分母不同，与上游 2.9.0 的字段语义一致。
- 时间按钮为 `1h / 3h / 6h / 24h / 1w / 30d / 1y`，默认 `24h`，选择保存在 URL `range`；Navigator 的有效 `start`/`end` 会覆盖 `range`。页面标题中的范围文本取按钮对应的 `Last ...` 标题，Navigator 模式显示 `Navigator Graph`。对比图不堆叠详情时间档。
- 页脚与总览相同，聚合探测描述并显示查询响应的日期。主图标题和时间按钮由页面提供，图内没有额外的 `from <source>` 标题。

## 4. 数据口径差异

- Go 版每轮 RTT 只统计成功回复；偶数个成功样本的中位数取中间两值的平均，上游 `rrdupdate_string` 取 `times[int(entries/2)]`（偶数时取上中位）。
- Go 版每轮 `stddev` 只对成功样本求总体标准差；上游 `calc_stddev` 把缺失的 ping 当作 0 计入均值和方差，分母只计已知样本。有丢包的桶上 Go 版的 `av sd` 和 `±sd/2` 带会略小于原版。
- `av md`、`av ls` 是查询桶值的算术平均，每个有数据的桶权重相同，不是 RRDtool 按时间加权或 `AVERAGE` CF 的结果；`total_loss_pct` 则是整窗按收发样本数加权的丢包率。桶内轮次数不均或只有部分桶有数据时，两者可能不同。
- 详情图例的 `sd` 是查询步长下中位值序列的总体标准差；查询步长变化会影响该数值，和上游 `get_stddev` 对 RRD 数据源的取数不完全一致。
- API 的 `samples` 和 `interval_seconds` 取当前探测 assignment。已下线系列没有当前配置时 `samples=0`、`interval_seconds=0`；前端优先用 `smoke_us` 数组长度推断样本数，推断不到才按 5 近似。历史轮次的样本数或探测间隔与当前配置不同时，detail 的丢包分档和缺口判断会有近似误差。
- 旧轮次（`pings_us` 为 NULL）没有逐样本数据；旧聚合桶（`rank_known=0`）不贡献 smoke，但其他聚合仍参与。混合新旧行时，新行仍可产生 smoke；升级只影响新数据。
- 从更早 schema 升级来的 5 分钟/1 小时聚合桶可能没有标准差（`stddev_known=0`）：查询返回 `null`，不会显示为 0，也不参与 `av sd`/`am/as`；旧桶在增量合并时仍保持未知，直到全量重建。
- uptime 来自按系列的规范解析地址集合变更，而不是上游的 `<rrd>.adr` 文件。首次观测记为基线，地址从未变化时 uptime 从首次观测起持续增长（不是未知），首次观测之前为未知。上游整轮全丢包后删除 `.adr`、使下次恢复重新计时的行为未实现；旧 agent 缺少 `resolved_set` 时按单个 `resolved_addr` 变化比较，多地址轮转下可能误判。
- 自动步长（未显式传 `step`）会同时对齐存储聚合粒度和请求系列探测间隔的最小公倍数，避免查询桶小于探测间隔或不能整除间隔时产生规则空桶和假缺口。显式 `step` 按调用方提供的值执行，并受存储粒度和最大 2000 点的限制。

## 5. 近似与未实现

- 详情档的 `findmax` 以每档查询桶内最大中位数近似，未实现上游的 `--end -int(age/detail.width)` 截断和 `width = overview.width` 采样；unison 分组、`×1.2` 与 `max_rtt` 封顶按 §1.3 实现。
- 总览和对比图的纵轴用查询数据最大值乘以约 `1.2` 近似，不是 RRDtool `--alt-autoscale-max` 的精确结果。横轴刻度是 §1.4 的近似规则，不是 RRDtool 自动 x-grid 的精确刻度。
- 没有 RRDtool 水印、边框、字体和 `--font*`；页面使用站点 CSS 主题。背景、uptime 和 nodata 用按点区间 `[t_i, t_{i+1})` 的矩形/多边形近似，未实现上游 `AREA`/`STACK` 在未知值上的全部传播，也没有 `HRULE:0` 零基线。
- Presentation 只接受 [配置参考](../../configuration.md#presentation) 列出的本地键。上游 2.9.0 的其他 Presentation 键会因严格 YAML 校验报未知字段并被拒绝，而不是被忽略；例如 `template`、`charset`、`htmltitle`、`graphborders`、`literalsearch`、`colortext`、`colorborder`、`colorbackground`、`overview.max_rtt`、`overview.median_color`、`overview.strftime`、`detail.strftime`、`charts`、`hierarchies`，以及 `detail` 的两列表 `table`（本地用 `detail.ranges` 映射）。
- 总览没有 Navigator 表单，但接受 URL `start`/`end` 和 `range`；无效参数静默回退。首页没有图内标题，没有 `overview.median_color`，也不实现上游的 `overview.max_rtt`。
- Navigator 文本时间只支持纯数字 epoch、`now`、`YYYY-MM-DD HH:MM[:SS]` 和 `YYYY-MM-DD`，按浏览器本地时区解析；不支持上游的全部相对时间写法、`epoch_start` / `epoch_end` 和 cropper 交互。标题为 `Navigator Graph from <source>`，没有上游的 `as seen from <slave>` 拼法。
- 总览系列来源名使用 agent/probe 字段，不是上游的 `General.display_name || hostname` 或 slave display_name；对比页使用独立的系列选择，不实现上游 `host =` 多路径语法和 `Presentation.charts` 的 Top-N 页面。
- 旧数据没有逐秩 smoke 时，detail 用桶 `[min,max]` 浅灰带近似（§1.1），不是上游逐样本 smoke；`samples` 为 1 或 2 时不回退。`smoke_us` 总数超过 60000 时 API 会省略整个响应的 smoke 字段，图表按缺少 smoke 的回退规则显示。
- 旧 agent 不发送 `resolved_set` 时，多地址轮转下的 uptime 可能误判为频繁换址；旧服务端会拒绝带 `pings_us`/`resolved_set` 的请求，因此升级顺序必须是先升级服务端，再升级 agent。

## 6. 对照验证

图表修改后应运行重写前的基准提交 `c575cb8` 与当前工作树的像素对照。对照使用相同合成数据、相同系列键、固定浏览器时钟、1280×2000 视口和 Chromium headless，比较整页可见文本、图例、页脚、消息、系列表、Graph API 响应载荷和每张图表截图。当前仓库报告记录 50 个场景、110 对图表，110 对像素一致、0 个执行错误；逐场景结果、并排截图和复现命令见 [`web/testdata/chart-parity/REPORT.md`](../../../web/testdata/chart-parity/REPORT.md) 与 [开发指南的测试章节](../../development.md#测试)。
