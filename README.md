# SmokePing Go

SmokePing Go 是 SmokePing 的 Go 重写版本，用于监控主机与网络路径的延迟和丢包。一个静态链接的二进制内包含原生 ICMP、TCP、UDP 探测，SQLite 时序存储与降采样，告警和通知，只读 Web 界面，以及主动连接中心的分布式探测 agent。

Go 程序编译为单个静态链接的二进制，运行时不需要 Perl、RRDtool、CGO 动态库或 Node。配置使用经过严格校验的单一 YAML 文档。

## 功能

- 原生 `ping`（ICMPv4/ICMPv6）、`tcping` 和 `udping`（UDP Echo 或 Linux closed-port 模式）。
- 按 UTC 对齐的探测调度，SQLite WAL 存储原始轮次、5 分钟聚合和 1 小时聚合。
- 原生 Go 页面壳与 Preact / TypeScript / uPlot 前端，提供总览、目标详情和多主机对比。
- 按丢包和 RTT 指标判定告警，通过带 HMAC 的 Webhook 或 SMTP 发送通知。
- 远程 agent 主动同步探测结果，使用本地 SQLite spool 保证断线期间不丢结果。

## 快速开始

使用 Docker Compose（推荐，要求 Docker 24+ 和 `docker compose` 插件）：

```bash
make up
```

打开 `http://127.0.0.1:8080/`。停止服务用 `make down`；端口、配置、密钥和升级方式见 [部署文档](docs/deploy.md)。

也可以直接构建并运行 Go 二进制（要求 Go 1.27.5，见 [`go.mod`](go.mod)）：

```bash
go build -o bin/smokeping ./cmd/smokeping
./bin/smokeping check --config examples/config.yaml
./bin/smokeping serve --config examples/config.yaml
```

示例配置只监听回环地址，数据写入 `./data`。跨主机访问、ICMP 权限、TLS 和 systemd 部署见 [部署文档](docs/deploy.md)。

## 文档

| 文档 | 内容 |
|---|---|
| [使用指南](docs/usage.md) | 命令、探测类型、页面与图表、数据查询、告警通知、分布式 agent、Web / API 和与 Perl 版的差异 |
| [配置参考](docs/configuration.md) | 严格 YAML 规则、全部字段和默认值、校验规则、热重载与 agent 协议 |
| [部署文档](docs/deploy.md) | Docker Compose、`docker run`、systemd、密钥、反向代理、升级、备份与验证 |
| [图表参考](docs/reference/original/GRAPHS.md) | 数据到图形的映射、颜色分档、坐标轴、图例和对照说明 |
| [开发指南](docs/development.md) | 前端开发、构建发布、测试、目录结构 |

## 与 SmokePing 的关系

SmokePing Go 使用单一严格校验的 YAML 配置和 SQLite 存储，不读取 RRD 文件，也不支持上游的 `@include`、`@define` 或 Perl 探测模块。内置探测和主要图表视觉尽量贴近 SmokePing 2.9.0；完整差异见 [使用指南](docs/usage.md#与-perl-版-smokeping-的差异) 和 [图表参考](docs/reference/original/GRAPHS.md)。

## 许可证

本项目采用与 SmokePing 原项目相同的 GNU General Public License v2 或更高版本（GPL-2.0-or-later）。上游 SmokePing 的版权与许可声明见 [`COPYRIGHT`](COPYRIGHT)，许可证全文见 [`LICENSE`](LICENSE)。内嵌的 uPlot 与 Preact 仍按其 MIT 许可证分发，随项目分发的第三方许可证汇总见 [`web/THIRD_PARTY_LICENSES.md`](web/THIRD_PARTY_LICENSES.md)。
