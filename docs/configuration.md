# 配置参考

SmokePing Go 只接受单个严格 YAML 文档。未知字段、重复映射键、多余文档、无效引用和超出范围的数值都会使加载失败；文件大小上限为 4 MiB。所有时长使用 Go duration 字符串，例如 `200ms`、`30s`、`24h`。

```bash
smokeping check --config /etc/smokeping/config.yaml
```

`check` 还会检查本机执行探测所需的平台/权限条件错误（例如只有 Linux 支持的 `closed` UDP 模式）。

## 环境变量与密钥文件

非敏感字段中的 `${NAME}` 会从环境变量展开；变量不存在或留下不完整的 `${` 时校验失败。目前支持展开的字段包括 Webhook 的 `url`、`headers` 值、SMTP 的 `host/from/to/username`、以及 agent 的 `server_url` 和 `token`。

以下密钥字段使用同一套 `${NAME}` 规则，另外支持 `@file:/absolute/or/relative/path`：

- `notifiers.*.secret`
- `notifiers.*.password`
- `agents.*.token`
- `agent.token`

密钥文件必须是最大 64 KiB 的普通文件，内容去除首尾空白后不能为空。`check` 和日志不会输出解析后的密钥值。

## server

| 字段 | 默认值 | 说明 |
|---|---|---|
| `listen` | `127.0.0.1:8080` | HTTP/HTTPS 监听地址。界面只读且没有内置登录，默认仅绑定回环地址。 |
| `data_dir` | `./data` | SQLite 数据库目录，文件名为 `smokeping.db`。相对路径按进程工作目录解析。 |
| `workers` | `64` | 并发探测轮次上限，1–4096。 |
| `freshness` | `10m` | 30s–24h。超过该窗口的轮次会被界面标为过期，且不会新入队告警评估；已入队轮次的失败重试和启动补偿不受后续变旧影响。 |
| `tls_cert`, `tls_key` | 空 | 同时设置时直接为 HTTP 服务启用 TLS（最低 TLS 1.2），必须成对出现。 |
| `base_url` | 空 | 告警通知中详情链接的前缀，末尾 `/` 会被去掉。 |
| `allow_insecure_agents` | `false` | 是否允许非回环连接通过明文 HTTP 调用 agent 同步接口。通常应保持关闭并由 HTTPS 或同机反向代理保护。 |

## storage

| 字段 | 默认值 | 约束 |
|---|---|---|
| `raw` | `48h` | 至少 1h，原始轮次保留时间。 |
| `rollup_5m` | `720h`（30 天） | 不得短于 `raw`，5 分钟聚合保留时间。 |
| `rollup_1h` | `17520h`（730 天） | 不得短于 `rollup_5m`，且不超过 20 年，1 小时聚合保留时间。 |

修改保留策略需要重启。已过期的原始/聚合行由后台维护任务分批删除。改变探测间隔、样本数或超时不会改变系列身份；改变主机、探测类型、端口、模式、地址族或执行节点会创建新的系列，旧历史保留至过期。

## probes

`probes` 是探测定义的映射，键名即目标引用的探测名，必须匹配 `[A-Za-z0-9][A-Za-z0-9._-]{0,63}`。

| 字段 | 默认值 | 说明 |
|---|---|---|
| `type` | 必填 | `ping`、`tcping` 或 `udping`。 |
| `family` | `auto` | `auto`、`ipv4` 或 `ipv6`。`auto` 在每轮解析时从可用地址中轮换选择。 |
| `samples` | `5` | 1–100，每轮发送的探测样本数。 |
| `spacing` | `1s` | 大于 0 且不超过 1h，同一轮样本的起始间隔。 |
| `timeout` | `2s` | 大于 0 且不超过 10m，单个样本超时。 |
| `interval` | `60s` | 1s–24h，必须为整数秒，轮次按该间隔对齐 UTC 时间线。 |
| `payload_size` | `56` | 16–65000。 |
| `port` | 无 | `tcping`/`udping` 必填，1–65535；`ping` 禁止设置。 |
| `mode` | `echo`（仅 `udping`） | `udping` 支持 `echo` 与 `closed`；其他类型禁止设置。 |

采样预算必须满足：

```text
(samples - 1) * spacing + timeout + timeout + min(interval / 10, 2s) <= interval
```

其中第二个 `timeout` 是每轮解析主机名的超时上限，`min(interval / 10, 2s)` 是调度器确定性 jitter 的最大延迟。两项都计入预算，避免解析或延迟后的轮次与下一轮重叠。

各类型语义：

