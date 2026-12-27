# 配置参考

SmokePing Go 的服务端和 agent 都使用单个 YAML 配置文档，文件大小上限为 4 MiB。配置采用严格校验：

- 未知字段、重复映射键、额外的 YAML 文档和 YAML alias 都会失败；
- 所有 `Duration` 字段使用 Go duration 字符串，例如 `200ms`、`30s`、`24h`；
- 数值不能是 NaN 或无穷大，引用必须存在，枚举和范围必须合法；
- `presentation` 中的时间跨度使用单独的上游写法 `<正整数><s|m|h|d|w|y>`，其中 `y` 表示 365 天。

先校验再启动：

```bash
smokeping check --config /etc/smokeping/config.yaml
smokeping check --agent --config /etc/smokeping/agent.yaml
```

服务端模式的 `check` 会额外检查本机实际执行的探测是否受当前平台支持。分配给远程 agent 的探测由 agent 启动和同步时检查；`check --agent` 校验 agent 配置本身。

## 顶层配置块

| 配置块 | 用途 |
|---|---|
| `server` | 监听地址、数据目录、并发 worker、TLS、新鲜度窗口和 agent 明文访问策略 |
| `storage` | 原始数据、5 分钟聚合和 1 小时聚合的保留时间 |
| `presentation` | 图表尺寸、时间档、配色和可选图层 |
| `probes` | 探测定义，供目标按名称引用 |
| `targets` | 被监控的主机及其探测列表 |
| `alerts` | 告警规则 |
| `notifiers` | Webhook 和 SMTP 通知目标 |
| `agents` | 中心节点注册的远程 agent 及 token |
| `agent` | agent 进程自身的外联、轮询和本地 spool 配置 |

服务端配置至少需要一个目标；agent 配置必须包含 `agent` 块。以下是一个可直接通过服务端校验的最小配置：

```yaml
server:
  listen: "127.0.0.1:8080"
  data_dir: "./data"

probes:
  icmp:
    type: ping
    interval: 60s

targets:
  - id: loopback
    host: 127.0.0.1
    probes: [icmp]
```

更完整的示例见 [`examples/config.yaml`](../examples/config.yaml)，agent 示例见 [`examples/agent.yaml`](../examples/agent.yaml)，容器默认配置见 [`deploy/config.yaml`](../deploy/config.yaml)。

## 环境变量与密钥

`${NAME}` 会从进程环境变量展开。变量不存在、名称不符合 `[A-Za-z_][A-Za-z0-9_]*` 或展开后残留不完整的 `${` 都会使配置失败。

支持 `${NAME}` 的字符串字段：

- `notifiers.<name>.url`（Webhook）；
- `notifiers.<name>.headers.<header>` 的值；
- `notifiers.<name>.host`、`from`、`to[]`、`username`（SMTP）；
- `agent.server_url`。

以下密钥字段除 `${NAME}` 外还支持 `@file:/absolute/or/relative/path`：

- `notifiers.<name>.secret`（Webhook）；
- `notifiers.<name>.password`（SMTP）；
- `agents.<id>.token`（中心节点注册 token）；
- `agent.token`（agent 客户端 token）。
- `agent.enrollment_token`（一次性登记 token，即 join token）。

`@file:` 读取的必须是普通文件，大小不超过 64 KiB，内容去除首尾空白后不能为空。相对路径按进程当前工作目录解析。配置错误和日志不会输出解析后的密钥值。token 字段统一要求 24–4096 字节，不能包含空白或控制字符。

