# SmokePing Go

用 Go 重写的 SmokePing：原生 ICMP `ping`、TCP `tcping` 和 UDP `udping`，带嵌入式只读 Web 界面、SQLite 时序存储与降采样、持久告警/通知队列，以及主动外联的分布式探测 agent。

不是 Perl 版 SmokePing 的逐行移植，也不读取 Perl 配置或 `.rrd` 文件。配置采用严格校验的 YAML，数据保存在嵌入式 SQLite 中，单个二进制即可运行，核心依赖不启用 CGO。

## 特性

- **原生探测**：`ping`（ICMPv4/ICMPv6）、`tcping`（完成 TCP 握手）、`udping`（UDP Echo 或 Linux 上的 closed-port ICMP 响应）；不调用外部 `ping`/`tcping` 程序。
- **调度**：UTC 对齐、确定性抖动、全局并发上限、同系列不重叠、超时/取消传播；采集器自身故障不会写成目标丢包。
- **存储**：SQLite WAL；原始轮次、5 分钟和 1 小时聚合；可配置保留期；按需查询并返回显式空桶。
- **界面**：服务端嵌入模板、CSS 和 JS，无需 Node 构建、无需 CDN。使用原版项目图标；提供原版同口径的详情图（中位线、样本范围、±标准差带、丢包色块）、首页总览小图和 `/compare` 多主机对比图，支持框选缩放、时间范围切换、数据表和移动端布局。
- **告警**：基于丢包和 RTT 的持久滞回状态机；Webhook（含 HMAC）和 SMTP；SQLite outbox 重试、去重以及页面/API 投递状态。
- **分布式**：远程 agent 主动通过 HTTPS 轮询分配并上传结果，带独立 token、服务端时间校准和本地持久 spool；中心无需能主动连接内网节点。
- **运行**：`check`/`once` 诊断、`SIGHUP` 原子重载、优雅停机、健康检查、Prometheus 文本指标。

## 快速开始

要求 Go 1.27.5（见 `go.mod`）。

```bash
go build -o bin/smokeping ./cmd/smokeping
./bin/smokeping check --config examples/config.yaml
./bin/smokeping once --config examples/config.yaml --target loopback --probe icmp
./bin/smokeping serve --config examples/config.yaml
```

打开 `http://127.0.0.1:8080/`。示例配置默认只绑定回环地址，数据写入进程工作目录下的 `./data`。

没有本机 Go 环境时可以直接用 Docker（Docker 24+，含 `docker compose` 插件）：

```bash
./deploy/docker-up.sh   # 构建镜像并启动，宿主仅监听 127.0.0.1:8080
```

等价于 `make up`；也可按 [docs/deploy.md](docs/deploy.md) 用纯 `docker run` 运行单个容器。

也可以直接运行：

```bash
go run ./cmd/smokeping check --config examples/config.yaml
go run ./cmd/smokeping serve --config examples/config.yaml
```

启用或修改 `storage` 的保留期、`server.listen`、`server.data_dir`、`server.workers` 或 TLS 设置后需要重启；其他配置可通过 `SIGHUP` 热重载：

```bash
kill -HUP "$(pidof smokeping)"
```

完整字段、默认值和约束见 [配置参考](docs/configuration.md)，示例见 [examples/config.yaml](examples/config.yaml)。

## 命令

| 命令 | 用途 |
|---|---|
| `serve --config PATH [--log-level LEVEL]` | 启动调度器、存储、告警/通知、Web/API 和 agent 同步接口。`SIGHUP` 热重载，`INT`/`TERM` 优雅停止。 |
| `agent --config PATH [--log-level LEVEL]` | 启动只主动外联的远程探测节点。 |
| `check --config PATH [--agent]` | 严格校验配置；服务端模式还检查本机探测类型/平台要求。`--agent` 校验 agent 客户端配置。 |
| `once --config PATH --target ID --probe NAME [--json]` | 本地立即执行一轮探测并打印结果，不写入存储。即使目标配置了 `agent`，该命令仍由当前进程执行。 |
| `version` | 输出版本；可用 `-ldflags "-X main.version=..."` 注入。 |

退出码：0 成功；1 配置、运行或探测基础设施错误（`once` 中目标超时/丢包不算命令失败，权限失败算失败）；2 命令行用法错误。

## 探测类型

