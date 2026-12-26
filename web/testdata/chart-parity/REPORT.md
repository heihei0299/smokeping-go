# 原版折线图与当前实现对照

- 原版基准：`c575cb8`（重写前实现；Go 二进制在临时 worktree 中构建）。
- 当前实现：本次运行的工作树（Go 二进制重新构建）。
- 数据：同一批通过 `POST /api/v1/agent/sync` 注入的 30 小时合成数据；两个版本使用相同时间戳、相同系列键与相同 JSON 轮次。
- 浏览器：Chromium headless，1280×2000 视口，`zh-CN`、`UTC`；页面时钟固定在 `2026-12-26T10:44:00.000Z`，保证 x 轴与日期文本一致。
- 状态文本比较覆盖整页可见文本、图例、页脚、消息与系列表内容；仅归一化构建版本号和相对年龄（后者由服务端时钟生成），其余文本必须完全一致。
- 图像比较：`magick compare -metric AE` 统计不同像素数；0 表示像素级一致。

## 汇总

- 场景：50 个；与图相关的 API 查询/响应一致：50/50。
- 文本状态（消息、标题、图例、表注）：一致 50/50。
- 图表对：110 对；像素一致 110 对，存在差异 0 对，缺图/数量不一致 0 对。
- 执行错误：0 条。

Graph API 一致指请求 URL 一致（忽略 `compact`/`fields` 编码开关），且响应中的时间范围、步长、系列、点与统计载荷一致（忽略 `meta.created_at` 的服务启动时间差）。overview/compare 的 `fields=overlay` 响应按绘图所需的 `t`/`has_data`/median/stddev 投影后与全量响应比较；详情场景比较完整点字段。

## 逐场景结果

