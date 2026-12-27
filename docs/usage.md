# 使用指南

本指南说明服务端和 agent 命令、探测类型、页面与图表、数据查询、告警通知、远程 agent 及 Web / API。配置字段见 [配置参考](configuration.md)，安装与升级见 [部署文档](deploy.md)。

## 命令

| 命令 | 用途 |
|---|---|
| `smokeping serve --config PATH [--log-level LEVEL]` | 启动调度、探测、存储、告警、通知、Web / API 与 agent 同步服务 |
| `smokeping agent --config PATH [--log-level LEVEL]` | 启动远程探测 agent |
| `smokeping check --config PATH [--agent]` | 严格校验配置；服务端模式还检查本机执行探测所需的平台条件 |
| `smokeping once --config PATH --target ID --probe NAME [--json]` | 立即执行一轮探测并输出结果，不写入数据库 |
| `smokeping version` | 输出构建版本 |
| `smokeping help` | 输出命令帮助 |

`--log-level` 可取 `debug`、`info`（默认）、`warn` 或 `error`。退出码：`0` 成功；`1` 配置、运行或探测基础设施错误；`2` 用法错误。

`serve` 收到 `SIGHUP` 后会重新加载配置：

```bash
kill -HUP "$(pidof smokeping)"
```

修改 `server.listen`、`server.data_dir`、`server.workers`、TLS 配置或 `storage` 保留策略需要重启进程；其余支持热重载的字段见[热重载](configuration.md#重载)。

`check` 会执行配置语法与语义校验，并在服务端模式下检查本机实际执行的目标/探测组合。例如 `udping` 的 `mode: closed` 目前只允许在 Linux 上使用；分配给远程 agent 的目标不会按中心节点平台检查，而由 agent 启动或同步时检查。

## 探测类型

| 类型 | 模式 | 行为 |
|---|---|---|
| `ping` | — | 发送 ICMP Echo Request，测量 Echo Reply。先尝试无特权 ICMP 数据报 socket，失败后再尝试 raw ICMP socket。 |
| `tcping` | — | 对目标端口完成 TCP 三次握手并计时，随后关闭连接。端口拒绝连接计为丢包，错误码为 `refused`。 |
| `udping` | `echo`（默认） | 发送带随机 nonce 的 UDP 载荷，只接受来源正确且载荷前缀匹配 nonce 的回复。目标必须运行会回显数据的 UDP 服务。 |
| `udping` | `closed` | 发送 UDP 数据报，以 ICMP Port Unreachable 作为目标可达的测量结果。目标端口开放或 ICMP 被过滤时会超时；目前仅 Linux 通过校验。 |

每个探测可设置 `samples`（每轮样本数）、`spacing`、`timeout`、`interval`、`payload_size`、`family`（`auto`、`ipv4`、`ipv6`）以及类型相关的 `port` / `mode`。配置校验会强制满足探测预算：

```text
(samples - 1) * spacing + 2 * timeout + min(interval / 10, 2s) <= interval
```

其中第二个 `timeout` 是每轮主机名解析的预算，`min(interval/10, 2s)` 是调度抖动的最大延迟。主机名在进入 RTT 计时前解析，解析结果缓存 60 秒；当前探测的地址族有多个可用地址时按轮次轮换，并记录该轮所有可用地址的排序去重集合（`resolved_set`）。

探测基础设施问题——例如无法创建 ICMP/TCP/UDP socket、权限不足、取消或未尝试任何样本——会作为基础设施故障记录和计数，不会写成目标丢包。DNS 解析失败则是该轮 100% 丢包，错误码为 `dns`。

## 页面与图表

| 页面 | 路径 | 内容 |
|---|---|---|
| 总览 | `/` | 按分组列出目标和探测的最新状态，以及每个目标的总览小图 |
| 目标详情 | `/target/{id}?probe=NAME` | 某目标的单个探测系列、最新指标、详情图、数据表和当前告警 |
| 多主机对比 | `/compare` | 从全部目标/探测系列中选择最多 24 个并叠加对比 |

详情页在目标不存在、`probe` 不存在或目标没有可用探测时返回 404。`/compare` 未选择有效系列时不显示图表。

### 详情图

详情页默认按 `presentation.detail.ranges` 中的时间档逐档独立请求 `/api/v1/graph` 并堆叠（默认四档：`3h`、`30h`、`10d`、`360d`）。某一档加载失败或没有数据时不会创建该档图表，也不参与 `unison_tolerance` 上限分组。详情图包括：

- `floor(samples/2)` 层灰阶 smoke 带（`samples >= 3` 时）；
- `median` 折线，以及按丢包分档着色的 `median ± swidth` 带；
- 可选的整幅丢包背景、uptime 背景、`nodata_color` 区间填充；
- 固定 `Seconds` 纵轴，线性模式固定从 `0` 到当前档上限，`logarithmic: true` 时使用对数轴；
- 与原版一致的英文图例字段，包括 `median rtt`、`packet loss`、本地附加的 `packet loss window`、`loss color`、`probe` 和日期。

`packet loss window` 显示整窗收发总数及 `1 - Σrecv / Σsent` 丢包率。旧轮次或迁移前的聚合桶缺少逐样本 RTT 时，详情图会尝试用桶的 `[min,max]` 浅灰带近似 smoke；`samples` 为 `1` 或 `2` 时不回退。完整绘制规则、颜色分档和与原版的差异见 [图表参考](reference/original/GRAPHS.md)。

### 总览小图

首页每个目标卡片一张小图，叠加该目标的所有探测系列。纵轴为固定线性范围，显示每条系列的 `median` 折线与 `median ± rtt_stddev/2` 带，图例使用 `av md / av ls / av sd / am/as`。尺寸和默认范围来自 `presentation.overview`（默认 `600×50`、`10h`），不应用详情图的 `max_rtt` 或对数模式。

小图按可见性懒创建：进入视口附近后才建立 uPlot 实例。总览的 `/api/v1/graph` 请求按系列分批：不超过 240 个系列时每批 24 个，超过 240 个时每批最多 48 个；请求带 `uptime=0&smoke=0&compact=1&fields=overlay`，只返回绘图需要的字段。各批返回后逐批合并；数据变化优先原地更新已有图表实例，系列集合或结构变化时重建。某批失败时保留已经显示的图表，只有尚无数据时才显示错误。

### 多主机对比

`/compare` 最多叠加 24 个系列。系列选择器在可选项超过 40 个时显示筛选框，筛选后最多展示前 200 项，已选但未显示的系列通过隐藏表单字段保留。对比图复用 `presentation.detail.width/height` 和 `multihost.colors`，显示 `median` 折线与 `median ± rtt_stddev/2` 带；图例字段为 `av md / av ls / sd / am/as`，其中 `sd` 是中位序列的总体标准差，`av sd`（`am/as` 的分母）是各点样本标准差的平均。

纵轴固定从 `0` 到按数据最大值乘以约 `1.2` 得到的上限，并受 `detail.max_rtt` 封顶；`logarithmic` 生效，`unison_tolerance` 不作用于对比图。对比请求同样带 `uptime=0&smoke=0&compact=1&fields=overlay`，不堆叠详情时间档。

### 时间范围与 Navigator

页面工具栏提供快捷时间范围：

- 总览和详情页：`3h`、`6h`、`24h`、`1w`、`30d`；
- 对比页：`1h`、`3h`、`6h`、`24h`、`1w`、`30d`、`1y`。

详情页点击快捷按钮会从默认时间档堆叠切换为单张快捷曲线；再点当前按钮会清除快捷范围并回到配置时间档。快捷范围保存在 URL 的 `range` 参数中。总览的快捷按钮覆盖 `presentation.overview.range`；对比页的按钮决定对比窗口，默认 `24h`。

详情和对比页的 Navigator 表单通过 GET 提交 `start` 和 `end`；总览页没有 Navigator 表单，但同样接受 URL 参数。时间支持非负 epoch 秒、`YYYY-MM-DD HH:MM[:SS]`、`YYYY-MM-DD` 和 `now`，按浏览器本地时区解析。有效的 `start`/`end` 优先于 `range`；只给 `start` 时结束时间取当前时间，只给 `end` 时开始时间取 `end - 1 小时`，`end` 超过当前时间时先截到当前时间，且结束时间必须晚于开始时间。完整格式、默认值及无效范围在各页面的回退方式见 [配置参考](configuration.md#图表时间范围navigator)。

## 数据与查询

每轮探测保存发送数、接收数、最小 / 中位 / 平均 / 最大 RTT、总体标准差、错误码、选中解析地址、规范地址集合和逐样本排序 RTT（schema v5 起；旧数据可能没有逐样本信息）。默认保留期为原始轮次 48 小时、5 分钟聚合 30 天、1 小时聚合 730 天。

查询根据起始时间自动选择原始表、5 分钟聚合表或 1 小时聚合表，输出固定步长的点列。没有数据的桶标记为 `has_data: false`，指标字段为 `null`（`compact=1` 时省略 `null` 和零值可选字段），不会把缺失数据当成 0 延迟或 0 丢包。`/api/v1/series` 和 `/api/v1/graph` 单次最多返回 2000 个点；未显式指定 `step` 时，服务端会选择对齐存储粒度和所查系列探测间隔最小公倍数的步长，避免出现规则空桶和假缺口。显式 `step` 使用 Go duration 写法（例如 `step=300s`），且必须对齐到所选存储粒度。

图表统计由 API 对返回的桶计算：`av_md_ms` 是有数据桶的中位 RTT 平均，`av_ls_pct` 是丢包率平均，`av_sd_ms` 是各桶 RTT 标准差的平均，`median_sd_ms` 是中位序列的总体标准差，`am_as = av_md_ms / av_sd_ms`；`total_sent` / `total_received` / `total_loss_pct` 则按整窗收发数汇总。

## 告警与通知

告警规则由选择器、1 到 16 条条件、滞回计数和通知器列表组成。条件可比较 `loss_pct`、`rtt_median_ms`、`rtt_avg_ms`、`rtt_max_ms`、`rtt_stddev_ms`，操作符包括 `gt`、`gte`、`lt`、`lte`、`eq`、`ne`。规则在所有条件都满足时判定为失败；连续失败达到 `for` 后进入 `firing`，连续正常达到 `clear_for` 后发送 `resolved`，`repeat` 控制告警持续期间的重发间隔。若当前轮次缺少某条规则引用的指标，例如 100% 丢包时没有 RTT，规则保持原状态，不把缺失数据当作恢复。

只有入队时仍处于 `server.freshness` 窗口内的原始轮次才会进入告警队列；迟到数据仍可查询和绘图，但不会改变告警状态。入队后的重试和启动补偿不受后续变旧影响。状态转换和待发通知在同一个数据库事务中保存。乱序旧轮次的跳过规则、规则变更对积压队列的影响以及超过 `storage.raw` 的队列清理见[配置参考](configuration.md#alerts)。

通知由持久 outbox 投递：失败后最多尝试 5 次，重试间隔从 5 秒指数增长；成功和失败状态都会记录。投递语义为 at-least-once，接收端应使用 `Idempotency-Key` 或邮件 `Message-ID` 去重。Webhook 支持 HMAC-SHA256 签名（`X-SmokePing-Signature: sha256=<hex>`）；SMTP 支持 `starttls`、`tls` 和 `none`。字段和投递细节见 [配置参考](configuration.md#notifiers)。

## 分布式 agent

中心节点在 `agents` 中注册 agent ID 及其认证方式（`public_key` 请求签名、`enrollment: true` 一次性登记，或旧版 bearer `token`），再用目标的 `agent` 字段把目标分配给该节点。agent 使用独立配置运行 `smokeping agent --config PATH`，主动轮询 `POST /api/v1/agent/sync`，不需要开放入站端口。

agent 只接收分配给自己的 assignment，按本地调度执行探测；完成的轮次先写入本地 SQLite spool（默认最多保留最新 10000 条），服务端返回有效同步响应后才删除。服务端按 `(series_key, scheduled_at)` 去重：内容一致的重传计入 `duplicates`，不会重复存储；同键但内容不一致的上传计入 `rejected`，原因为 `conflict`，保留先写入的旧值。agent 收到有效同步响应后仍会删除该批 spool，因此冲突项重传同一 payload 无济于事。agent 使用同步响应中的服务端接收时间和发送时间进行 NTP 风格时钟校准；小幅偏差平滑处理，大幅偏差会重新对齐调度。

同步协议版本为 1；请求认证协议 v2 使用每个 agent 独立的 Ed25519 密钥对请求签名，并带时间戳与一次性 nonce 防重放。启用 `enrollment: true` 的 agent 用 `smokeping agent join-token` 签发的一次性 token 调用 `/api/v1/agent/enroll` 登记公钥，之后携带短时 `X-Agent-Session` 并在到期前调用 `/api/v1/agent/renew`；同步响应可用中心签名公钥校验 `assignments_signature`。详见 [配置参考](configuration.md#agents-与-agent)。`pings_us`（逐样本 RTT）和 `resolved_set`（该轮所有可用解析地址的规范集合）是可选字段，但服务端严格解码未知 JSON 字段。升级时必须先升级中心服务端，再升级 agent：旧服务端会拒绝带新字段的 agent 请求。旧 agent 仍可工作，但缺少 `resolved_set` 时 uptime 只能按单个 `resolved_addr` 的变化判断，多地址轮转时可能误判地址变化。

除回环连接外，agent 同步要求 HTTPS；仅在明确设置 `server.allow_insecure_agents: true`（或 agent 侧的 `allow_insecure: true`）后才允许明文 HTTP 或跳过 TLS 证书校验。经回环反向代理部署时，代理必须正确覆盖或追加 `X-Forwarded-For` 并设置 `X-Forwarded-Proto`；服务端只信任来自回环代理的转发头。完整配置见 [配置参考](configuration.md#agents-与-agent)。

## Web 与 API

Web 界面只读，没有内置登录。默认监听 `127.0.0.1:8080`；需要跨主机访问时，应放在带认证和 TLS 的反向代理后，详见 [部署文档](deploy.md#对外访问)。

| 路径 | 说明 |
|---|---|
| `GET /` | 总览页面壳；页面组件请求 `/api/v1/targets` 和 `/api/v1/notifications` 后渲染 |
| `GET /target/{id}?probe=NAME` | 目标详情页面壳；无效目标或探测返回 404 |
| `GET /compare?series_key=K...` | 多主机对比页面；可选 `range`、`start`、`end` |
| `GET /api/v1/targets` | 目标、分组、系列及每个系列的最新状态 |
| `GET /api/v1/targets/{id}` | 单个目标的系列/状态、匹配告警及 `detail_ranges` |
| `GET /api/v1/series?series_key=K&from=...&to=...[&step=][&smoke=0][&uptime=0]` | 单系列点列；`from`/`to` 为 RFC 3339；最多 2000 点；默认包含 `smoke_us` 和 `uptime_s` |
| `GET /api/v1/graph?series_key=K...[&range=24h][&step=][&smoke=0][&uptime=0][&compact=1][&fields=overlay]` | 多系列图数据；`series_key` 可重复或以逗号分隔，单请求最多 48 个系列；`from`/`to` 可替代 `range` |
| `GET /api/v1/alerts` | 全部告警状态 |
| `GET /api/v1/notifications` | 最近 50 条通知 outbox 记录 |
| `GET /api/v1/status` | 版本、配置版本、启动时间、目标/系列数量和进程计数器 |
| `POST /api/v1/agent/sync` | agent 同步接口；v1 Bearer token 或 v2 请求签名 + 可选 session |
| `POST /api/v1/agent/enroll` | 一次性 join token 登记公钥并签发 session 凭据 |
| `POST /api/v1/agent/renew` | 用 v2 请求签名续签 session 凭据 |
| `GET /healthz` | 进程存活；返回 `ok` |
| `GET /readyz` | 配置已加载且 SQLite 可访问；不可用时返回 503 |
| `GET /metrics` | Prometheus 文本格式指标；含 agent 认证成功/失败、登记与续签计数，以及告警乱序跳过计数（`smokeping_alert_rounds_skipped_out_of_order_total`） |

`/api/v1/graph` 的 `range` 可取 `1h`、`3h`、`6h`、`24h`、`7d`、`1w`、`30d`、`1y`（默认 `24h`）。每个系列返回 `meta`、`points`、`probe_desc`、`samples`、`interval_seconds` 和 `stats`。`compact=1` 省略点中的空值可选字段；`fields=overlay` 只允许这一个取值，点只保留 `t`、`has_data`、`rtt_median_ms` 和 `rtt_stddev_ms`（值为空时省略），统计对象仍保持完整。

API 对 `GET`/`HEAD` 和 agent 同步有进程内限流，agent 认证失败会触发按客户端地址的指数退避。页面带 CSP、`X-Content-Type-Options: nosniff`、`X-Frame-Options: DENY` 和 `Referrer-Policy: no-referrer`；TLS 或受信任代理声明 HTTPS 时添加 HSTS。API 响应默认 `Cache-Control: no-store`。客户端发送 `Accept-Encoding: gzip` 时，足够大的 HTML/JSON 响应会压缩；`/static/dist/assets/` 使用随构建生成的 `.br` / `.gz` sidecar 做内容协商。agent 请求体最大 2 MiB、单次最多 500 条结果，内容超出或 JSON 非法会返回对应 4xx。

## 与 Perl 版 SmokePing 的差异

- 配置是严格校验的单个 YAML 文档，不支持上游 `@include`、`@define` 或 Perl 探测模块；迁移旧配置需要手工改写。
- 数据保存在 SQLite 中，不读写 RRD 文件，也不依赖 RRDtool。
- 内置 `ping`、`tcping`、`udping`，不调用外部探测程序。
- 三类图对齐 SmokePing 2.9.0 的数据口径和主要视觉要素，但不提供上游 CGI 菜单、RRDtool 水印、边框和字体；x 轴刻度和 SI 文本是近似实现；`findmax`/纵轴共用、`overview`/`compare` 的固定上限按查询数据近似。仅实现配置参考列出的 Presentation 键，上游的 `template`、`htmltitle`、`strftime`、`graphborders`、`overview.max_rtt`、`charts` 等键会因严格校验被拒绝。
- uptime 背景和 `Link Up` 行默认关闭，需要显式设置 `presentation.detail.uptime_background: true`。uptime 按系列记录的规范解析地址集合变化计算；不实现上游在整轮全丢包后删除 `.adr` 导致重新计时行为。
- `/compare` 是独立的探测系列叠加页面，不使用上游 target 的 `host =` 多路径语法，也不堆叠 detail 时间档。
- 旧数据缺少逐样本 RTT 或 rank 聚合时，smoke 和按丢包分档的绘制使用文档所述的近似或回退规则。

完整的图表公式、逐项差异和仍为近似的部分见 [图表参考](reference/original/GRAPHS.md)。