- **`ping`**：ICMPv4/ICMPv6 Echo。先尝试无特权数据报 ICMP socket，再尝试需要额外权限的 raw ICMP socket。无法创建 socket 属于采集器基础设施故障，不写成目标丢包。
- **`tcping`**：对目标端口完成 TCP 三次握手并测量耗时，随后关闭连接。端口拒绝连接的样本不计 RTT，记为丢包并带 `refused` 错误。
- **`udping`，`mode: echo`**：发送带随机 nonce 的 UDP 载荷，只接受来源正确且载荷匹配 nonce 的回复。目标必须运行会回显数据的 UDP 服务；不回应数据的 UDP 服务不能用该模式测量延迟。
- **`udping`，`mode: closed`**：发送 UDP 数据报，把 ICMP Port Unreachable 作为目标可达的测量结果。端口开放或 ICMP 被过滤时会超时；该模式目前只在 Linux 上通过校验。它测量的是路径/主机响应，不是开放服务延迟。

主机名每轮在执行 RTT 计时前解析，缓存 TTL 为 60 秒（从解析成功时开始计时，同一 key 的并发未命中会合并为一次解析），并按轮次轮换该族的所有地址。IPv4-mapped IPv6 地址按 IPv4 处理。解析失败会记录为 100% 丢包、错误码 `dns`。权限不足、内部错误、关闭取消以及存在未尝试样本的不完整轮次不会形成目标丢包数据点。

## targets

| 字段 | 默认值 | 说明 |
|---|---|---|
| `id` | 必填 | `[A-Za-z0-9][A-Za-z0-9._-]{0,63}`，目标唯一标识，也用于 URL。 |
| `host` | 必填 | IPv4、IPv6（不写方括号，链路本地地址可带 `%zone`）或主机名。主机名仅允许 ASCII 字母、数字、`-`、`_` 标签。 |
| `group` | `Root` | 展示分组路径，如 `Internet/Web`。配置中会去掉首尾 `/`，每段最多 64 字符，总长最多 256。 |
| `title` | 等于 `id` | 展示名称，最多 256 字符。 |
| `probes` | 必填 | 非空、不重复的探测名列表。 |
| `agent` | 空 | 指定执行该目标的已注册 agent ID；空表示由中心进程执行。 |

目标至少需要一个探测；重复探测引用、未知探测和未知 agent 都会使配置无效。

## notifiers

键名为通知器名称，必须匹配探测 ID 相同的字符规则。所有通知器都有 `timeout`，默认 `10s`，范围 1s–2m。

### webhook

| 字段 | 说明 |
|---|---|
| `type: webhook` | 必填。 |
| `url` | `http` 或 `https` URL，不接受内嵌凭据、片段或空白。非回环地址的明文 HTTP 必须显式设置 `allow_insecure: true`。 |
| `secret` | 可选。设置后，以请求体计算 HMAC-SHA256，并发送 `X-SmokePing-Signature: sha256=<hex>`。 |
| `headers` | 可选映射，最多 32 项；名称不得为空或包含冒号/换行，值不得包含换行。 |
| `allow_insecure` | 允许非回环明文 HTTP，并关闭 Webhook 的 TLS 证书校验。只应在这类环境显式启用。 |

Webhook 只接受 2xx 响应，不跟随重定向。请求体是告警事件 JSON，包含 `event`、`rule`、目标/探测信息、当前指标、时间、详情链接和 `text`。

### smtp

| 字段 | 说明 |
|---|---|
| `type: smtp` | 必填。 |
| `host` | SMTP 主机，可写 `host` 或 `host:port`；省略端口时 `starttls`/`none` 用 25，`tls` 用 465。 |
| `from` | 发件人地址。 |
| `to` | 非空收件人列表。 |
| `username`, `password` | 可选；设置用户名时使用 SMTP PLAIN 认证。 |
| `tls` | `starttls`（默认）、`tls`（隐式 TLS）或 `none`。使用 `starttls` 时服务器必须声明支持 STARTTLS。 |

邮件为 UTF-8、`text/plain`、base64 正文。Webhook 与 SMTP 投递共享持久 outbox：首次失败后最多再尝试，累计最多 5 次，指数退避从 5 秒开始；达到上限后记录为永久失败并保留最近错误。投递语义为 at-least-once：投递成功与状态落库之间发生崩溃或关停时可能重发，接收端应使用 `Idempotency-Key` / `Message-ID` 等幂等键去重。进度和错误可在首页“最近通知投递”或 `/api/v1/notifications` 查看。

SMTP `username` 非空时使用 PLAIN 认证。Go 标准库只允许在 TLS 连接或 `localhost` 上使用该认证方式，因此远程 SMTP 服务器应配置 `tls: starttls` 或 `tls: tls`。

## alerts

```yaml
alerts:
  - name: loss-high
    on:
      groups: ["Internet/*"]
      targets: ["example-https"]
      probes: ["https"]
    conditions:
      - {field: loss_pct, op: gte, value: 20}
      - {field: rtt_median_ms, op: gt, value: 150}
    for: 3
    clear_for: 2
    repeat: 4h
    notify: [ops-webhook]
```