| 变体 | 场景 | 原版图表 | 当前图表 | 像素一致 | 最大差异像素 | 文本一致 | Graph 一致 |
|---|---|---:|---:|---:|---:|---|---|
| default | overview-default | 5 | 5 | 5/5 | 0 | 是 | 是 |
| default | overview-3h | 5 | 5 | 5/5 | 0 | 是 | 是 |
| default | overview-6h | 5 | 5 | 5/5 | 0 | 是 | 是 |
| default | overview-24h | 5 | 5 | 5/5 | 0 | 是 | 是 |
| default | overview-1w | 5 | 5 | 5/5 | 0 | 是 | 是 |
| default | overview-30d | 5 | 5 | 5/5 | 0 | 是 | 是 |
| default | overview-navigator | 5 | 5 | 5/5 | 0 | 是 | 是 |
| default | target-alpha-stack | 4 | 4 | 4/4 | 0 | 是 | 是 |
| default | target-alpha-quick-3h | 1 | 1 | 1/1 | 0 | 是 | 是 |
| default | target-alpha-quick-6h | 1 | 1 | 1/1 | 0 | 是 | 是 |
| default | target-alpha-quick-24h | 1 | 1 | 1/1 | 0 | 是 | 是 |
| default | target-alpha-quick-1w | 1 | 1 | 1/1 | 0 | 是 | 是 |
| default | target-alpha-quick-30d | 1 | 1 | 1/1 | 0 | 是 | 是 |
| default | target-alpha-navigator | 1 | 1 | 1/1 | 0 | 是 | 是 |
| default | target-beta-icmp-stack | 4 | 4 | 4/4 | 0 | 是 | 是 |
| default | target-beta-tcp-stack | 4 | 4 | 4/4 | 0 | 是 | 是 |
| default | target-beta-tcp-quick-3h | 1 | 1 | 1/1 | 0 | 是 | 是 |
| default | target-beta-tcp-quick-6h | 1 | 1 | 1/1 | 0 | 是 | 是 |
| default | target-beta-tcp-quick-24h | 1 | 1 | 1/1 | 0 | 是 | 是 |
| default | target-beta-tcp-quick-1w | 1 | 1 | 1/1 | 0 | 是 | 是 |
| default | target-beta-tcp-quick-30d | 1 | 1 | 1/1 | 0 | 是 | 是 |
| default | target-gappy-stack | 4 | 4 | 4/4 | 0 | 是 | 是 |
| default | target-gappy-quick-3h | 1 | 1 | 1/1 | 0 | 是 | 是 |
| default | target-lossy-stack | 4 | 4 | 4/4 | 0 | 是 | 是 |
| default | target-empty-stack | 0 | 0 | 0/0 | 0 | 是 | 是 |
| default | compare-default | 1 | 1 | 1/1 | 0 | 是 | 是 |
| default | compare-1h | 1 | 1 | 1/1 | 0 | 是 | 是 |
| default | compare-3h | 1 | 1 | 1/1 | 0 | 是 | 是 |
| default | compare-6h | 1 | 1 | 1/1 | 0 | 是 | 是 |
| default | compare-24h | 1 | 1 | 1/1 | 0 | 是 | 是 |
| default | compare-1w | 1 | 1 | 1/1 | 0 | 是 | 是 |
| default | compare-30d | 1 | 1 | 1/1 | 0 | 是 | 是 |
| default | compare-1y | 1 | 1 | 1/1 | 0 | 是 | 是 |
| default | compare-navigator | 1 | 1 | 1/1 | 0 | 是 | 是 |
| default | compare-single | 1 | 1 | 1/1 | 0 | 是 | 是 |
| logarithmic | target-alpha-stack | 4 | 4 | 4/4 | 0 | 是 | 是 |
| logarithmic | target-alpha-quick-3h | 1 | 1 | 1/1 | 0 | 是 | 是 |
| logarithmic | target-alpha-quick-24h | 1 | 1 | 1/1 | 0 | 是 | 是 |
| logarithmic | target-alpha-navigator | 1 | 1 | 1/1 | 0 | 是 | 是 |
| logarithmic | compare-default | 1 | 1 | 1/1 | 0 | 是 | 是 |
| loss-background | target-alpha-stack | 4 | 4 | 4/4 | 0 | 是 | 是 |
| loss-background | target-alpha-quick-3h | 1 | 1 | 1/1 | 0 | 是 | 是 |
| loss-background | target-gappy-stack | 4 | 4 | 4/4 | 0 | 是 | 是 |
| loss-background | compare-default | 1 | 1 | 1/1 | 0 | 是 | 是 |
| uptime-background | target-alpha-stack | 4 | 4 | 4/4 | 0 | 是 | 是 |
| uptime-background | target-alpha-quick-24h | 1 | 1 | 1/1 | 0 | 是 | 是 |
| uptime-background | compare-default | 1 | 1 | 1/1 | 0 | 是 | 是 |
| nodata-unison | target-alpha-stack | 4 | 4 | 4/4 | 0 | 是 | 是 |
| nodata-unison | target-gappy-stack | 4 | 4 | 4/4 | 0 | 是 | 是 |
| nodata-unison | compare-default | 1 | 1 | 1/1 | 0 | 是 | 是 |

## 选定的并排对照

每张并排图左侧为原版，右侧为当前实现。

### default / overview-3h / chart 0

![原版 | 当前](side-by-side/default--overview-3h--0.png)

### default / overview-3h / chart 1

![原版 | 当前](side-by-side/default--overview-3h--1.png)

### default / target-alpha-stack / chart 0

![原版 | 当前](side-by-side/default--target-alpha-stack--0.png)

### default / target-alpha-stack / chart 1

![原版 | 当前](side-by-side/default--target-alpha-stack--1.png)

### default / target-alpha-quick-3h / chart 0

![原版 | 当前](side-by-side/default--target-alpha-quick-3h--0.png)

### default / target-alpha-quick-24h / chart 0

![原版 | 当前](side-by-side/default--target-alpha-quick-24h--0.png)

### default / target-alpha-quick-30d / chart 0

![原版 | 当前](side-by-side/default--target-alpha-quick-30d--0.png)

### default / target-alpha-navigator / chart 0

![原版 | 当前](side-by-side/default--target-alpha-navigator--0.png)

### default / target-beta-tcp-quick-24h / chart 0

![原版 | 当前](side-by-side/default--target-beta-tcp-quick-24h--0.png)

### default / compare-24h / chart 0

![原版 | 当前](side-by-side/default--compare-24h--0.png)

### logarithmic / target-alpha-stack / chart 0

![原版 | 当前](side-by-side/logarithmic--target-alpha-stack--0.png)

