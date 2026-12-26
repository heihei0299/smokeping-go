# SmokePing Go

Go 重写的 SmokePing：原生 ICMP `ping`、TCP `tcping`、UDP `udping` 探测，嵌入式只读 Web 界面（原版同口径的详情 / 总览 / 多主机对比图），SQLite 时序存储与降采样，持久告警与通知，以及主动外联的分布式探测 agent。

单二进制运行，不依赖 Perl / RRDtool，核心不启用 CGO；配置为严格校验的 YAML。

## 特性

- **探测**：`ping`（ICMPv4/6）、`tcping`、`udping`（UDP Echo / Linux closed-port）。
- **调度**：UTC 对齐、确定性抖动、全局并发上限、同系列不重叠；采集器故障不记为目标丢包。
- **存储**：SQLite WAL，原始轮次 + 5 分钟 + 1 小时聚合，可配置保留期，显式空桶。
- **界面**：Go `html/template` 页面壳 + Preact 11 / TypeScript / Vite 页面组件 + uPlot 1.6.32，使用原版项目图标；详情图、首页总览小图、`/compare` 多主机对比。Vite 产物提交在仓库中并嵌入单二进制。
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

浏览器端构建产物已提交到 `internal/web/static/dist/`，因此上面的 `go build`、交叉编译和仅 Go 环境的测试不需要 Node。

## 前端开发

前端源码在 `web/`（Preact 11 + TypeScript + Vite 8 + uPlot 1.6.32，测试使用 Vitest / happy-dom / Playwright）。Go 只负责路由、页面壳、导航、`data-presentation` 和启动参数，三个页面根组件位于 `web/src/entries/`。

```bash
cd web
npm ci
npm run typecheck
npm run test
npm run build          # 生成 internal/web/static/dist/、.vite/manifest.json 与 .gz/.br 预压缩 sidecar
npm run test:e2e       # 构建临时 Go 二进制并通过 agent sync API 注入合成数据
```

- 建议 Node 24 LTS（Vite 8 / Vitest 5 的 engines 要求）；本机 Node 26 也可运行。
- 修改前端源码后必须重新执行 `npm run build` 并把 `internal/web/static/dist/` 一起提交；`push` / `pull_request` 触发的 `.github/workflows/ci.yml` 会执行 `go vet`、Go 测试、前端 typecheck/Vitest/build，并检查 dist 无差异且没有新增未跟踪文件。
- 图表代码（uPlot 及其绘制层）通过 `charts/loader.ts` 异步加载，入口仅保留轻量运行时；总览与对比的 graph 请求带 `compact=1&fields=overlay`（只返回绘图需要的 median/stddev 与统计），详情请求带 `compact=1`。静态资源优先返回预压缩的 brotli/gzip sidecar。`cd web && npm run perf:bundle` 可输出入口/异步闭包体积；`PLAYWRIGHT_CHROMIUM_EXECUTABLE=/usr/bin/chromium npm run perf:measure` 运行 40 目标 ×180 轮、5 次中位数的性能 harness（口径见 `web/testdata/perf/README.md`）。
- Playwright 首次运行需要 `npx playwright install chromium`；浏览器测试的 Go 服务、临时 SQLite 与合成轮次由 `web/test/e2e/start-server.mjs` 启动，不增加生产 seed 命令。
- 联调 HMR 时先运行 `npm run dev`（Vite dev server 默认 `http://127.0.0.1:5173`，base 为 `/static/dist/`），再用 `SMOKEPING_WEB_DEV_SERVER=http://127.0.0.1:5173 ./bin/smokeping serve --config examples/config.yaml` 启动 Go。只有设置该环境变量时页面模板才加载 Vite dev client/入口并把 CSP 放行到该来源；该来源只接受 loopback 主机（`localhost`、`127.0.0.1`、`::1`），其他地址会启动失败。生产模式只读取嵌入的 `dist`，不依赖 Node，页面不包含内联脚本。

### 预编译二进制

推送 `v*` 标签（例如 `v0.1.0`）会触发 `.github/workflows/release.yml`：先运行 Go 与前端测试，再交叉编译并发布 GitHub Release 归档（`tar.gz`，Windows 为 `zip`），附带 `SHA256SUMS`。

当前发布目标：`linux/amd64`、`linux/arm64`、`darwin/amd64`、`darwin/arm64`、`windows/amd64`。归档内含可执行文件、`README.md`、`LICENSE`、`COPYRIGHT` 与 `THIRD_PARTY_LICENSES.md`。

### Docker 镜像