| 类型 | 行为 | 成功条件 |
|---|---|---|
| `ping` | 发送 ICMP Echo，先尝试无特权数据报 ICMP socket，再尝试需额外权限的 raw socket。 | 收到地址、序号、随机载荷都匹配的 Echo Reply。 |
| `tcping` | 对配置端口完成完整 TCP 三次握手并计时，然后关闭连接；不做 SYN 半开扫描。 | 握手成功。连接被拒绝的样本不计 RTT，记为丢包并带错误 `refused`。 |
| `udping` + `mode: echo` | 向目标 UDP 端口发送带随机 nonce 的载荷，等待应用原样回显。 | 收到来源正确且 nonce 匹配的回复。目标必须是 UDP Echo 服务。 |
| `udping` + `mode: closed` | 发送 UDP 数据报，把 ICMP Port Unreachable 作为路径/主机响应并计时。目前仅 Linux 支持。 | 收到匹配该 socket 的端口不可达错误。端口开放或过滤会超时。 |

探测预算由配置校验强制执行：

```text
(samples - 1) * spacing + timeout + timeout + min(interval / 10, 2s) <= interval
```

公式中的第二个 `timeout` 是每轮解析主机名的超时上限，`min(interval / 10, 2s)` 是调度器确定性 jitter 的最大延迟。DNS 在 RTT 计时窗口外解析，使用 60 秒缓存并在可用地址间轮换。解析失败记录为 100% 丢包和 `dns` 错误。权限不足、资源耗尽、内部错误、取消以及存在未尝试样本的不完整轮次只记为采集器基础设施故障，不形成目标丢包数据点。

UDP 示例：

```yaml
probes:
  udp-echo:
    type: udping
    mode: echo
    port: 7
    samples: 3
    interval: 60s
  udp-closed:
    type: udping
    mode: closed    # Linux only
    port: 53
    samples: 3
    interval: 60s
```

## 数据与图表

每轮保存发送/接收数、最小/中位/平均/最大 RTT、标准差、错误类型和实际解析地址。SQLite 中：

- 原始轮次默认保留 48 小时；
- 5 分钟聚合默认保留 30 天；
- 1 小时聚合默认保留 730 天。

查询根据时间范围自动选择数据源。返回的每个时间桶都有 `has_data`；无数据桶的延迟和丢包字段为 `null`，不会用 0 代替。图表会跨过仅由降采样步长造成的稀疏桶，但真正断档保留为断线。6 小时以内的范围使用包含秒的时间轴。

默认图表范围：1 小时、3 小时、24 小时、7 天、30 天、1 年；可用 `?range=1h|3h|24h|7d|30d|1y`。

图表类型与原版 SmokePing 对应（细节与差异见 [docs/reference/original/GRAPHS.md](docs/reference/original/GRAPHS.md)）：

- **详情图**（`/target/{id}`）：黑色中位 RTT 线、`[min, max]` 浅灰样本范围带、`median ± stddev/2` 深色带、沿中位线按每轮丢包个数着色的轨迹（0 丢包为绿色，分档阈值按探测的每轮样本数计算，与原版默认配色一致）；图例统计 `平均/最大/最小/当前`、`sd`（所选区间 median 序列的总体标准差）、`am/s`（平均中位 / sd）与丢包统计。拖拽框选缩放 x 轴，双击重置。
- **总览小图**（首页每个目标卡片）：该目标所有探测系列的中位线与 ±标准差带，图例 `av md / av ls / sd / am-as`；步长由服务端按数据保留期自动选择。
- **多主机对比**（`/compare`）：勾选最多 24 个系列叠加，图例口径同总览。
- 标注 `av sd` 的每点标准差按时间桶内有效轮次的每轮标准差取平均，`am/as = av md / av sd`；图例 `sd` 是区间内 median 序列的总体标准差（同原版 `get_stddev`）。原版逐样本 smoke 层在 Go 版用 `[min, max]` 带近似；每轮标准差只统计成功样本（原版把丢失样本按 0 计入），有丢包时略小于原版。
- 从 v2 及更早 schema 升级的数据库，历史 5 分钟/1 小时聚合桶没有标准差（查询返回 `null`，不是 0）；v3 已有的 stddev 聚合在升级后保留，新写入或由 raw 全量重建的桶正常返回 `rtt_stddev_ms`，旧桶只做增量合并时仍保持未知直到下一次全量重建。

## 告警与通知

```yaml
notifiers:
  ops-webhook:
    type: webhook
    url: "https://alerts.example.com/smokeping"
    secret: "${SMOKEPING_WEBHOOK_SECRET}"

alerts:
  - name: loss-high
    on:
      groups: ["Internet/*"]
    conditions:
      - {field: loss_pct, op: gte, value: 20}
      - {field: rtt_median_ms, op: gt, value: 150}
    for: 3
    clear_for: 2
    repeat: 4h
    notify: [ops-webhook]
```