### loss-background / target-alpha-stack / chart 0

![原版 | 当前](side-by-side/loss-background--target-alpha-stack--0.png)

### uptime-background / target-alpha-stack / chart 0

![原版 | 当前](side-by-side/uptime-background--target-alpha-stack--0.png)

### nodata-unison / target-gappy-stack / chart 0

![原版 | 当前](side-by-side/nodata-unison--target-gappy-stack--0.png)

## 全量图表对索引

- default / overview-default — 0: [原版](original/default/overview-default-0.png) / [当前](current/default/overview-default-0.png)；1: [原版](original/default/overview-default-1.png) / [当前](current/default/overview-default-1.png)；2: [原版](original/default/overview-default-2.png) / [当前](current/default/overview-default-2.png)；3: [原版](original/default/overview-default-3.png) / [当前](current/default/overview-default-3.png)；4: [原版](original/default/overview-default-4.png) / [当前](current/default/overview-default-4.png)

- default / overview-3h — 0: [原版](original/default/overview-3h-0.png) / [当前](current/default/overview-3h-0.png) / [并排](side-by-side/default--overview-3h--0.png)；1: [原版](original/default/overview-3h-1.png) / [当前](current/default/overview-3h-1.png) / [并排](side-by-side/default--overview-3h--1.png)；2: [原版](original/default/overview-3h-2.png) / [当前](current/default/overview-3h-2.png)；3: [原版](original/default/overview-3h-3.png) / [当前](current/default/overview-3h-3.png)；4: [原版](original/default/overview-3h-4.png) / [当前](current/default/overview-3h-4.png)

- default / overview-6h — 0: [原版](original/default/overview-6h-0.png) / [当前](current/default/overview-6h-0.png)；1: [原版](original/default/overview-6h-1.png) / [当前](current/default/overview-6h-1.png)；2: [原版](original/default/overview-6h-2.png) / [当前](current/default/overview-6h-2.png)；3: [原版](original/default/overview-6h-3.png) / [当前](current/default/overview-6h-3.png)；4: [原版](original/default/overview-6h-4.png) / [当前](current/default/overview-6h-4.png)

- default / overview-24h — 0: [原版](original/default/overview-24h-0.png) / [当前](current/default/overview-24h-0.png)；1: [原版](original/default/overview-24h-1.png) / [当前](current/default/overview-24h-1.png)；2: [原版](original/default/overview-24h-2.png) / [当前](current/default/overview-24h-2.png)；3: [原版](original/default/overview-24h-3.png) / [当前](current/default/overview-24h-3.png)；4: [原版](original/default/overview-24h-4.png) / [当前](current/default/overview-24h-4.png)

- default / overview-1w — 0: [原版](original/default/overview-1w-0.png) / [当前](current/default/overview-1w-0.png)；1: [原版](original/default/overview-1w-1.png) / [当前](current/default/overview-1w-1.png)；2: [原版](original/default/overview-1w-2.png) / [当前](current/default/overview-1w-2.png)；3: [原版](original/default/overview-1w-3.png) / [当前](current/default/overview-1w-3.png)；4: [原版](original/default/overview-1w-4.png) / [当前](current/default/overview-1w-4.png)

- default / overview-30d — 0: [原版](original/default/overview-30d-0.png) / [当前](current/default/overview-30d-0.png)；1: [原版](original/default/overview-30d-1.png) / [当前](current/default/overview-30d-1.png)；2: [原版](original/default/overview-30d-2.png) / [当前](current/default/overview-30d-2.png)；3: [原版](original/default/overview-30d-3.png) / [当前](current/default/overview-30d-3.png)；4: [原版](original/default/overview-30d-4.png) / [当前](current/default/overview-30d-4.png)

- default / overview-navigator — 0: [原版](original/default/overview-navigator-0.png) / [当前](current/default/overview-navigator-0.png)；1: [原版](original/default/overview-navigator-1.png) / [当前](current/default/overview-navigator-1.png)；2: [原版](original/default/overview-navigator-2.png) / [当前](current/default/overview-navigator-2.png)；3: [原版](original/default/overview-navigator-3.png) / [当前](current/default/overview-navigator-3.png)；4: [原版](original/default/overview-navigator-4.png) / [当前](current/default/overview-navigator-4.png)