推送 `v*` 标签会在 `.github/workflows/docker.yml` 中构建并发布多架构（`linux/amd64`、`linux/arm64`）镜像到 GitHub Container Registry；也可通过 `workflow_dispatch` 指定版本重新构建：

```bash
docker pull ghcr.io/heihei0299/smokeping-go:v0.2.0
# 或
docker pull ghcr.io/heihei0299/smokeping-go:latest
```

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

每轮保存 sent / recv、min / median / avg / max、stddev、错误、解析地址与规范地址集合、逐样本 RTT（schema v5 起；升级前的轮次和旧聚合桶没有逐样本数据）。默认保留：原始 48h、5 分钟 30 天、1 小时 730 天；查询按范围自动选择数据源，无数据桶返回 `null`。

原版 SmokePing 三类图（口径、参考素材与差异见 [GRAPHS.md](docs/reference/original/GRAPHS.md)）：

- **详情图**（`/target/{id}?probe=NAME`）：按 `presentation.detail.ranges`（默认 3h / 30h / 10d / 360d 四档）逐档独立取数并堆叠（加载失败或无数据的档不绘制，也不参与 unison 上限）；每档画 `floor(samples/2)` 层灰阶 smoke 带（排序样本成对秩，丢包在两端对齐）、中位线（浅色 `#202020` / 深色 `#e5e7eb`）、按每轮丢包分档着色的 `median ± swidth` 带（覆盖中位线），线性时纵轴固定在 `0..上限` 并使用 `Seconds` + SI 刻度；英文图例 `median rtt` / `packet loss` / `packet loss window` / `loss color` / `probe` / 日期（2.9.0 无 `end:` 前缀）。`packet loss window` 为本地附加行，显示整窗 `1-Σrecv/Σsent` 丢包率与 `recv/sent` 总数；缺口按查询步长与探测间隔断开；旧数据缺少 smoke 时以桶的 `[min,max]` 浅灰带近似（`samples` 为 1 或 2 时不回退，上界可超纵轴上限并被裁切）。可选 `logarithmic`、`loss_background`、`nodata_color`、自定义 `loss_colors` / `uptime_colors`；uptime 背景与 `Link Up` 行默认关闭，需设 `presentation.detail.uptime_background: true` 才显示；支持 `start` / `end` 时间范围导航（`end` 超过当前时间会截到当前时间）。
- **总览小图**：首页每个目标一张，尺寸与默认范围来自 `presentation.overview`（默认 600×50、10h）；纵轴固定线性 `0..上限`（上限按数据最大值 ×1.2 近似），`Seconds` + SI 刻度；`median ± rtt_stddev/2` 带；图例 `av md / av ls / av sd / am/as`（`av sd` 为每轮样本标准差的时间平均，`am/as = av md / av sd`）；单系列标 `med RTT`，多系列标 `median RTT from <source>`；页脚显示探测描述与日期；不使用 `overview.max_rtt`。
- **多主机对比**（`/compare`）：最多叠加 24 个系列，颜色与尺寸取 `presentation`（默认 12 色）；纵轴固定 `0..上限`（上限按数据最大值 ×1.2 近似，`detail.max_rtt` 在线性与对数模式下都封顶上限，超过上限的绘制值置空）；`median ± rtt_stddev/2` 带；图例 `av md / av ls / sd / am/as`（`sd` 为中位序列总体标准差，`am/as = av md / av sd`）；`logarithmic` 生效，`unison_tolerance` 不作用。

