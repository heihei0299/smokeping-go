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

`@file:` 读取的必须是普通文件，大小不超过 64 KiB，内容去除首尾空白后不能为空。相对路径按进程当前工作目录解析。配置错误和日志不会输出解析后的密钥值。token 字段统一要求 24–4096 字节，不能包含空白或控制字符。

容器不会自动继承宿主机的环境变量或文件；通过 Compose / `docker run` 提供的环境变量和挂载文件必须在容器内可见。部署示例见 [部署文档](deploy.md#密钥与敏感配置env--file)。

## server

| 字段 | 默认值 | 约束与说明 |
|---|---|---|
| `listen` | `127.0.0.1:8080` | HTTP/HTTPS 监听地址。界面只读且没有内置登录，默认仅监听回环地址。 |
| `data_dir` | `./data` | SQLite 数据库目录，文件名为 `smokeping.db`。相对路径按进程工作目录解析。 |
| `workers` | `64` | 本地探测轮次的最大并发数，1–4096。修改需要重启。 |
| `freshness` | `10m` | 30s–24h。超过该窗口未见到新轮次的系列会标为过期，新到达的过期轮次也不会进入告警队列。 |
| `tls_cert`、`tls_key` | 未设置 | 必须同时设置。设置后服务直接使用 TLS（最低 TLS 1.2）。修改需要重启。 |
| `base_url` | 未设置 | 告警通知中详情链接的前缀，末尾 `/` 会被去掉。链接格式为 `<base_url>/target/<target-id>?probe=<probe-name>`。 |
| `allow_insecure_agents` | `false` | 是否允许非回环连接以明文 HTTP 调用 agent 同步接口。通常应保持关闭，由 HTTPS 或带 TLS 的同机反向代理保护。 |

## storage

| 字段 | 默认值 | 约束 |
|---|---|---|
| `raw` | `48h` | 至少 `1h`，原始轮次的保留时间。 |
| `rollup_5m` | `720h`（30 天） | 不得短于 `storage.raw`，5 分钟聚合的保留时间。 |
| `rollup_1h` | `17520h`（730 天） | 不得短于 `storage.rollup_5m`，且不超过 20 年，1 小时聚合的保留时间。 |

修改保留策略需要重启。后台维护任务每 5 分钟分批删除过期数据。用于 uptime 的地址变更记录随 `rollup_1h` 保留点清理，并为每个系列保留切点之前的最新一条记录作为锚点。

系列键由目标 ID、探测名、执行 agent ID、主机、探测类型、地址族、端口和 UDP 模式共同决定。修改标题、分组、样本数、样本间隔、超时、轮次间隔或载荷大小不会改变系列键；修改主机、探测类型、端口、模式、地址族、探测名或执行节点会创建新系列，旧系列历史保留到过期。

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

- **`ping`**：ICMPv4/ICMPv6 Echo。先尝试无特权 ICMP 数据报 socket，再尝试需要额外权限的 raw ICMP socket。无法创建 socket 属于采集器基础设施故障，不记为目标丢包。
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
| `agent` | 未设置 | 指定执行该目标的已注册 agent ID；未设置时由中心进程执行。修改执行节点会创建新系列。 |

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
- 每个规则/系列按 `scheduled_at` 维护水位线，迟到或乱序的旧轮次不会把状态回退；
- 失败轮次使失败计数递增并清零恢复计数；进入 `firing` 后，达到 `clear_for` 个连续正常轮次会生成 `resolved` 事件并恢复；
- `repeat` 只在规则仍为 `firing` 且距上次通知达到间隔时生成新的 `firing` 事件；
- 状态转换、最近指标、发送时间和待发通知在同一数据库事务中保存。

告警队列的准入使用 `server.freshness`：服务端只在原始轮次入队时仍处于新鲜窗口内时把它加入告警评估队列。迟到数据仍保存并可用于查询和绘图，但不会改变告警状态。入队后的失败重试和启动补偿不受之后变旧影响。告警状态与最近通知可在 `/api/v1/alerts`、`/api/v1/notifications` 和页面中查看。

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

Webhook 只接受 2xx 响应，不跟随重定向。请求使用 `POST`，body 是告警事件 JSON，包含 `event`、`rule`、`series_key`、目标/探测信息、当前指标、`scheduled_at`、`observed_at`、`sent`/`received`/`loss_pct`、可选详情链接和 `text`。系统在自定义头之后设置 `Content-Type: application/json`、`User-Agent: smokeping-go`、`Idempotency-Key` 和 `X-SmokePing-Signature`，因此自定义头不能覆盖这些系统头。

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
```

`agents` 的键是 agent ID，必须匹配 `[A-Za-z0-9][A-Za-z0-9._-]{0,63}`；`token` 为 24–4096 字节，不能包含空白或控制字符。token 字段支持 `${NAME}` 和 `@file:`。服务端运行时只保存 token 的 SHA-256 摘要，并支持通过 `SIGHUP` 热重载 token。目标通过 `agent: edge-1` 分配给该节点；同步接口使用 `Authorization: Bearer <token>`。

### agent 客户端

agent 使用独立配置，只需包含 `agent` 块：

```yaml
agent:
  id: edge-1
  server_url: "https://monitor.example.com"
  token: "${SMOKEPING_AGENT_TOKEN}"
  state_dir: "/var/lib/smokeping-agent"
  poll_interval: 30s
  max_offline: 24h
```

| 字段 | 默认值 | 约束与说明 |
|---|---|---|
| `id` | 必填 | 必须与中心注册的 agent ID 一致，字符规则同目标 ID。 |
| `server_url` | 必填 | 中心地址；支持 `${NAME}`，最多 2048 字符，必须为 `http` 或 `https` 且可包含路径，末尾 `/` 会被去掉。非回环明文 HTTP 必须设置 `allow_insecure: true`。 |
| `token` | 必填 | 24–4096 字节，不能包含空白或控制字符；支持 `${NAME}` 和 `@file:`。 |
| `state_dir` | 必填 | 本地 spool 目录，启动时创建 `agent-spool.db`；目录会按 0700 创建。 |
| `poll_interval` | `30s` | 1s–10m，两次同步轮询之间的等待时间。 |
| `max_offline` | `24h` | 1m–720h。连续无法同步达到该时长后暂停本地探测，直到下一次同步成功。 |
| `allow_insecure` | `false` | 允许非回环明文 HTTP，并关闭中心 TLS 证书校验。 |

agent 只发起出站连接，不需要开放入站端口。同步响应只包含分配给该 agent 的 assignment；agent 会再次检查 ID、系列键、重复项和当前平台支持的探测。本地 spool 最多保留最新 10000 条已完成轮次（正在上传的批次受到保护，不会被截断）；只有服务端返回有效协议响应后才删除对应行。损坏的 spool 行会被丢弃并记录日志。

### 同步协议

接口：`POST /api/v1/agent/sync`。请求头需要 `Authorization: Bearer <token>` 和 `Content-Type: application/json`；请求体最大 2 MiB，单次最多 500 条结果。请求和结果对象都使用严格 JSON 解码，未知字段会导致请求被拒绝。

请求包含 `protocol`、`agent_id`、可选的 `version`，以及可选的 `results`。每个结果包含 `series_key`、`scheduled_at`、`sent`、`received`、RTT 统计字段、`error`、`duration_ms`、`resolved_addr`，以及可选字段：

- `resolved_set`：该轮所有可用解析地址的排序去重集合；缺失时服务端回退到单个 `resolved_addr` 的变化判断 uptime；
- `pings_us`：该轮成功样本的 RTT（微秒、升序）；非空时必须恰好等于 `received` 个，长度不超过 `sent` 和 100，且单调不减。

响应包含协议版本、`config_version`、分配给该 agent 的 `assignments`、`accepted`/`duplicates`/`rejected` 计数与拒绝列表，以及服务端时间戳。服务端按 `(series_key, scheduled_at)` 去重，并拒绝未知系列、过旧、未来超过 5 分钟或字段无效的轮次；拒绝项仍会随响应返回，agent 不会无限重传。同步请求受并发槽位、IP 限流和 agent ID 限流约束；繁忙时可能返回 `503` 和 `Retry-After`。

**升级顺序：先升级中心服务端，再升级 agent。** `pings_us` 和 `resolved_set` 是协议版本 1 内新增的可选字段；旧服务端使用严格解码，会拒绝包含这些字段的请求。旧 agent 仍可连接新服务端，但缺少 `resolved_set` 时多地址轮转可能被误判为地址变化。agent 认为同步响应有效后，会使用其中的 `server_received_at` 和 `server_sent_at` 做 NTP 风格时钟校准；响应缺少新时间戳时回退到旧版 `server_time` 算法。

### 反向代理与转发头

同机回环反向代理部署时，代理应覆盖或追加 `X-Forwarded-For`，使最右项为真实客户端地址；终止 TLS 的代理还应设置 `X-Forwarded-Proto: https`。服务端只信任来自回环代理的转发头，合并同名 header 后取最右值，不信任 `X-Real-IP`。这些值用于限流、认证失败退避和 HSTS 判断。代理没有提供可用的 `X-Forwarded-For` 时，agent 同步路径会记录一次警告，并让回环请求共享限流/退避桶。

## 重载

`serve` 收到 `SIGHUP` 时会重新读取并校验配置，成功后一次性切换运行时快照。以下内容可热重载：

- `probes`、`targets`；
- `alerts`、`notifiers`；
- `agents`（包括 token）；
- `server.freshness`、`server.base_url`、`server.allow_insecure_agents`；
- `presentation`（下一次页面请求使用新快照）。

以下变更需要重启进程；重载请求会被拒绝，旧配置继续生效：

- `server.listen`；
- `server.data_dir`；
- `server.workers`；
- `server.tls_cert` / `server.tls_key`；
- `storage` 保留策略。

新配置无效、引用无效或平台校验失败时，当前运行配置不会被替换。删除目标会停止后续调度，但历史数据保留到保留期结束；删除告警规则或移除系列后，对应的告警状态和水位线会被清理（清理失败会在后台重试）。`agent` 客户端没有 SIGHUP 热重载，修改其配置后需要重启 agent 进程。