- default / target-alpha-stack — 0: [原版](original/default/target-alpha-stack-0.png) / [当前](current/default/target-alpha-stack-0.png) / [并排](side-by-side/default--target-alpha-stack--0.png)；1: [原版](original/default/target-alpha-stack-1.png) / [当前](current/default/target-alpha-stack-1.png) / [并排](side-by-side/default--target-alpha-stack--1.png)；2: [原版](original/default/target-alpha-stack-2.png) / [当前](current/default/target-alpha-stack-2.png)；3: [原版](original/default/target-alpha-stack-3.png) / [当前](current/default/target-alpha-stack-3.png)

- default / target-alpha-quick-3h — 0: [原版](original/default/target-alpha-quick-3h-0.png) / [当前](current/default/target-alpha-quick-3h-0.png) / [并排](side-by-side/default--target-alpha-quick-3h--0.png)

- default / target-alpha-quick-6h — 0: [原版](original/default/target-alpha-quick-6h-0.png) / [当前](current/default/target-alpha-quick-6h-0.png)

- default / target-alpha-quick-24h — 0: [原版](original/default/target-alpha-quick-24h-0.png) / [当前](current/default/target-alpha-quick-24h-0.png) / [并排](side-by-side/default--target-alpha-quick-24h--0.png)

- default / target-alpha-quick-1w — 0: [原版](original/default/target-alpha-quick-1w-0.png) / [当前](current/default/target-alpha-quick-1w-0.png)

- default / target-alpha-quick-30d — 0: [原版](original/default/target-alpha-quick-30d-0.png) / [当前](current/default/target-alpha-quick-30d-0.png) / [并排](side-by-side/default--target-alpha-quick-30d--0.png)

- default / target-alpha-navigator — 0: [原版](original/default/target-alpha-navigator-0.png) / [当前](current/default/target-alpha-navigator-0.png) / [并排](side-by-side/default--target-alpha-navigator--0.png)

- default / target-beta-icmp-stack — 0: [原版](original/default/target-beta-icmp-stack-0.png) / [当前](current/default/target-beta-icmp-stack-0.png)；1: [原版](original/default/target-beta-icmp-stack-1.png) / [当前](current/default/target-beta-icmp-stack-1.png)；2: [原版](original/default/target-beta-icmp-stack-2.png) / [当前](current/default/target-beta-icmp-stack-2.png)；3: [原版](original/default/target-beta-icmp-stack-3.png) / [当前](current/default/target-beta-icmp-stack-3.png)

- default / target-beta-tcp-stack — 0: [原版](original/default/target-beta-tcp-stack-0.png) / [当前](current/default/target-beta-tcp-stack-0.png)；1: [原版](original/default/target-beta-tcp-stack-1.png) / [当前](current/default/target-beta-tcp-stack-1.png)；2: [原版](original/default/target-beta-tcp-stack-2.png) / [当前](current/default/target-beta-tcp-stack-2.png)；3: [原版](original/default/target-beta-tcp-stack-3.png) / [当前](current/default/target-beta-tcp-stack-3.png)

- default / target-beta-tcp-quick-3h — 0: [原版](original/default/target-beta-tcp-quick-3h-0.png) / [当前](current/default/target-beta-tcp-quick-3h-0.png)

- default / target-beta-tcp-quick-6h — 0: [原版](original/default/target-beta-tcp-quick-6h-0.png) / [当前](current/default/target-beta-tcp-quick-6h-0.png)

- default / target-beta-tcp-quick-24h — 0: [原版](original/default/target-beta-tcp-quick-24h-0.png) / [当前](current/default/target-beta-tcp-quick-24h-0.png) / [并排](side-by-side/default--target-beta-tcp-quick-24h--0.png)

- default / target-beta-tcp-quick-1w — 0: [原版](original/default/target-beta-tcp-quick-1w-0.png) / [当前](current/default/target-beta-tcp-quick-1w-0.png)

- default / target-beta-tcp-quick-30d — 0: [原版](original/default/target-beta-tcp-quick-30d-0.png) / [当前](current/default/target-beta-tcp-quick-30d-0.png)