| 字段 | 默认值 | 说明 |
|---|---|---|
| `name` | 必填 | 规则唯一名称，字符规则同 ID。 |
| `on.groups`, `on.targets`, `on.probes` | 空 | 可选选择器；每个列表内部为 OR，非空列表之间为 AND；空列表表示不限。匹配使用 Go `path.Match`，所以 `*` 不跨 `/`，`Internet/*` 只匹配一层分组。 |
| `conditions` | 必填 | 1–16 条，全部满足才视为失败。 |
| `for` | `1` | 连续失败轮次数达到该值后进入告警，1–1000。 |
| `clear_for` | `1` | 告警状态下连续正常轮次数达到该值后恢复，1–1000。 |
| `repeat` | `0` | 告警持续期间的重发间隔，0 表示不重发，最大 720h。 |
| `notify` | 必填 | 非空且不重复的通知器列表，全部必须已定义。 |

条件字段为 `loss_pct`、`rtt_median_ms`、`rtt_avg_ms`、`rtt_max_ms`、`rtt_stddev_ms`；操作符为 `gt`、`gte`、`lt`、`lte`、`eq`、`ne`。如果当前轮次缺少规则引用的指标（例如 100% 丢包时没有 RTT），规则保持原状态并跳过，不把缺失数据当作恢复。

只有入队时处于新鲜窗口内的新写入原始轮次会进入告警队列；已入队轮次的失败重试和启动补偿不会因后续变旧被丢弃。迟到数据仍会入图和更新查询结果，但不改变告警状态，也不发送通知。状态转换和待发通知在同一个数据库事务中保存；正常恢复会发送 `resolved` 事件，`repeat` 只在告警仍持续时重发 `firing`。

## agents 与 agent

中心服务器上注册 agent：

```yaml
agents:
  edge-1:
    token: "${SMOKEPING_AGENT_TOKEN}"   # 24–4096 字节，不含空白或控制字符
```

token 必须为 24–4096 字节，且不能包含空白或控制字符（包括 CR、LF）。服务器只在内存运行时保存 token 的 SHA-256 摘要。目标通过 `agent: edge-1` 分配给该节点。agent 同步接口使用 `Authorization: Bearer <token>`；除回环连接外要求 HTTPS，除非 `server.allow_insecure_agents: true`。

agent 使用独立配置：

```yaml
agent:
  id: edge-1
  server_url: "https://monitor.example.com"
  token: "${SMOKEPING_AGENT_TOKEN}"
  state_dir: "/var/lib/smokeping-agent"
  poll_interval: 30s
  max_offline: 24h
```

| 字段 | 默认值 | 说明 |
|---|---|---|
| `id` | 必填 | 必须与中心注册 ID 一致。 |
| `server_url` | 必填 | 中心 URL；非回环明文 HTTP 必须显式 `allow_insecure: true`。 |
| `token` | 必填 | 24–4096 字节，不含空白或控制字符。 |
| `state_dir` | 必填 | 创建 `agent-spool.db`，持久保存尚未被中心确认的结果。 |
| `poll_interval` | `30s` | 1s–10m。 |
| `max_offline` | `24h` | 1m–720h。连续无法同步超过该时间后暂停探测，直到重新同步成功。 |
| `allow_insecure` | `false` | 允许非回环明文 HTTP，并关闭 TLS 证书校验。 |

agent 只主动连接中心，不需要开放入站端口。本地 spool 最多保留最新 10000 条已完成轮次；结果在服务器返回有效同步响应后才删除，重复上传由服务器按 `(series_key, scheduled_at)` 去重。agent 使用同步响应中的服务端接收/发送时间戳（NTP 四时间戳风格）校准调度时间线，旧服务端缺少新字段时回退旧算法。中心下发的只有探测配置，不包含通知器密码或其他 agent 的 token。

同机回环反向代理部署时，代理应覆盖或追加 `X-Forwarded-For`，使最右项为真实客户端地址；终止 TLS 的代理还应设置 `X-Forwarded-Proto: https`。多条同名 header 会合并后取最右值，服务端不信任 `X-Real-IP`；这些头仅在请求来自回环代理时使用，并用于按 IP 限流和 HSTS 判断。代理缺少有效转发头时会在 agent 同步路径告警一次。

## 重载

`serve` 收到 `SIGHUP` 时解析并校验新配置，成功后一次性切换运行快照。以下内容可热重载：

- `probes`、`targets`
- `alerts`、`notifiers`
- `agents`（包括 token）
- `server.freshness`、`server.base_url`、`server.allow_insecure_agents`

以下变更需要重启进程，重载会被拒绝且旧配置继续生效：

- `server.listen`
- `server.data_dir`
- `server.workers`
- `server.tls_cert` / `server.tls_key`
- `storage` 保留策略

无效配置、无效引用或平台校验失败不会破坏当前运行配置。删除的目标停止后续调度，其历史保留至保留期结束。
