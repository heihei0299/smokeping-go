# SmokePing Go

Go 重写的 SmokePing：原生 ICMP `ping`、TCP `tcping`、UDP `udping` 探测，嵌入式只读 Web 界面（原版同口径的详情 / 总览 / 多主机对比图），SQLite 时序存储与降采样，持久告警与通知，以及主动外联的分布式探测 agent。

单二进制运行，不依赖 Perl / RRDtool，核心不启用 CGO；配置为严格校验的 YAML。

## 特性

- **探测**：`ping`（ICMPv4/6）、`tcping`、`udping`（UDP Echo / Linux closed-port）。
- **调度**：UTC 对齐、确定性抖动、全局并发上限、同系列不重叠；采集器故障不记为目标丢包。
- **存储**：SQLite WAL，原始轮次 + 5 分钟 + 1 小时聚合，可配置保留期，显式空桶。
- **界面**：服务端内嵌模板 / CSS / JS（uPlot），使用原版项目图标；详情图、首页总览小图、`/compare` 多主机对比。
- **告警**：丢包 / RTT 滞回状态机，Webhook（HMAC）与 SMTP，outbox 重试去重。
- **分布式**：agent 通过 HTTPS 主动外联同步，独立 token、时间校准、本地 spool。
- **运维**：`check` / `once`、`SIGHUP` 热重载、优雅停机、`/healthz`、`/metrics`。

## 快速开始

要求 Go 1.27.5（见 `go.mod`）。

```bash
go build -o bin/smokeping ./cmd/smokeping
./bin/smokeping check --config examples/config.yaml
./bin/smokeping serve --config examples/config.yaml
```

打开 `http://127.0.0.1:8080/`。示例配置仅监听回环，数据写入 `./data`。字段与默认值见 [配置参考](docs/configuration.md)，示例见 [examples/config.yaml](examples/config.yaml)。热重载用 `kill -HUP "$(pidof smokeping)"`；修改 `storage`、`server.listen` / `data_dir` / `workers`、TLS 需重启。

### Docker 一键部署

没有本机 Go 环境时（Docker 24+，含 `docker compose`）：

```bash
./deploy/docker-up.sh    # 或 make up：构建镜像并启动，仅监听 127.0.0.1:8080
make health              # 验证 /healthz
```

也可不用 Compose 直接 `docker run`，或 `sudo ./deploy/install.sh` 做 systemd 裸机安装。端口、数据卷、密钥注入（`${ENV}` / `@file:`）、备份与升级见 [部署文档](docs/deploy.md)。

## 命令

| 命令 | 用途 |
|---|---|
| `serve --config PATH [--log-level LEVEL]` | 启动调度、存储、告警 / 通知、Web / API、agent 同步；`SIGHUP` 热重载 |
| `agent --config PATH [--log-level LEVEL]` | 启动远程探测 agent |
| `check --config PATH [--agent]` | 校验配置（服务端模式还检查探测 / 平台要求） |
| `once --config PATH --target ID --probe NAME [--json]` | 立即执行一轮探测，不落库 |
| `version` | 输出版本 |

退出码：0 成功；1 配置 / 运行 / 探测基础设施错误；2 用法错误。

## 探测类型

| 类型 | 行为 |
|---|---|
| `ping` | ICMP Echo；先尝试无特权数据报 socket，再尝试 raw socket |
| `tcping` | 完整 TCP 三次握手并计时，然后关闭；不做 SYN 扫描 |
| `udping` + `mode: echo` | 带 nonce 的 UDP 载荷，等待应用原样回显 |
| `udping` + `mode: closed` | 以 ICMP Port Unreachable 计时，仅 Linux |