- default / target-gappy-stack — 0: [原版](original/default/target-gappy-stack-0.png) / [当前](current/default/target-gappy-stack-0.png)；1: [原版](original/default/target-gappy-stack-1.png) / [当前](current/default/target-gappy-stack-1.png)；2: [原版](original/default/target-gappy-stack-2.png) / [当前](current/default/target-gappy-stack-2.png)；3: [原版](original/default/target-gappy-stack-3.png) / [当前](current/default/target-gappy-stack-3.png)

- default / target-gappy-quick-3h — 0: [原版](original/default/target-gappy-quick-3h-0.png) / [当前](current/default/target-gappy-quick-3h-0.png)

- default / target-lossy-stack — 0: [原版](original/default/target-lossy-stack-0.png) / [当前](current/default/target-lossy-stack-0.png)；1: [原版](original/default/target-lossy-stack-1.png) / [当前](current/default/target-lossy-stack-1.png)；2: [原版](original/default/target-lossy-stack-2.png) / [当前](current/default/target-lossy-stack-2.png)；3: [原版](original/default/target-lossy-stack-3.png) / [当前](current/default/target-lossy-stack-3.png)

- default / target-empty-stack: 无图表（0/0）

- default / compare-default — 0: [原版](original/default/compare-default-0.png) / [当前](current/default/compare-default-0.png)

- default / compare-1h — 0: [原版](original/default/compare-1h-0.png) / [当前](current/default/compare-1h-0.png)

- default / compare-3h — 0: [原版](original/default/compare-3h-0.png) / [当前](current/default/compare-3h-0.png)

- default / compare-6h — 0: [原版](original/default/compare-6h-0.png) / [当前](current/default/compare-6h-0.png)

- default / compare-24h — 0: [原版](original/default/compare-24h-0.png) / [当前](current/default/compare-24h-0.png) / [并排](side-by-side/default--compare-24h--0.png)

- default / compare-1w — 0: [原版](original/default/compare-1w-0.png) / [当前](current/default/compare-1w-0.png)

- default / compare-30d — 0: [原版](original/default/compare-30d-0.png) / [当前](current/default/compare-30d-0.png)

- default / compare-1y — 0: [原版](original/default/compare-1y-0.png) / [当前](current/default/compare-1y-0.png)

- default / compare-navigator — 0: [原版](original/default/compare-navigator-0.png) / [当前](current/default/compare-navigator-0.png)

- default / compare-single — 0: [原版](original/default/compare-single-0.png) / [当前](current/default/compare-single-0.png)

- logarithmic / target-alpha-stack — 0: [原版](original/logarithmic/target-alpha-stack-0.png) / [当前](current/logarithmic/target-alpha-stack-0.png) / [并排](side-by-side/logarithmic--target-alpha-stack--0.png)；1: [原版](original/logarithmic/target-alpha-stack-1.png) / [当前](current/logarithmic/target-alpha-stack-1.png)；2: [原版](original/logarithmic/target-alpha-stack-2.png) / [当前](current/logarithmic/target-alpha-stack-2.png)；3: [原版](original/logarithmic/target-alpha-stack-3.png) / [当前](current/logarithmic/target-alpha-stack-3.png)

- logarithmic / target-alpha-quick-3h — 0: [原版](original/logarithmic/target-alpha-quick-3h-0.png) / [当前](current/logarithmic/target-alpha-quick-3h-0.png)

- logarithmic / target-alpha-quick-24h — 0: [原版](original/logarithmic/target-alpha-quick-24h-0.png) / [当前](current/logarithmic/target-alpha-quick-24h-0.png)

- logarithmic / target-alpha-navigator — 0: [原版](original/logarithmic/target-alpha-navigator-0.png) / [当前](current/logarithmic/target-alpha-navigator-0.png)

- logarithmic / compare-default — 0: [原版](original/logarithmic/compare-default-0.png) / [当前](current/logarithmic/compare-default-0.png)

- loss-background / target-alpha-stack — 0: [原版](original/loss-background/target-alpha-stack-0.png) / [当前](current/loss-background/target-alpha-stack-0.png) / [并排](side-by-side/loss-background--target-alpha-stack--0.png)；1: [原版](original/loss-background/target-alpha-stack-1.png) / [当前](current/loss-background/target-alpha-stack-1.png)；2: [原版](original/loss-background/target-alpha-stack-2.png) / [当前](current/loss-background/target-alpha-stack-2.png)；3: [原版](original/loss-background/target-alpha-stack-3.png) / [当前](current/loss-background/target-alpha-stack-3.png)