时间范围：详情图默认按 `presentation.detail.ranges` 堆叠各档；详情页工具栏的快捷按钮 `3h|6h|24h|1w|30d` 可切换为单张时间窗曲线（再点当前按钮回到配置档位，选择保存在 URL `range`）。首页总览小图也提供同组 `3h|6h|24h|1w|30d` 快捷按钮（URL `range`，`start`/`end` 优先于 `range`）；`/compare` 的时间按钮为 `1h|3h|6h|24h|1w|30d|1y`。`/target/{id}`、`/compare` 还接受 URL `start` / `end`（纯数字 epoch、`YYYY-MM-DD HH:MM[:SS]`、`YYYY-MM-DD`、`now`，按浏览器本地时区解析；仅给 `start` 时结束为当前时间，仅给 `end` 时开始为结束前 1 小时）；首页总览小图也接受 URL `start` / `end`，没有导航表单。详见 [配置参考](docs/configuration.md#图表时间范围navigator)。

## 告警与通知

规则按丢包 / RTT 等指标做滞回判定（`for` / `clear_for` / `repeat`），状态转换与通知 outbox 同事务写入。Webhook 带 `X-SmokePing-Signature: sha256=<hmac>`；SMTP 支持 `starttls` / `tls` / `none`；投递语义 at-least-once，最多 5 次指数退避。配置与规则见 [配置参考](docs/configuration.md#alerts)。

## 分布式 agent

中心在 `agents` 注册 token 并给目标指定 `agent`；远程节点使用独立配置运行 `smokeping agent`，只接受分配给自己的目标，结果先在本地 SQLite spool 持久化，服务端确认后删除。同步接口为 `POST /api/v1/agent/sync`（Bearer token，协议 v1），除回环外要求 HTTPS。`pings_us`（逐样本 RTT）与 `resolved_set`（规范地址集合）是 v1 新增的可选字段；服务端严格解码未知字段，升级顺序必须是先升级服务端再升级 agent。旧 agent 仍可使用，但缺少地址集合时 uptime 按单地址轮转比较，多地址轮转下可能误判地址变化。字段见 [配置参考](docs/configuration.md#agents-与-agent)。

## Web、API 与指标

界面只读，默认仅监听 `127.0.0.1:8080`；跨主机访问请放在带认证与 TLS 的反向代理后（详见 [部署文档](docs/deploy.md#对外访问)）。

| 路径 | 说明 |
|---|---|
| `GET /` | 分组、最新状态、最近通知投递、总览小图 |
| `GET /target/{id}?probe=NAME[&start=...&end=...]` | 目标详情与详情图；带 `start`/`end` 时显示单张 Navigator Graph |
| `GET /compare?series_key=K...[&range=24h\|&start=...&end=...]` | 多主机对比（≤24 个系列） |
| `GET /api/v1/targets` | 目标、系列及最新状态（总览与对比页选项） |
| `GET /api/v1/targets/{id}` | 单个目标的系列、状态、告警与 `detail_ranges`（目标详情页） |
| `GET /api/v1/series?series_key=K&from=...&to=...[&step=][&uptime=0][&smoke=0]` | 单系列时间序列（≤2000 点，默认含 `smoke_us`、`uptime_s`） |
| `GET /api/v1/graph?series_key=K...&range=24h[&step=][&uptime=0][&smoke=0]` | 多系列数据（也可用 `from`/`to` 替代 `range`）；每系列含 `samples`、`probe_desc`、`interval_seconds`、points（默认含 `smoke_us`、`uptime_s`）与 `stats`（`av_md_ms`/`av_ls_pct`/`av_sd_ms`/`median_sd_ms`/`am_as`，以及整窗 `total_sent`/`total_received`/`total_loss_pct`）；总览小图与 `/compare` 请求带 `uptime=0&smoke=0` 跳过不需要的计算。`/api/v1/series` 顶层同样返回 `total_sent`/`total_received`/`total_loss_pct` |
| `GET /api/v1/alerts`、`/api/v1/notifications`、`/api/v1/status` | 告警、通知投递、运行状态 |
| `GET /healthz`、`/readyz`、`/metrics` | 健康检查与 Prometheus 指标 |
| `POST /api/v1/agent/sync` | agent 分配与结果同步 |

页面默认带 CSP 等安全头；API 限制范围、步长与点数。
`step` 参数使用 Go duration 写法（如 `step=300s`），裸数字会被拒绝。
未传 `step` 时，自动步长会对齐存储聚合粒度与所选系列探测间隔的最小公倍数，避免因 `step` 小于或不能整除探测间隔而产生规则空桶和假缺口；显式传 `step` 时按调用方给出的步长执行。
客户端发送 `Accept-Encoding: gzip` 时，足够大的 HTML/JSON 响应与静态 JS/CSS 会压缩返回。

## 测试

Go 测试不需要 Node。前端使用 Vitest + happy-dom 覆盖纯函数与组件 DOM，Playwright 覆盖三个页面的关键浏览器流程：

```bash
make test                         # go test ./... + web Vitest
(cd web && npm run typecheck && npm run test && npm run build)
(cd web && npm run test:e2e)      # 临时 Go 服务 + 合成数据 + Chromium
go test -race ./internal/web ./internal/server -count=1
go test -count=1 ./e2e            # 构建真实二进制，含 agent / webhook 端到端
git diff --exit-code -- internal/web/static/dist   # 构建产物新鲜度
test -z "$(git ls-files --others --exclude-standard -- internal/web/static/dist)"
```

全量折线图对照（原版提交 `c575cb8` 与当前工作树，固定时钟、同一批合成数据，按像素比较）：

```bash
(cd web && PARITY_T0=1798281840 PLAYWRIGHT_CHROMIUM_EXECUTABLE=/usr/bin/chromium npm run capture:charts)
```

需要 git、Go、Playwright Chromium 和 ImageMagick（`magick compare`）。`PARITY_T0` 固定对照时刻（Unix 秒/毫秒或 ISO 时间），省略时取运行时刻的分钟。结果写入 [web/testdata/chart-parity/REPORT.md](web/testdata/chart-parity/REPORT.md)：50 个场景、110 对图表，全部像素一致；并排图与每个场景的原版/当前截图保存在同目录。

## 与 Perl 版 SmokePing 的差异

- YAML 配置，不支持 `@include` / `@define` 或 Perl 探测模块；迁移需手工重写配置。
- 数据存 SQLite，不读写 RRD 文件，无 RRDtool 依赖。
- 内置 `ping` / `tcping` / `udping`，不调用外部探测程序。
- 三类图对齐原版 2.9.0 的数据口径与主要图形要素，但不提供 SmokePing CGI 菜单，也没有 RRDtool 水印、边框与字体；Presentation 只支持文档列出的本地键，上游 `template`、`htmltitle`、`strftime`、`graphborders`、`overview.max_rtt`、`overview.median_color` 等会因严格校验被拒绝（不是忽略）；x 轴刻度、SI 文本与 probe 行空格为近似实现，detail 的 `findmax`/纵轴共用按查询桶最大值近似（加载失败或无数据档不参与），overview/compare 纵轴固定 0 起且上限按数据近似，未实现 `--end -age/width`、`overview.width` 采样与 Top-N `charts` 页面；navigator 时间按浏览器本地时区解析，不支持上游全部相对时间写法，`end` 超过当前时间会截到当前时间；`/compare` 是独立页面，不是原版 target `host =` 多主机语法与时间档堆叠。完整差异见 [GRAPHS.md](docs/reference/original/GRAPHS.md)。
- detail 的 smoke 依赖升级后的逐样本数据；旧轮次没有 smoke。查询合并 rollup 时忽略 `rank_known=0` 的旧行（不再整桶置空），仅当桶内没有带 rank 的新行时才无 smoke；界面会对缺少 smoke 的连续段用桶的 `[min,max]` 浅灰带近似（`samples` 为 1 或 2 时不回退，不报错）。
- uptime 按系列记录规范解析地址集合的变化，首次观测为基线，多 A 地址轮转不会重置；旧 agent 无地址集合时按单地址轮转比较，多地址下可能误判。上游在整轮全丢包后删除 `.adr` 使 uptime 重置/未知的行为未实现（已接受差异）。
- `/api/v1/graph`、`/api/v1/series` 的 `samples`/`interval_seconds` 取当前探测 assignment；历史轮次样本数不同会有近似误差，已下线系列（`samples=0`）先按 `smoke_us` 长度推断，推断不到才按 5 近似。

## 目录结构

```text
cmd/smokeping/     命令行入口与信号处理
internal/         config、model、probe、resolve、scheduler、storage、
                  alert、notify、agent、agentproto、web、server
web/              前端工程：src（api/charts/components/entries/lib/pages）、
                  test/e2e、testdata/fixtures、testdata/baseline、dist 构建配置
e2e/              真实二进制端到端测试
examples/         服务端与 agent 示例配置
docs/             配置参考、部署、原版图表参考素材、前端技术栈重写计划
packaging/        systemd 单元示例
deploy/           Docker / Compose、一键脚本与安装脚本
```

前端图表使用 uPlot（MIT，见 [internal/web/static/uPlot.LICENSE](internal/web/static/uPlot.LICENSE)）与 Preact（MIT），随二进制分发的第三方许可证见 [web/THIRD_PARTY_LICENSES.md](web/THIRD_PARTY_LICENSES.md)。
前端技术栈重写方案与执行记录见 [FRONTEND_REWRITE_PLAN.md](FRONTEND_REWRITE_PLAN.md) 和 [FRONTEND_REWRITE_EXECUTION_PLAN.md](FRONTEND_REWRITE_EXECUTION_PLAN.md)。

## 许可证

本项目采用与 SmokePing 原项目相同的 GNU General Public License v2 或更高版本（GPL-2.0-or-later）。上游 SmokePing 的版权与许可声明见 [COPYRIGHT](COPYRIGHT)，许可证全文见 [LICENSE](LICENSE)。内嵌的 uPlot 与 Preact 仍按其 MIT 许可证分发。