探测预算由校验强制执行：`(samples-1)*spacing + 2*timeout + min(interval/10, 2s) <= interval`。DNS 在计时窗口外解析（60s 缓存、地址轮换）。示例与细节见 [配置参考](docs/configuration.md#probes)。

## 数据与图表

每轮保存 sent / recv、min / median / avg / max、stddev、错误与解析地址。默认保留：原始 48h、5 分钟 30 天、1 小时 730 天；查询按范围自动选择数据源，无数据桶返回 `null`。

原版 SmokePing 三类图（口径、参考素材与差异见 [GRAPHS.md](docs/reference/original/GRAPHS.md)）：

- **详情图**（`/target/{id}`）：中位线按每轮丢包个数着色，`[min,max]` 样本带，`median±stddev/2` 深色带，统计 `平均/最大/最小/当前 · sd · am/s`；拖拽缩放，双击重置。
- **总览小图**：首页每目标迷你图，图例 `av md / av ls / sd / am-as`。
- **多主机对比**（`/compare`）：最多叠加 24 个系列。

时间范围：`1h|3h|24h|7d|30d|1y`。

## 告警与通知

规则按丢包 / RTT 等指标做滞回判定（`for` / `clear_for` / `repeat`），状态转换与通知 outbox 同事务写入。Webhook 带 `X-SmokePing-Signature: sha256=<hmac>`；SMTP 支持 `starttls` / `tls` / `none`；投递语义 at-least-once，最多 5 次指数退避。配置与规则见 [配置参考](docs/configuration.md#alerts)。

## 分布式 agent

中心在 `agents` 注册 token 并给目标指定 `agent`；远程节点使用独立配置运行 `smokeping agent`，只接受分配给自己的目标，结果先在本地 SQLite spool 持久化，服务端确认后删除。同步接口为 `POST /api/v1/agent/sync`（Bearer token，协议 v1），除回环外要求 HTTPS。字段见 [配置参考](docs/configuration.md#agents-与-agent)。

## Web、API 与指标

界面只读，默认仅监听 `127.0.0.1:8080`；跨主机访问请放在带认证与 TLS 的反向代理后（详见 [部署文档](docs/deploy.md#对外访问)）。

| 路径 | 说明 |
|---|---|
| `GET /` | 分组、最新状态、最近通知投递、总览小图 |
| `GET /target/{id}?probe=NAME&range=24h` | 目标详情与详情图 |
| `GET /compare?series_key=K...` | 多主机对比（≤24 个系列） |
| `GET /api/v1/targets` | 目标、系列及最新状态 |
| `GET /api/v1/series?series_key=K&from=...&to=...[&step=]` | 单系列时间序列（≤2000 点） |
| `GET /api/v1/graph?series_key=K...&range=24h[&step=]` | 多系列数据与 `av_md/av_ls/av_sd/median_sd_ms/am_as` 统计 |
| `GET /api/v1/alerts`、`/api/v1/notifications`、`/api/v1/status` | 告警、通知投递、运行状态 |
| `GET /healthz`、`/readyz`、`/metrics` | 健康检查与 Prometheus 指标 |
| `POST /api/v1/agent/sync` | agent 分配与结果同步 |

页面默认带 CSP 等安全头；API 限制范围、步长与点数。
`step` 参数使用 Go duration 写法（如 `step=300s`），裸数字会被拒绝。

## 测试

```bash
go test ./...
go test -race ./...
go test -count=1 ./e2e   # 构建真实二进制，含 agent / webhook 端到端
```

## 与 Perl 版 SmokePing 的差异

- YAML 配置，不支持 `@include` / `@define` 或 Perl 探测模块；迁移需手工重写配置。
- 数据存 SQLite，不读写 RRD 文件，无 RRDtool 依赖。
- 内置 `ping` / `tcping` / `udping`，不调用外部探测程序。
- 三类图与原版同口径，但不提供 SmokePing CGI 的全部参数、菜单样式、对数纵轴、uptime 背景和自定义丢包配色。

## 目录结构

```text
cmd/smokeping/     命令行入口与信号处理
internal/         config、model、probe、resolve、scheduler、storage、
                  alert、notify、agent、agentproto、web、server
e2e/              真实二进制端到端测试
examples/         服务端与 agent 示例配置
docs/             配置参考、部署、原版图表参考素材
packaging/        systemd 单元示例
deploy/           Docker / Compose、一键脚本与安装脚本
```

前端图表使用随仓库内嵌的 uPlot（MIT，见 [internal/web/static/uPlot.LICENSE](internal/web/static/uPlot.LICENSE)）。