- loss-background / target-alpha-quick-3h — 0: [原版](original/loss-background/target-alpha-quick-3h-0.png) / [当前](current/loss-background/target-alpha-quick-3h-0.png)

- loss-background / target-gappy-stack — 0: [原版](original/loss-background/target-gappy-stack-0.png) / [当前](current/loss-background/target-gappy-stack-0.png)；1: [原版](original/loss-background/target-gappy-stack-1.png) / [当前](current/loss-background/target-gappy-stack-1.png)；2: [原版](original/loss-background/target-gappy-stack-2.png) / [当前](current/loss-background/target-gappy-stack-2.png)；3: [原版](original/loss-background/target-gappy-stack-3.png) / [当前](current/loss-background/target-gappy-stack-3.png)

- loss-background / compare-default — 0: [原版](original/loss-background/compare-default-0.png) / [当前](current/loss-background/compare-default-0.png)

- uptime-background / target-alpha-stack — 0: [原版](original/uptime-background/target-alpha-stack-0.png) / [当前](current/uptime-background/target-alpha-stack-0.png) / [并排](side-by-side/uptime-background--target-alpha-stack--0.png)；1: [原版](original/uptime-background/target-alpha-stack-1.png) / [当前](current/uptime-background/target-alpha-stack-1.png)；2: [原版](original/uptime-background/target-alpha-stack-2.png) / [当前](current/uptime-background/target-alpha-stack-2.png)；3: [原版](original/uptime-background/target-alpha-stack-3.png) / [当前](current/uptime-background/target-alpha-stack-3.png)

- uptime-background / target-alpha-quick-24h — 0: [原版](original/uptime-background/target-alpha-quick-24h-0.png) / [当前](current/uptime-background/target-alpha-quick-24h-0.png)

- uptime-background / compare-default — 0: [原版](original/uptime-background/compare-default-0.png) / [当前](current/uptime-background/compare-default-0.png)

- nodata-unison / target-alpha-stack — 0: [原版](original/nodata-unison/target-alpha-stack-0.png) / [当前](current/nodata-unison/target-alpha-stack-0.png)；1: [原版](original/nodata-unison/target-alpha-stack-1.png) / [当前](current/nodata-unison/target-alpha-stack-1.png)；2: [原版](original/nodata-unison/target-alpha-stack-2.png) / [当前](current/nodata-unison/target-alpha-stack-2.png)；3: [原版](original/nodata-unison/target-alpha-stack-3.png) / [当前](current/nodata-unison/target-alpha-stack-3.png)

- nodata-unison / target-gappy-stack — 0: [原版](original/nodata-unison/target-gappy-stack-0.png) / [当前](current/nodata-unison/target-gappy-stack-0.png) / [并排](side-by-side/nodata-unison--target-gappy-stack--0.png)；1: [原版](original/nodata-unison/target-gappy-stack-1.png) / [当前](current/nodata-unison/target-gappy-stack-1.png)；2: [原版](original/nodata-unison/target-gappy-stack-2.png) / [当前](current/nodata-unison/target-gappy-stack-2.png)；3: [原版](original/nodata-unison/target-gappy-stack-3.png) / [当前](current/nodata-unison/target-gappy-stack-3.png)

- nodata-unison / compare-default — 0: [原版](original/nodata-unison/compare-default-0.png) / [当前](current/nodata-unison/compare-default-0.png)


## 全量产物

- 原版图表：`original/<variant>/<scenario>-<index>.png`
- 当前图表：`current/<variant>/<scenario>-<index>.png`
- 机器可读结果：[comparison.json](comparison.json)
- 捕获状态：[metrics.json](metrics.json)

## 复现

```bash
cd web
PARITY_T0=1798281840 PLAYWRIGHT_CHROMIUM_EXECUTABLE=/usr/bin/chromium npm run capture:charts
```

`PARITY_T0` 可使用 Unix 秒、毫秒或 ISO 时间；省略时取运行时刻的分钟，以便对照结果可复现。
