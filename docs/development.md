# 开发指南

本文说明前端开发、构建发布、测试和目录结构；部署见 [部署文档](deploy.md)。

## 前端开发

前端源码位于 [`web/`](../web)，使用 Preact 11.3.0、TypeScript 7.1.2、Vite 8.4.6、uPlot 1.6.32，测试使用 Vitest 5.1.2 和 Playwright 1.66.1。Go 负责路由、页面壳、`data-presentation`、开发模式入口和嵌入资源；三个页面根组件位于 `web/src/entries/`。图表绘制模块及其 uPlot 依赖通过 `web/src/charts/loader.ts` 动态加载，入口 chunk 保留页面运行时。

```bash
cd web
npm ci
npm run typecheck
npm run test
npm run build
npm run test:e2e
```

`npm run build` 生成 `internal/web/static/dist/`、Vite manifest 和静态资源的预压缩 sidecar。修改前端源码后必须重新构建并提交 `internal/web/static/dist/`；Go 构建和运行不需要 Node。支持的 Node 版本为 `^24 || >=26`，CI 使用 Node 24；首次运行 Playwright 需要 `npx playwright install chromium`，也可以用 `PLAYWRIGHT_CHROMIUM_EXECUTABLE` 指定浏览器可执行文件。

本地联调 HMR 时，先启动 `npm run dev`（Vite 默认监听 `http://127.0.0.1:5173`，base 为 `/static/dist/`），再启动 Go 服务：

```bash
SMOKEPING_WEB_DEV_SERVER=http://127.0.0.1:5173 \
  ./bin/smokeping serve --config examples/config.yaml
```

只有设置 `SMOKEPING_WEB_DEV_SERVER` 时，页面模板才加载 Vite dev client 和入口，并把该来源加入 CSP。该来源只接受回环主机（`localhost`、`127.0.0.1`、`::1`）的 HTTP/HTTPS origin；生产模式只读取嵌入的 `dist`，页面不包含内联脚本。

`npm run perf:bundle` 输出入口和异步 chunk 的体积；`PLAYWRIGHT_CHROMIUM_EXECUTABLE=/usr/bin/chromium npm run perf:measure` 运行可复现的性能 harness，支持 `PERF_RUNS`、`PERF_TARGETS`、`PERF_ROUNDS`、`PERF_CPU` 和 `PERF_OUT`，说明见 [`web/testdata/perf/README.md`](../web/testdata/perf/README.md)。

## 构建与发布

```bash
make build                         # CGO_ENABLED=0，默认 VERSION=dev
VERSION=v0.2.0 make build
```

`make build` 使用 `-trimpath` 和 `-ldflags "-s -w -X main.version=..."` 生成 `bin/smokeping`。GitHub Actions 在推送 `v*` 标签时：

- 运行 Go 测试、前端 typecheck / Vitest / 构建新鲜度检查和 Playwright 测试；
- 交叉编译 `linux/amd64`、`linux/arm64`、`darwin/amd64`、`darwin/arm64`、`windows/amd64`；
- 发布 `tar.gz`（Windows 为 `zip`）归档，包含可执行文件、`README.md`、`LICENSE`、`COPYRIGHT` 和 `THIRD_PARTY_LICENSES.md`；
- 生成并发布 `SHA256SUMS`。

`.github/workflows/ci.yml` 在 push 和 pull request 上运行 Go vet、Go 测试、前端类型检查与单元测试、前端构建产物一致性检查和浏览器测试。`.github/workflows/docker.yml` 在 `v*` 标签或 `workflow_dispatch` 上构建 `linux/amd64` 和 `linux/arm64` 多架构镜像，推送到 GitHub Container Registry：

```bash
docker pull ghcr.io/heihei0299/smokeping-go:v0.2.0
docker pull ghcr.io/heihei0299/smokeping-go:latest
```

## 测试

Go 测试不需要 Node；前端构建产物已经提交，因此仅运行 Go 测试时不会触发 Vite 构建。

```bash
make test                         # go test ./... + 前端 Vitest
(cd web && npm run typecheck && npm run test && npm run build)
(cd web && npm run test:e2e)      # 临时 Go 服务 + 合成数据 + Chromium
go test ./e2e -count=1            # 真实二进制端到端测试，含 agent / Webhook
go test -race ./internal/web ./internal/server -count=1
git diff --exit-code -- internal/web/static/dist
test -z "$(git ls-files --others --exclude-standard -- internal/web/static/dist)"
```

前端单元测试使用 Vitest、happy-dom 和 fixture，覆盖时间范围解析、颜色与统计、图表数据整理、组件 DOM 和异步图表加载器；Playwright 覆盖总览范围切换、详情堆叠/快捷范围/Navigator、多主机对比、错误状态和 URL 选择解析。

### 折线图对照

图表对照以重写前的提交 `c575cb8` 为基准，在固定浏览器时钟、相同合成数据和相同系列键下逐像素比较：

```bash
(cd web && \
  PARITY_T0=1798281840 \
  PLAYWRIGHT_CHROMIUM_EXECUTABLE=/usr/bin/chromium \
  npm run capture:charts)
```

需要 git、Go、Playwright Chromium 和 ImageMagick（`magick compare -metric AE` 用于计算像素差异，缺少时无法得到像素一致结果）。`PARITY_T0` 接受 Unix 秒、毫秒或 ISO 时间；省略时取运行时刻的分钟。脚本包含 50 个场景、110 对图表，当前对照报告见 [`web/testdata/chart-parity/REPORT.md`](../web/testdata/chart-parity/REPORT.md)。

## 目录结构

```text
cmd/smokeping/      命令行入口、参数解析与信号处理
internal/          后端代码与嵌入资源：
  admin/           管理子命令使用的配置与凭据操作
  agent/           轮询中心的远程探测 agent 与本地 spool
  agentapi/        agent 登记、同步与续签 HTTP 接口
  agentauth/       agent Ed25519 请求签名、重放防护与密钥存储
  agentproto/      中心与 agent 的版本化 JSON 协议
  alert/           告警规则求值、状态迁移与通知出队记录
  config/          严格 YAML 配置解析、校验、默认值与热重载
  graph/           图表 API 的步长与范围选择、窗口统计和丢包计算
  httplimit/       HTTP 客户端识别、限流、认证失败退避与响应辅助
  model/           运行时共享的不可变数据类型
  notify/          队列化告警通知与重试投递
  probe/           原生 ICMP、TCP、UDP 探测引擎
  resolve/         目标域名解析缓存与多地址轮转
  scheduler/       探测轮次对齐、并发控制与结果派发
  server/          配置、调度、探测、存储、告警与 HTTP 服务的进程装配
  settings/        配置加载器与消费者共享的只读领域类型
  storage/         SQLite 时序存储、聚合与查询
  web/             只读 Web UI、路由表、安全中间件、页面壳与嵌入资源
  web/api/         /api/v1 JSON 接口
  web/assets/      嵌入静态文件、Vite 构建产物与响应压缩
  web/contract/    Web 层及其子包共享的只读类型
  web/views/       HTML 页面壳与 JSON API 共用的 SSR 视图模型
  web/static/      静态资源与 Vite 构建产物（dist/）
  web/templates/   页面壳 HTML 模板
web/               前端源码、测试、构建配置和测试数据
e2e/               真实二进制端到端测试
examples/          服务端与 agent 示例配置
docs/              使用、配置、部署、开发文档与原版图表参考
packaging/         systemd 单元示例
deploy/            容器与裸机部署脚本、默认配置
```