容器不会自动继承宿主机的环境变量或文件；通过 Compose / `docker run` 提供的环境变量和挂载文件必须在容器内可见。部署示例见 [部署文档](deploy.md#密钥与敏感配置env--file)。

## server

| 字段 | 默认值 | 约束与说明 |
|---|---|---|
| `listen` | `127.0.0.1:8080` | HTTP/HTTPS 监听地址。界面只读且没有内置登录，默认仅监听回环地址。 |
| `data_dir` | `./data` | SQLite 数据库目录，文件名为 `smokeping.db`。相对路径按进程工作目录解析。 |
| `workers` | `64` | 本地探测轮次的最大并发数，1–4096。修改需要重启。 |
| `freshness` | `10m` | 30s–24h。同一窗口同时用于两个用途：**展示 stale**（超过窗口未见到新轮次的系列在界面标为过期）与**告警准入**（只有 `scheduled_at` 在该窗口内的新轮次才进入告警队列）。调大或调小该值会同时放宽或收紧这两项判断。 |
| `tls_cert`、`tls_key` | 未设置 | 必须同时设置。设置后服务直接使用 TLS（最低 TLS 1.2）。修改需要重启。 |
| `tls_client_ca` | 未设置 | 客户端证书 CA（PEM 文件）。设置后 `POST /api/v1/agent/*` 还要求已验证的客户端证书：CN 或 DNS SAN 必须等于 agent ID，URI SAN 必须等于 agent ID 或为 `spiffe://<trust-domain>/agent/<agentID>`（路径完全匹配）；Web 界面不强制客户端证书。该选项要求服务端直接终止 TLS，TLS 由反向代理终止时不要设置。需要同时设置 `tls_cert`/`tls_key`。修改需要重启。 |
| `base_url` | 未设置 | 告警通知中详情链接的前缀，末尾 `/` 会被去掉。链接格式为 `<base_url>/target/<target-id>?probe=<probe-name>`。 |
| `allow_insecure_agents` | `false` | 是否允许非回环连接以明文 HTTP 调用 agent 同步接口。通常应保持关闭，由 HTTPS 或带 TLS 的同机反向代理保护。 |

## storage

| 字段 | 默认值 | 约束 |
|---|---|---|
| `raw` | `48h` | 至少 `1h`，原始轮次的保留时间。 |
| `rollup_5m` | `720h`（30 天） | 不得短于 `storage.raw`，5 分钟聚合的保留时间。 |
| `rollup_1h` | `17520h`（730 天） | 不得短于 `storage.rollup_5m`，且不超过 20 年，1 小时聚合的保留时间。 |

修改保留策略需要重启。后台维护任务每 5 分钟分批删除过期数据。用于 uptime 的地址变更记录随 `rollup_1h` 保留点清理，并为每个系列保留切点之前的最新一条记录作为锚点。

`storage.raw` 的保留期是告警评估积压的硬上限：超过 raw 保留期仍未评估的队列行（`alert_pending`）会在后台维护时作为孤儿清理，对应轮次不再评估，也不会触发告警。本次清理的数量记入 `MaintenanceStats.AlertPendingOrphans`，维护日志 `retention maintenance completed` 的 `alert_pending_orphans` 字段给出计数；计数大于 0 时还会输出 `alert queue rows dropped by retention` 警告。

系列键由目标 ID、探测名、执行 agent ID、主机、探测类型、地址族、端口和 UDP 模式共同决定。修改标题、分组、样本数、样本间隔、超时、轮次间隔或载荷大小不会改变系列键；修改主机、探测类型、端口、模式、地址族、探测名或执行 agent 会创建新系列，旧系列历史保留到过期。系列离开当前 active 集合（例如目标或探测被移除、改名）后，其告警状态与水位线会在下次启动或配置重载时被清理；之后重新激活时告警从零开始，失败/恢复计数重置。

## presentation

`presentation` 控制图形尺寸、时间档、配色和可选图层。省略整块或任一字段时使用默认值。只支持下面列出的本地键；未知键和上游 SmokePing 的其他 Presentation 键会因严格校验被拒绝（不是被忽略）。可接受字段与上游默认值的完整说明见[图表参考](reference/original/GRAPHS.md)。

```yaml
presentation:
  overview:
    width: 600
    height: 50
    range: 10h
  detail:
    width: 600
    height: 200
    unison_tolerance: 2
    logarithmic: false
    loss_background: false
    uptime_background: false
    # max_rtt: 2.5
    # nodata_color: "aabbcc"
    # loss_colors:
    #   - {threshold: 0, color: "26ff00", label: "0"}
    # uptime_colors:
    #   - {threshold: 3600, color: "ffd3d3", label: "<1h"}
    ranges:
      - {description: "Last 3 Hours", range: "3h"}
      - {description: "Last 30 Hours", range: "30h"}
      - {description: "Last 10 Days", range: "10d"}
      - {description: "Last 360 Days", range: "360d"}
  multihost:
    colors: ["004586", "ff420e", "ffde20", "579d1c", "7e0021", "83caff", "314004", "aecf00", "4b1f6f", "ff950e", "c5000b", "0084d1"]
```

### overview

| 字段 | 默认值 | 约束与说明 |
|---|---|---|
| `width` | `600` | 整数，至少 10；总览小图的期望宽度。实际宽度会按容器收缩。 |
| `height` | `50` | 整数，至少 10；总览小图高度。 |
| `range` | `10h` | 正整数加单位 `s`、`m`、`h`、`d`、`w` 或 `y`；总览的默认时间范围。URL 中的有效 `range` 或 `start`/`end` 会覆盖它。 |

### detail

| 字段 | 默认值 | 约束与说明 |
|---|---|---|
| `width` | `600` | 整数，至少 10；详情图宽度，对比图复用。实际宽度会按容器收缩。 |
| `height` | `200` | 整数，至少 10；详情图高度，对比图复用。 |
| `unison_tolerance` | `2` | 有限数值且大于 1。详情各时间档按最大值分组共用纵轴上限；加载失败或没有数据的时间档不参与分组。对比图不使用。 |
| `logarithmic` | `false` | 布尔值；详情图和对比图的对数纵轴。 |
| `loss_background` | `false` | 布尔值；按丢包分档填充整幅背景。开启时抑制 uptime 背景和 `Link Up` 图例行。 |
| `uptime_background` | `false` | 布尔值；设为 `true` 时才绘制按 uptime 分档的整幅背景及 `Link Up` 行。`loss_background: true` 时仍被抑制。 |
| `max_rtt` | 未设置 | 可选有限数值，单位秒，必须大于 0。封顶详情图和对比图的纵轴上限；超过上限的绘制值按 LIMIT 置空。 |
| `nodata_color` | 未设置 | 可选，6 位小写十六进制颜色（不带 `#`）。丢包值未知的区间填充该颜色。 |
| `loss_colors` | 未设置 | 可选颜色阈值表；未设置时按当前探测的 `samples` 生成上游默认分档。 |
| `uptime_colors` | 内置 8 档 | 可选颜色阈值表；未设置时使用内置表。阈值与 uptime 的秒数比较，不是天数。 |
| `ranges` | `3h` / `30h` / `10d` / `360d` | 详情图时间档表，每行 `{description, range}`；至少一行。 |

`detail.ranges` 是本项目对上游 `Presentation.detail` 两列表（描述 + 时间值）的 YAML 映射；上游 2.9.0 没有这个字面配置键。每行的 `description` 必须是非空、有效 UTF-8 且最多 256 字节的文本，`range` 必须使用 `<正整数><s|m|h|d|w|y>`。详情页默认逐档独立向 `/api/v1/graph` 取数并按数组顺序堆叠；`description` 用作图表标题的一部分。

颜色阈值表每行包含：

| 字段 | 约束 |
|---|---|
| `threshold` | 必填有限数值，不小于 0。 |
| `color` | 必填 6 位小写十六进制颜色，不带 `#`。 |
| `label` | 必填非空有效 UTF-8 文本，最多 256 字节，不能包含控制字符。 |

行按 `threshold` 升序生效。同一阈值重复出现时，后一行覆盖前一行。自定义 `loss_colors` 不自动补充 0 档：第一行从丢包数 0 开始生效，后续行覆盖 `(上一阈值, 当前阈值]`；阈值大于当前 `samples` 的行不绘制也不出现在图例中；超过最后一个阈值的丢包不着色。未配置 `loss_colors` 时，内置默认分档由当前探测 `samples` 计算，超过 `samples` 的丢包归入最后一档；默认分档和颜色变换公式见[图表参考](reference/original/GRAPHS.md#12-丢包分档与中位带)。

未配置 `uptime_colors` 时，内置表的阈值和标签为：`3600 <1h`、`7200 <2h`、`21600 <6h`、`43200 <12h`、`86400 <1d`、`604800 <1w`、`2592000 <1m`、`1e100 >1m`。自定义表同样按阈值升序覆盖区间；超过最后一个阈值的 uptime 不着色。

纵轴和对数规则：

- 线性模式固定从 `0` 到当前图的上限；
- 对数模式在上限大于 `0.01` 时下界为 `0.001`，否则为 `0.0001`；若下界仍不小于上限，则取下限 `上限 / 10`，以保持对数轴有效；
- 详情图的上限按时间档分组、`unison_tolerance`、`×1.2` 和 `max_rtt` 计算；Navigator 和对比图的上限按查询数据近似。精确规则见[图表参考](reference/original/GRAPHS.md#13-时间档纵轴上限与标题)。

### multihost

| 字段 | 默认值 | 约束与说明 |
|---|---|---|
| `colors` | 上游 12 色：`004586 ff420e ffde20 579d1c 7e0021 83caff 314004 aecf00 4b1f6f ff950e c5000b 0084d1` | 6 位小写十六进制颜色列表，至少一项；按系列顺序循环使用。总览小图和对比图共用。 |

页面通过 `data-presentation` 属性接收展示配置，颜色在页面数据中转换为 `#rrggbb`，时间转换为秒。配置变更在下一次页面请求时生效。

## 图表时间范围（Navigator）

详情页和对比页的 Navigator 表单通过 GET 提交 `start` 和 `end`；首页没有表单，但同样接受 URL 参数。三个页面还接受 `range` 选择快捷时间窗。支持的时间写法：

| 写法 | 说明 |
|---|---|
| 非负纯数字 | Unix epoch 秒，必须是安全整数。 |
| `YYYY-MM-DD HH:MM` 或 `YYYY-MM-DD HH:MM:SS` | 按浏览器本地时区解析。 |
| `YYYY-MM-DD` | 按浏览器本地时区当日 `00:00:00` 解析。 |
| `now` | 页面解析时的当前时间。 |

有效的 `start`/`end` 优先于 `range`。只给 `start` 时结束时间取当前时间；只给 `end` 时开始时间取 `end - 1 小时`；`end` 超过当前时间时先截到当前时间，再应用默认规则。开始和结束都必须可解析，且结束时间必须晚于开始时间。

当前 UI 快捷按钮：

- 详情页和总览页：`3h`、`6h`、`24h`、`1w`、`30d`；
- 对比页：`1h`、`3h`、`6h`、`24h`、`1w`、`30d`、`1y`。

`range` 参数本身支持 `1h`、`3h`、`6h`、`24h`、`7d`、`1w`、`30d`、`1y`。详情页点击当前快捷按钮会清除快捷范围和 `start`/`end`，回到 `presentation.detail.ranges` 的堆叠视图。对比页的默认范围是 `24h`。

范围无效或解析失败时：

- 详情页在 Navigator 区域显示错误，不启用 Navigator，并继续按有效的 `range`（若有）或 `presentation.detail.ranges` 显示；
- 对比页显示错误，不使用 Navigator，并回退到 `range`（默认 `24h`）；
- 总览页忽略无效的 `start`/`end`，回退到有效的 `range` 或 `presentation.overview.range`。

页面上的日期、时间输入和横轴标签按浏览器本地时区显示；API 的 `from`/`to` 使用带时区的 RFC 3339 时间。`end` 被截到当前时间只影响页面显示的查询窗口。

## probes

`probes` 是探测定义的映射，键名即目标引用的探测名，必须匹配 `[A-Za-z0-9][A-Za-z0-9._-]{0,63}`。

| 字段 | 默认值 | 约束与说明 |
|---|---|---|
| `type` | 必填 | `ping`、`tcping` 或 `udping`。 |
| `family` | `auto` | `auto`、`ipv4` 或 `ipv6`。`auto` 使用解析结果中 IPv4 和 IPv6 的全部可用地址并按轮次轮换；`ipv4`/`ipv6` 只使用对应地址族。 |
| `samples` | `5` | 1–100，每轮发送的探测样本数。 |
| `spacing` | `1s` | 大于 0 且不超过 1h，同轮样本的起始间隔。 |
| `timeout` | `2s` | 大于 0 且不超过 10m，单个样本的超时。 |
| `interval` | `60s` | 1s–24h，必须为整数秒；轮次按该间隔对齐 UTC 时间线。 |
| `payload_size` | `56` | 16–65000；UDP 探测不得超过 65507。TCP 探测不使用该值。 |
| `port` | 未设置 | `tcping` 和 `udping` 必填，1–65535；`ping` 禁止设置。 |
| `mode` | `echo`（`udping`） | 仅 `udping` 可设置：`echo` 或 `closed`。其他类型禁止设置。 |

采样预算必须满足：

```text
(samples - 1) * spacing + timeout + timeout + min(interval / 10, 2s) <= interval
```

第一个 `timeout` 是最后一个样本的预算，第二个是每轮主机名解析的预算，`min(interval / 10, 2s)` 是调度器确定性抖动的最大延迟；配置校验会拒绝超出 `interval` 的组合。

各类型的实际语义：

- **`ping`**：ICMPv4/ICMPv6 Echo。先尝试无特权 ICMP 数据报 socket，再尝试需要额外权限的 raw ICMP socket。无法创建 socket 属于探测基础设施故障，不记为目标丢包。
- **`tcping`**：对目标端口完成 TCP 三次握手并计时，随后关闭连接。对端拒绝连接（`ECONNREFUSED`）计为丢包，错误码 `refused`。
- **`udping`，`mode: echo`**：发送带随机 nonce 的 UDP 载荷，只接受来源正确且载荷前缀匹配 nonce 的回复。目标必须运行会回显数据的 UDP 服务；不回应数据的 UDP 服务不能用该模式测量延迟。
- **`udping`，`mode: closed`**：发送 UDP 数据报，等待 ICMP Port Unreachable，并将它作为可达结果；端口开放或 ICMP 被过滤时会超时。它测量的是路径/主机响应，不是开放服务延迟，目前只在 Linux 上通过校验。

主机名在每轮进入 RTT 计时前解析，解析结果缓存 60 秒。`auto` 使用 DNS 返回的全部可用地址（IPv4 和 IPv6 都可用），`ipv4`/`ipv6` 只使用对应地址族。每轮在当前可用的全部地址之间轮换，同时记录排序去重的规范地址集合 `resolved_set`。`auto` 的 IPv4-mapped IPv6 地址按 IPv4 处理。DNS 解析失败记为该轮 100% 丢包，错误码 `dns`；解析失败不会回退到已过期的缓存地址。

`check` 或 `serve` 在服务端模式下只检查本机目标的探测平台条件；`agent` 会在接收 assignment 时重新校验，忽略当前平台不支持的探测并记录警告。

## targets

| 字段 | 默认值 | 约束与说明 |
|---|---|---|
| `id` | 必填 | `[A-Za-z0-9][A-Za-z0-9._-]{0,63}`，目标唯一标识，也用于 URL 和系列键。 |
| `host` | 必填 | IPv4、IPv6 字面量或不含空白的 ASCII 主机名。IPv6 字面量不能写方括号，链路本地地址可带 `%zone`；IPv4-mapped IPv6 带 zone 会被拒绝。主机名总长不超过 253，按点分标签校验，标签允许 ASCII 字母、数字、`-`、`_`，不能为空、以 `-` 开头或结尾。 |
| `group` | `Root` | 展示分组路径，例如 `Internet/Web`。会去掉首尾 `/` 和空段；总长不超过 256 字节，每段不超过 64 字节，段内允许 Unicode 字母、数字、`_`、`-`、`.` 和空格。 |
| `title` | 等于 `id` | 展示名称，最多 256 字节，有效 UTF-8，不能包含控制字符。修改标题不改变系列键。 |
| `probes` | 必填 | 非空、不重复的探测名列表；每个名称必须在 `probes` 中定义。 |
| `agent` | 未设置 | 指定执行该目标的已注册 agent ID；未设置时由中心进程执行。修改执行 agent 会创建新系列。 |

目标 ID 和探测引用必须唯一。服务端配置至少需要一个目标；未知探测、重复探测、未知 agent、重复目标 ID 都会使配置无效。

## alerts

告警规则按选择器匹配系列，再对每个新轮次计算全部条件。条件之间是 AND：全部满足才是失败轮次。

以下示例假设已经定义名为 `ops-webhook` 的通知器：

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

| 字段 | 默认值 | 约束与说明 |
|---|---|---|
| `name` | 必填 | 规则唯一名称，匹配目标 ID 的字符规则。 |
| `on.groups`、`on.targets`、`on.probes` | 空 | 可选选择器列表；列表内部为 OR，非空列表之间为 AND；空列表表示不限制。模式使用 Go `path.Match`，`*` 不跨 `/`，所以 `Internet/*` 只匹配一层分组。模式语法错误会使配置失败。 |
| `conditions` | 必填 | 1–16 条；全部满足才判定失败。 |
| `for` | `1` | 1–1000；连续失败轮次数达到该值后进入 `firing`。 |
| `clear_for` | `1` | 1–1000；`firing` 状态下连续正常轮次数达到该值后恢复为 `ok`。 |
| `repeat` | `0` | 0–720h；告警持续期间按该间隔重发 `firing`，0 表示不重发。 |
| `notify` | 必填 | 非空、不重复的通知器名称列表；每个名称必须在 `notifiers` 中定义。 |

条件支持以下字段和操作符：

| 条件字段 | 含义 |
|---|---|
| `loss_pct` | 该轮丢包百分比。 |
| `rtt_median_ms` | 该轮成功样本的中位 RTT，单位毫秒。 |
| `rtt_avg_ms` | 该轮成功样本的平均 RTT，单位毫秒。 |
| `rtt_max_ms` | 该轮成功样本的最大 RTT，单位毫秒。 |
| `rtt_stddev_ms` | 该轮成功样本的总体标准差，单位毫秒。 |

操作符为 `gt`、`gte`、`lt`、`lte`、`eq`、`ne`，阈值必须是有限数值。

判定规则：

- 一轮中缺少规则引用的指标时（例如 100% 丢包没有 RTT），规则保持原状态，不把缺失值当作恢复，也不推进该规则的失败/恢复计数；
- 每个规则/系列按 `scheduled_at` 维护水位线。到达时 `scheduled_at` 不晚于该水位线的迟到或乱序旧轮次会被完全跳过：不评估、不推进水位线，也不会触发或恢复告警（不只是“不回退状态”）。跳过次数计入 `smokeping_alert_rounds_skipped_out_of_order_total`；
- 失败轮次使失败计数递增并清零恢复计数；进入 `firing` 后，达到 `clear_for` 个连续正常轮次会生成 `resolved` 事件并恢复；
- `repeat` 只在规则仍为 `firing` 且距上次通知达到间隔时生成新的 `firing` 事件；
- 状态转换、最近指标、发送时间和待发通知在同一数据库事务中保存。

告警准入新鲜度使用 `server.freshness`（与 UI 展示 stale 的展示新鲜度共用同一窗口）：服务端只在原始轮次入队时仍处于新鲜窗口内时把它加入告警评估队列。迟到数据仍保存并可用于查询和绘图，但不会改变告警状态。入队后的失败重试和启动补偿不受之后变旧影响。告警状态与最近通知可在 `/api/v1/alerts`、`/api/v1/notifications` 和页面中查看。

规则变更与积压：

- 新增或改名规则会评估队列中尚未评估（pending）的轮次，不会回放已经评估过的轮次；
- 规则的状态与水位线以 `(rule, series)` 为键；删除规则或改名后，旧规则名下的状态与水位线会在配置重载时清理，新规则名从零开始；
- `alert_pending` 是系列级队列。超过 `storage.raw` 保留期仍未被评估的队列行会由后台维护作为孤儿清理（不再评估、不告警），见 [storage](#storage)。

## notifiers

`notifiers` 的键名是通知器名称，必须匹配目标 ID 的字符规则。每个通知器都有 `timeout`，默认 `10s`，范围 1s–2m；单次 Webhook / SMTP 投递受该超时限制。

### webhook

| 字段 | 说明 |
|---|---|
| `type: webhook` | 必填。 |
| `url` | 必填，`http` 或 `https` URL，最多 2048 字符；必须包含主机；不接受 URL 内嵌凭据、片段或空白。非回环主机的明文 HTTP 必须显式设置 `allow_insecure: true`。 |
| `secret` | 可选密钥；设置后用请求体计算 HMAC-SHA256，并发送 `X-SmokePing-Signature: sha256=<hex>`。 |
| `headers` | 可选映射，最多 32 项；名称不超过 128 字节，不能为空或包含冒号、换行、控制字符；值不能包含换行。值支持 `${NAME}` 展开。 |
| `allow_insecure` | 默认 `false`；允许非回环明文 HTTP，并关闭该 Webhook 的 TLS 证书校验。只在明确受控的环境启用。 |

Webhook 只接受 2xx 响应，不跟随重定向。请求使用 `POST`，body 是告警事件 JSON，包含 `event`、`rule`、`series_key`、目标/探测信息、当前指标、`scheduled_at`、`observed_at`、`sent`/`received`/`loss_pct`、可选详情链接和 `text`。其中 `probe` 字段是探测名（probe name），JSON 字段名固定为 `probe`。系统在自定义头之后设置 `Content-Type: application/json`、`User-Agent: smokeping-go`、`Idempotency-Key` 和 `X-SmokePing-Signature`，因此自定义头不能覆盖这些系统头。

### smtp

| 字段 | 说明 |
|---|---|
| `type: smtp` | 必填。 |
| `host` | 必填，SMTP 主机，可写 `host` 或 `host:port`；写成字面量 IPv6 时必须使用 `[IPv6]:port`。省略端口时，`starttls`/`none` 使用 25，`tls` 使用 465。 |
| `from` | 必填，发件人地址，不包含 CR/LF 或控制字符。 |
| `to` | 必填，非空收件人列表；每个收件人不能为空或包含换行。 |
| `username`、`password` | 可选；`username` 非空时使用 SMTP PLAIN 认证。 |
| `tls` | `starttls`（默认）、`tls`（隐式 TLS）或 `none`。使用 `starttls` 时服务器必须声明支持 STARTTLS。 |

Go 标准库只允许在 TLS 连接或 `localhost` 上使用 PLAIN 认证，因此远程 SMTP 服务器应配置 `tls: starttls` 或 `tls: tls`。SMTP 始终校验服务器证书，`allow_insecure` 只作用于 Webhook。邮件是 UTF-8 `text/plain`、base64 正文，主题格式为 `[SmokePing] FIRING/RESOLVED: <rule>`，有目标标题时追加 ` - <title>`；存在 `Idempotency-Key` 时生成稳定的 `Message-ID`。SMTP 至少接受一个收件人时才会发送 DATA；被拒绝的收件人会被跳过并记录警告。

### outbox 与投递语义

告警事件（`firing` / `resolved`）与待发通知在告警状态事务内共同写入 SQLite `outbox`。Webhook 和 SMTP 共用投递器：

- 每个 outbox 行按 `notifier` 查找当前配置；通知器被删除时该行会永久失败；
- 首次失败后继续重试，累计最多 5 次投递；重试间隔从 5 秒开始指数增长；
- 达到上限后状态为 `failed`，保留最近错误；
- 投递语义为 at-least-once：外部发送成功与 outbox 状态提交之间发生崩溃或重启时可能重复发送，接收端应使用 `Idempotency-Key`、邮件 `Message-ID` 或业务幂等键去重；
- `Idempotency-Key` 使用规则、系列、事件、时间和通知器生成；`repeat` 事件包含生成时间。

最近 50 条投递记录和错误可在首页“最近通知投递”、`GET /api/v1/notifications` 查看。

## agents 与 agent

### 中心节点注册

在服务端配置中注册 agent：

```yaml
agents:
  edge-1:
    token: "${SMOKEPING_AGENT_TOKEN}"
    host: host-a
  edge-2:
    public_key: "BASE64_ED25519_PUBLIC_KEY"
    host: host-b
```

`agents` 的键是 agent ID，必须匹配 `[A-Za-z0-9][A-Za-z0-9._-]{0,63}`。每个 agent 至少配置 `token`、`public_key` 或 `enrollment: true` 之一；`token` 不能与 `public_key` 或 `enrollment: true` 同时配置：

| 字段 | 说明 |
|---|---|
| `token` | 旧版静态 bearer token，24–4096 字节，支持 `${NAME}` 和 `@file:`；服务端运行时只保存 SHA-256 摘要。仅用于未配置 `public_key` 且未启用 `enrollment` 的 agent。 |
| `public_key` | base64 编码的 Ed25519 公钥（32 字节）。配置后该 agent 只能用 v2 请求签名认证，bearer 请求一律 401 拒绝。用 `smokeping agent keygen` 生成密钥对并打印公钥。 |
| `host` | 主机分组标识，规则同 agent ID；用于按主机批量吊销（`agent_auth.revoked_hosts`）和日志归属。 |
| `enrollment` | `false`。为 `true` 时允许该 agent 用一次性 join token（也称 enrollment token）登记并绑定自己的公钥，无需预先填写 `public_key`。登记后的公钥保存在 SQLite 的 `agent_credentials` 表中。 |

一次性登记流程：

1. 中心配置为 agent 打开 `enrollment: true` 并重载配置。
2. 运行 `smokeping agent join-token --config SERVER_CONFIG --agent ID [--ttl 10m]`，把输出的 token 交给 agent 配置的 `agent.enrollment_token`。
3. agent 首次启动时调用 `POST /api/v1/agent/enroll`（`Authorization: Bearer <join token>`，请求体包含 `agent_id`、`public_key`、可选的 `host`/`attestation`），成功后拿到短时 session 凭据；token 立即作废，过期或重复使用返回 401。已有有效凭据的 agent 再次登记返回 409，不会覆盖现有公钥或会话；`host` 优先取中心配置的 `agents.<id>.host`，仅在其为空时才采用请求中的值。
4. session 到期前 agent 调用 `POST /api/v1/agent/renew`（v2 请求签名，不要求仍持有有效 session）换发新 session；登记后的 agent 在 `/sync` 上必须携带有效的 `X-Agent-Session`。
5. 吊销：`smokeping agent revoke --config SERVER_CONFIG --agent ID` 或 `--host HOST`；被吊销的 agent 无法续签或重新登记。该命令只作用于通过登记流程绑定的凭据；静态 `public_key` 的 agent 需通过移除配置、`agent_auth.revoked_hosts` 或更换公钥吊销。静态密钥的轮换方式是更新中心 `public_key` 后 `SIGHUP`，并同步替换 agent 的 `key_file`。

`agent_auth` 块控制服务端签名校验与吊销：

```yaml
agent_auth:
  clock_skew: 5m
  max_nonce_per_agent: 1024
  revoked_hosts: [host-a]
  session_ttl: 1h
  enrollment_ttl: 10m
```

| 字段 | 默认值 | 约束与说明 |
|---|---|---|
| `clock_skew` | `5m` | 10s–15m。请求时间戳与中心时钟允许的最大偏差；nonce 缓存窗口为它的两倍。 |
| `max_nonce_per_agent` | `1024` | 16–65536。单个 agent 在窗口内可缓存的 nonce 数量。 |
| `revoked_hosts` | 空 | 列出的 host 上全部 agent 的 v2 请求被拒绝。 |
| `signing_key_file` | `<server.data_dir>/agent-auth.key` | 中心 Ed25519 签名密钥，用于签发 session 凭据和签名 assignment 响应。不存在时自动生成（0600）。修改需要重启。当前不支持双密钥重叠轮换：更换该密钥后，已登记 agent 需要重新获取 session，固定了旧公钥的 agent 需更新 `server_public_key` 或删除 `<state_dir>/server.key` 后重新登记。 |
| `session_ttl` | `1h` | 1m–168h。登记/续签签发的 session 有效期。 |
| `enrollment_ttl` | `10m` | 1m–24h。`agent join-token` 默认的 join token 有效期。 |
| `attestation.mode` | `none` | `none`、`k8s`、`cloud` 或 `tpm`。启用后登记与续签都必须携带可验证的平台证明。 |
| `attestation.k8s_issuer`、`k8s_audience`、`k8s_namespace` | 未设置 | `mode: k8s` 必填；`sub` 必须等于 `system:serviceaccount:<namespace>:<agent_id>`。 |
| `attestation.k8s_jwks_url` 或 `k8s_jwks_file` | 未设置 | 二选一。JWKS 来源，支持 RSA（RS256）、EC P-256（ES256）和 Ed25519（EdDSA）密钥。 |
| `attestation.cloud_issuer`、`cloud_audience`、`cloud_subject` | 未设置 | `mode: cloud` 必填。`cloud_subject` 必须包含 `{agent_id}` 占位符，校验 `sub` 与渲染结果完全相等。 |
| `attestation.cloud_jwks_url` 或 `cloud_jwks_file` | 未设置 | 二选一。OIDC 工作负载身份令牌的 JWKS 来源，算法支持同 `k8s`。 |
| `attestation.tpm_ak_public_key_file` | 未设置 | `mode: tpm` 必填，绝对路径。TPM 证明密钥（AK）的 PEM 或 base64 DER 公钥，RSA 或 ECDSA。 |
| `attestation.tpm_expected_pcr_digests` | 未设置 | `mode: tpm` 必填，至少一项。每项为 64 位十六进制 SHA-256 PCR 摘要，必须与 quote 中的 PCR 摘要列表逐项一致。 |

目标通过 `agent: edge-1` 分配给该节点；v1 同步接口使用 `Authorization: Bearer <token>`，v2 使用下一节的请求签名头。`agents` 与 `agent_auth` 都支持通过 `SIGHUP` 热重载。

### agent 客户端

agent 使用独立配置，只需包含 `agent` 块：

```yaml
agent:
  id: edge-1
  server_url: "https://monitor.example.com"
  key_file: "/var/lib/smokeping-agent/agent.key"
  state_dir: "/var/lib/smokeping-agent"
  poll_interval: 30s
  max_offline: 24h
```

| 字段 | 默认值 | 约束与说明 |
|---|---|---|
| `id` | 必填 | 必须与中心注册的 agent ID 一致，字符规则同目标 ID。 |
| `server_url` | 必填 | 中心地址；支持 `${NAME}`，最多 2048 字符，必须为 `http` 或 `https` 且可包含路径，末尾 `/` 会被去掉。非回环明文 HTTP 必须设置 `allow_insecure: true`。 |
| `token` | 可选 | 24–4096 字节，不能包含空白或控制字符；支持 `${NAME}` 和 `@file:`。仅在中心仍使用 v1 bearer 认证时需要。 |
| `key_file` | 未配置 `token` 时默认为 `<state_dir>/agent.key` | Ed25519 私钥文件，必须是绝对路径；不存在时首次启动自动生成（目录 0700、文件 0600），读取时拒绝组/其他用户可读的文件。配置后使用 v2 请求签名。 |
| `state_dir` | 必填 | 本地 spool 目录，启动时创建 `agent-spool.db`；目录会按 0700 创建。 |
| `poll_interval` | `30s` | 1s–10m，两次同步轮询之间的等待时间。 |
| `max_offline` | `24h` | 1m–720h。连续无法同步达到该时长后暂停本地探测，直到下一次同步成功。 |
| `allow_insecure` | `false` | 允许非回环明文 HTTP，并关闭中心 TLS 证书校验。 |
| `enrollment_token` | 未设置 | 24–4096 字节，支持 `${NAME}` 和 `@file:`。首次登记和 session 恢复时使用；成功后服务端立即作废该 token。不能与 `token` 或显式 `key_file` 同时配置。 |
| `server_public_key` | 未设置 | 中心签名公钥（base64 Ed25519）。配置后校验 assignment 响应签名；未配置时首次登记会固定响应返回的公钥并保存到 `<state_dir>/server.key`。静态 `public_key` 且未登记过的 agent 必须显式配置该项，否则只接受未签名 assignment 并给出一次警告。 |
| `attestation_file` | 未设置 | 绝对路径，登记与续签时作为 `X-Agent-Attestation` 发送。`k8s`/`cloud` 模式存放 JWT（如 projected ServiceAccount token）；`tpm` 模式存放 `{"quote":"<base64 TPM2B_ATTEST>","signature":"<base64 TPMT_SIGNATURE>"}`，由 `smokeping agent tpm-attestation` 生成。 |
| `client_cert`、`client_key` | 未设置 | 必须同时设置的绝对路径 PEM 文件，用于与 `server.tls_client_ca` 配合的可选 mTLS。 |

agent 把短时 session 保存在 `<state_dir>/agent.session`（0600），到期前 1/3 TTL（最多提前 5 分钟）自动调用 `/api/v1/agent/renew`；同步返回 401 时先尝试续签，失败后再用 `enrollment_token` 重新登记。

agent 只发起出站连接，不需要开放入站端口。同步响应只包含分配给该 agent 的 assignment；agent 会再次检查 ID、系列键、重复项和当前平台支持的探测。本地 spool 最多保留最新 10000 条已完成轮次（正在上传的批次受到保护，不会被截断）；只有服务端返回有效协议响应后才删除对应行。损坏的 spool 行会被丢弃并记录日志。

### 同步协议

接口：`POST /api/v1/agent/sync`，`Content-Type: application/json`；请求体最大 2 MiB，单次最多 500 条结果。请求和结果对象都使用严格 JSON 解码，未知字段会导致请求被拒绝。

认证有两种协议，由 `X-Agent-Protocol` 选择：

- 省略或 `1`：`Authorization: Bearer <token>`，服务端按注册 token 的 SHA-256 摘要做常数时间比较。配置了 `public_key` 或 `enrollment: true` 的 agent 会拒绝该路径（401），即使其配置中残留 token 摘要。
- `2`：请求签名认证。请求头 `X-Agent-Id`、`X-Agent-Timestamp`（Unix 秒）、`X-Agent-Nonce`（base64url 随机串）、`X-Agent-Signature`（base64 Ed25519 签名）。签名原文为七行：`smokeping-agent-v2`、`POST`、`/api/v1/agent/sync`、agent ID、时间戳、nonce、消息体 SHA-256（十六进制）。服务端依次校验协议头、agent 是否配置了静态 `public_key` 或已登记凭据、host 是否被吊销、时间窗、签名、nonce 未被使用；签名通过后才写入 nonce 缓存。nonce 缓存在进程内跨配置重载保留，进程重启后清空。认证失败返回 `401`，响应头 `X-Agent-Time` 给出服务端当前 Unix 秒，便于诊断时钟偏差。请求体里的 `agent_id` 必须与 `X-Agent-Id` 一致。

v2 请求还可以携带：

- `X-Agent-Session`：登记得到的短时 session 凭据。通过 `enrollment` 绑定公钥的 agent 必须携带且与会话 ID、公钥指纹、过期时间一致；静态 `public_key` 的 agent 不要求 session。
- `X-Agent-Attestation`：启用平台证明时登记与续签必需的证明：`k8s`/`cloud` 模式的 JWT，或 `tpm` 模式的 quote 信封。

平台证明格式：

- `k8s`：Kubernetes projected ServiceAccount JWT。校验 JWKS 签名、`iss`、`aud`、`exp`/`nbf`，且 `sub` 等于 `system:serviceaccount:<namespace>:<agent_id>`。
- `cloud`：任意 OIDC 工作负载身份令牌（云厂商 workload identity、CI OIDC 等）。校验 JWKS 签名、`iss`、`aud`、`exp`/`nbf`，且 `sub` 等于把 `cloud_subject` 中的 `{agent_id}` 替换为 agent ID 后的字符串。
- `tpm`：TPM2 quote。验证 AK 对 TPMS_ATTEST 的签名、quote 类型、PCR bank 为 SHA-256、PCR 摘要列表与 `tpm_expected_pcr_digests` 一致，并且 `extraData` 等于 `SHA-256("smokeping-agent-attest-v1:<agent_id>:<公钥指纹>")`，从而把 quote 绑定到该 agent 及其签名公钥。操作步骤：

```bash
# 1. 打印需要传给 tpm2_quote 的 qualifying data（hex）
smokeping agent tpm-challenge --config /etc/smokeping/agent.yaml

# 2. 在 agent 主机上生成 quote 与签名（示例，PCR 索引按需调整）
tpm2_quote -c ak.ctx -l sha256:0,7 -q <qualifying_data_hex> -m quote.bin -s sig.bin

# 3. 校验绑定并生成 agent.attestation_file
smokeping agent tpm-attestation --config /etc/smokeping/agent.yaml \
  --quote quote.bin --signature sig.bin --out /var/lib/smokeping-agent/attestation.json
```

`tpm-attestation` 只检查 quote 的原始字段与证明身份的绑定，不校验 TPM 签名或 PCR 预期值；这两项由中心在登记/续签时按中心配置校验。

登记与续签接口：

- `POST /api/v1/agent/enroll`：`Authorization: Bearer <join token>` + JSON `{agent_id, public_key, host?, attestation?}`，返回 `{protocol, agent_id, session, expires_at, session_ttl_seconds, server_public_key}`。
- `POST /api/v1/agent/renew`：v2 请求签名（`POST /api/v1/agent/renew`），请求体 `{}`，返回同样的凭据结构；续签不要求旧 session 仍有效，但要求公钥签名有效且凭据未被吊销。

同步响应新增可选字段 `assignments_signature`：中心签名密钥对 `agent_id`、`config_version` 与 `assignments` 的规范化 JSON 签名（前缀 `smokeping-center-assignments-v1`）。agent 绑定中心公钥后会拒绝签名缺失或校验失败的响应。

配置 `public_key` 的 agent 只接受 v2；未配置公钥的 agent 继续使用 v1。升级顺序为先中心、后 agent：中心同时支持两种协议。

请求包含 `protocol`、`agent_id`、可选的 `version`，以及可选的 `results`。每个结果包含 `series_key`、`scheduled_at`、`sent`、`received`、RTT 统计字段、`error`、`duration_ms`、`resolved_addr`，以及可选字段：

- `resolved_set`：该轮所有可用解析地址的排序去重集合；缺失时服务端回退到单个 `resolved_addr` 的变化判断 uptime；
- `pings_us`：该轮成功样本的 RTT（微秒、升序）；非空时必须恰好等于 `received` 个，长度不超过 `sent` 和 100，且单调不减。

响应包含协议版本、`config_version`、分配给该 agent 的 `assignments`、`accepted`/`duplicates`/`rejected` 计数与拒绝列表，以及服务端时间戳。服务端按 `(series_key, scheduled_at)` 去重，比较字段为规范化后的 `sent`、`received`、`rtt_*`、`error`、`duration_ms`、`resolved_addr` 与 `pings_us`；`resolved_set` 与服务器写入的 `received_at` 不参与比较。同键且内容一致的重传计入 `duplicates`；同键但内容不一致计入 `rejected`，原因为 `conflict`，并保留先写入的旧值。服务端还拒绝未知系列、过旧、未来超过 5 分钟或字段无效的轮次：`scheduled_at` 早于 `storage.raw` 保留起点的轮次以 `too_old` 拒绝，不会写入、不会回填或重算 rollup，也不会补建告警队列项。拒绝项仍会随响应返回，agent 不会无限重传，且收到有效同步响应后仍会删除该批 spool（重传同一 payload 无济于事）。同步请求受并发槽位、IP 限流和 agent ID 限流约束；繁忙时可能返回 `503` 和 `Retry-After`。

**升级顺序：先升级中心服务端，再升级 agent。** `pings_us` 和 `resolved_set` 是协议版本 1 内新增的可选字段；旧服务端使用严格解码，会拒绝包含这些字段的请求。旧 agent 仍可连接新服务端，但缺少 `resolved_set` 时多地址轮转可能被误判为地址变化。agent 认为同步响应有效后，会使用其中的 `server_received_at` 和 `server_sent_at` 做 NTP 风格时钟校准；响应缺少新时间戳时回退到旧版 `server_time` 算法。

### 反向代理与转发头

同机回环反向代理部署时，代理应覆盖或追加 `X-Forwarded-For`，使最右项为真实客户端地址；终止 TLS 的代理还应设置 `X-Forwarded-Proto: https`。服务端只信任来自回环代理的转发头，合并同名 header 后取最右值，不信任 `X-Real-IP`。这些值用于限流、认证失败退避和 HSTS 判断。代理没有提供可用的 `X-Forwarded-For` 时，agent 同步路径会记录一次警告，并让回环请求共享限流/退避桶。

## 重载

`serve` 收到 `SIGHUP` 时会重新读取并校验配置，成功后一次性切换运行时快照。以下内容可热重载：

- `probes`、`targets`；
- `alerts`、`notifiers`；
- `agents`（包括 token、public_key、host）与 `agent_auth`；
- `server.freshness`、`server.base_url`、`server.allow_insecure_agents`；
- `presentation`（下一次页面请求使用新快照）。

以下变更需要重启进程；重载请求会被拒绝，旧配置继续生效：

- `server.listen`；
- `server.data_dir`；
- `server.workers`；
- `server.tls_cert` / `server.tls_key`；
- `server.tls_client_ca`；
- `agent_auth.signing_key_file`；
- `storage` 保留策略。

新配置无效、引用无效或平台校验失败时，当前运行配置不会被替换。删除目标会停止后续调度，但历史数据保留到保留期结束；删除告警规则或移除系列后，对应的告警状态和水位线会被清理（清理失败会在后台重试）。`agent` 客户端没有 SIGHUP 热重载，修改其配置后需要重启 agent 进程。