所有条件同时满足才算失败。缺少规则引用的指标时保持原状态；只有入队时处于新鲜窗口内的新轮次才进入告警队列，已入队轮次的失败重试和启动补偿不会因后续变旧被丢弃。状态转换与通知 outbox 在同一事务写入。Webhook 请求体为事件 JSON；配置 `secret` 后发送 `X-SmokePing-Signature: sha256=<hmac>`。SMTP 支持 `starttls`、隐式 `tls` 和 `none`。

投递失败会指数退避重试，累计最多 5 次；永久失败保留最近错误。投递语义为 at-least-once：投递成功与状态落库之间发生崩溃或关停时可能重发，接收端应使用幂等键去重。首页“最近通知投递”和 `/api/v1/notifications` 显示待发送、已发送和永久失败状态。详细规则、字段和限制见 [配置参考](docs/configuration.md#alerts)。

## 分布式 agent

中心节点注册 token 并给目标指定 agent：

```yaml
agents:
  edge-1:
    token: "${SMOKEPING_AGENT_TOKEN}"   # 24–4096 字节，不含空白或控制字符

targets:
  - id: branch-router
    title: Branch Router
    host: 192.0.2.10
    probes: [icmp]
    agent: edge-1
```

远程节点使用独立配置：

```yaml
agent:
  id: edge-1
  server_url: "https://monitor.example.com"
  token: "${SMOKEPING_AGENT_TOKEN}"
  state_dir: "/var/lib/smokeping-agent"
  poll_interval: 30s
  max_offline: 24h
```

```bash
./bin/smokeping agent --config /etc/smokeping/agent.yaml
```

agent 只接受分配给自己的目标，结果先在本地 SQLite spool 持久化，服务器返回有效同步响应后才删除；重复上传由服务端幂等处理。agent 使用服务端接收/发送时间戳校准时钟，连续无法同步超过 `max_offline` 后暂停探测，恢复同步后继续。中心下发的分配不包含通知器密码或其他 agent 的 token。

agent 同步接口：`POST /api/v1/agent/sync`，Bearer token 认证，协议版本 1。除回环连接外要求 HTTPS（直接 TLS 或由同机回环反向代理终止 TLS）；也可显式设置 `server.allow_insecure_agents: true`，但不建议暴露明文 token。

## Web、API 与指标

界面为只读；不提供在浏览器中编辑配置、触发探测或管理用户的功能。默认只监听 `127.0.0.1:8080`。若需跨主机访问，请放在带认证和 TLS 的反向代理后。同机回环代理应覆盖或追加 `X-Forwarded-For`（最右项为真实客户端），终止 TLS 时设置 `X-Forwarded-Proto: https`；多条同名 header 会合并后取最右值，不信任 `X-Real-IP`，这些头只在请求来自回环代理时被信任。代理缺少有效转发头时会在 agent 同步路径告警一次。

| 路径 | 说明 |
|---|---|
| `GET /` | 目标分组、最新状态和最近通知投递。 |
| `GET /target/{id}?probe=NAME&range=24h` | 单目标探测详情、详情图与数据表。 |
| `GET /compare?series_key=K1&series_key=K2` | 多主机对比页（最多 24 个系列）。 |
| `GET /api/v1/targets` | 目标、探测系列及最新状态 JSON。 |
| `GET /api/v1/series?series_key=K&from=RFC3339&to=RFC3339[&step=60s]` | 时间序列；`step` 可省略由服务端按范围选择。最大 2000 点。响应含 `samples`（探测每轮样本数）与 `interval_seconds`。 |
| `GET /api/v1/graph?series_key=K1&series_key=K2&range=24h[&step=10m]` | 多系列图数据与 `av_md/av_ls/av_sd/median_sd_ms/am_as` 统计、每系列 `samples`；`series_key` 可重复或逗号分隔，最多 24 个；`range` 为 `1h|3h|24h|7d|30d|1y`，也可用 `from`/`to`。 |
| `GET /api/v1/alerts` | 当前告警状态和指标值。 |
| `GET /api/v1/notifications` | 最近 50 条通知投递状态及最近错误。 |
| `GET /api/v1/status` | 版本、配置版本、计数器和调度器统计。 |
| `GET /healthz`, `GET /readyz` | 存活与就绪检查。 |
| `GET /metrics` | Prometheus 文本格式的调度、入库、agent 和通知指标。 |
| `POST /api/v1/agent/sync` | agent 分配与结果同步接口。 |

TLS 和请求头安全：页面默认带 CSP、`X-Content-Type-Options`、`X-Frame-Options` 和 `Referrer-Policy`。API 查询限制范围、步长、点数；agent 请求体上限 2 MiB、每次同步最多 500 条结果。

## 部署

一键部署（详见 [docs/deploy.md](docs/deploy.md)）：

```bash
make up              # Docker Compose：构建镜像并启动，宿主仅监听 127.0.0.1:8080
./deploy/docker-up.sh      # 同上（不用 make 的一键脚本，可设 SMOKEPING_PORT）
make health          # 验证 /healthz
sudo ./deploy/install.sh   # 无 Docker 的 systemd 裸机安装
```

- Docker Compose 方式无需本机 Go 工具链；不用 Compose 时可按 [docs/deploy.md](docs/deploy.md) 的 `docker run` 方式运行单容器。
- Docker 方式使用命名卷 `<项目名>_smokeping-data` 保存 `/var/lib/smokeping`，容器以非 root 运行，`docker-compose.yml` 只设置 `net.ipv4.ping_group_range` 以启用无特权 ICMP（非 root 进程拿不到 `NET_RAW`，需要 raw socket 兜底时按 docs/deploy.md 以 root 运行）。
- 裸机方式复用 `packaging/smokeping.service`，配置模板为 `deploy/config.systemd.yaml`；已存在的 `/etc/smokeping/config.yaml` 不会被覆盖。
- 数据目录应仅服务用户可读写；程序以 WAL 模式打开 SQLite。
- 示例 systemd 单元在 [packaging/smokeping.service](packaging/smokeping.service) 和 [packaging/smokeping-agent.service](packaging/smokeping-agent.service)。
- 示例单元从 `/etc/smokeping/config.yaml`（agent 为 `/etc/smokeping/agent.yaml`）读取配置，并通过 `StateDirectory` 提供 `/var/lib/smokeping` 与 `/var/lib/smokeping-agent`；请让 `server.data_dir` / `agent.state_dir` 与这些路径一致。
- SMTP、Webhook、agent token 建议通过 `${ENV}` 或 `@file:/path` 提供，不要写进入提交的配置文件。
- Linux 上无特权 ICMP socket 不可用时，`ping` 会尝试 raw socket；服务单元可授予 `CAP_NET_RAW`。无法打开 ICMP socket 时不会伪造丢包，会记录基础设施故障并在状态指标中计数。

编译和测试：

```bash
CGO_ENABLED=0 go build -o bin/smokeping ./cmd/smokeping
go test ./...
go test -race ./...
go test -count=1 ./e2e
go test ./internal/storage -run '^$' -bench .
```

测试覆盖配置校验、三种原生探测的回环测试、调度/关闭/重载、SQLite 聚合与保留期、告警状态机、Webhook/SMTP 投递、HTTP/API、agent 端到端同步和 spool 持久化。`e2e/` 会构建真实 CLI 二进制，启动服务端、远程 agent、本地 TCP/UDP 目标与 Webhook 接收器，验证探测入库、时序查询、告警通知、热重载和优雅停止；`-short` 模式会跳过该测试。需要 ICMP/权限的用例在环境不允许时会跳过并说明原因。

## 目录结构

```text
cmd/smokeping/        命令行入口与信号处理
internal/config/        严格 YAML 解析、校验、运行快照
internal/model/         配置编译结果、系列身份、轮次/API 类型
internal/probe/         原生 ICMP、TCP、UDP 探测
internal/resolve/       带 TTL 和地址轮换的解析器
internal/scheduler/     时间对齐、并发、轮次执行
internal/storage/       SQLite 模式、入库、降采样、查询、维护
internal/alert/         告警条件与滞回状态机
internal/notify/        Webhook/SMTP 投递与重试
internal/agent/         远程 agent 轮询、spool 和调度
internal/agentproto/    agent JSON 协议
internal/web/           模板、静态资源、API、指标
internal/server/        进程装配、HTTP 服务、重载、生命周期
e2e/                    真实二进制端到端测试
examples/               服务端和 agent 示例配置
docs/                   配置参考
packaging/              systemd 单元示例
deploy/                 Docker/Compose 配置、裸机安装脚本与文档
```

## 与 Perl 版 SmokePing 的差异

- 使用 YAML 配置，不支持 `@include`、`@define` 或 Perl 版探测模块。
- 数据保存在 SQLite，不生成/读取 RRDtool 文件，也没有 RRDtool 的外部依赖。
- 原生内置 `ping`、`tcping`、`udping`；不加载 Perl 探测模块，也不调用外部 `tcping` 脚本。
- 配置语法、Web UI 和告警规则不保证与 Perl 版相同；迁移需要手工重写配置。
- 图表面板只读；提供与原版对应的详情/总览/多主机对比三类图（见 [docs/reference/original/GRAPHS.md](docs/reference/original/GRAPHS.md)），但不提供 SmokePing CGI 的全部 URL 参数、菜单样式、对数纵轴、uptime 背景和自定义丢包配色。

前端图表使用随仓库内嵌的 uPlot，其 MIT 许可证见 [internal/web/static/uPlot.LICENSE](internal/web/static/uPlot.LICENSE)。
